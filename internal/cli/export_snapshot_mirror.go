// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"zotio/internal/store"
)

// Read the sync checkpoints and every requested resource in one statement so
// SQLite gives all of them the same WAL read view. /items includes children
// and excludes trash. The collection endpoint includes direct members and
// their direct children, not annotations nested under those children.
// An item that zotio trashed keeps its live row until the next sync.
// Tag filters only match tags on the item itself.
var snapshotMirrorQuery = `
WITH collection_members AS (
  SELECT p.id
  FROM resources p
  WHERE :collection <> '' AND p.resource_type = 'items'
    AND ` + store.ItemNotTrashedSQL("p") + `
    AND EXISTS (SELECT 1 FROM json_each(p.data, '$.data.collections') c WHERE c.value = :collection)
)
SELECT resource, state.last_synced_at, state.last_cursor, state.cursor_source, capture.data
FROM (
  SELECT resource_type AS resource, NULL AS data, 0 AS rank, NULL AS modified, resource_type AS id
  FROM sync_state
  WHERE resource_type = 'items' OR (resource_type = 'collections' AND :collections)
      OR (resource_type = 'searches' AND :searches)
  UNION ALL
  SELECT 'identity', data, 1, NULL, id
  FROM (SELECT id, data FROM resources WHERE resource_type = 'items' AND :probe
        AND json_extract(data, '$.library.id') > 0 LIMIT 1)
  UNION ALL
  SELECT r.resource_type, r.data, 2,
         CASE WHEN r.resource_type = 'items' THEN json_extract(r.data, '$.data.dateModified') END, r.id
  FROM resources r
  WHERE (r.resource_type = 'items'
         AND ` + store.ItemNotTrashedSQL("r") + `
         AND (:collection = '' OR r.id IN collection_members OR r.parent_key IN collection_members)
         AND (:tag = '' OR EXISTS (SELECT 1 FROM json_each(r.data, '$.data.tags') t WHERE json_extract(t.value, '$.tag') = :tag)))
     OR (r.resource_type = 'collections' AND :collections)
     OR (r.resource_type = 'searches' AND :searches)
) capture
LEFT JOIN sync_state state ON capture.rank = 0 AND state.resource_type = capture.resource
ORDER BY rank, modified DESC, id ASC`

type snapshotMirror struct {
	items     []json.RawMessage
	resources *snapshotResources
	source    *snapshotSource
}

type snapshotMirrorRead struct {
	path               string
	params             map[string]string
	limit              int
	recordedKeys       map[string]bool
	collections        bool
	searches           bool
	requireCollections bool
	probeIdentity      bool
}

type snapshotMirrorSync struct {
	at     time.Time
	source string
}

func readSnapshotMirror(ctx context.Context, flags *rootFlags, read snapshotMirrorRead) (snapshotMirror, error) {
	db, err := openStoreForRead(ctx, "zotio")
	if err != nil {
		return snapshotMirror{}, err
	}
	if db == nil {
		return snapshotMirror{}, snapshotNeedsSync("items")
	}
	defer db.Close()
	cfg, err := flags.loadConfig()
	if err != nil {
		return snapshotMirror{}, err
	}
	collection, _, _, _ := parseItemListPath(read.path)
	itemCollection, tag := collection, read.params["tag"]
	if read.recordedKeys != nil {
		// A limited or legacy scope verifies recorded keys even after an item
		// leaves the original scope.
		itemCollection, tag = "", ""
	}
	rows, err := db.QueryContext(ctx, snapshotMirrorQuery,
		sql.Named("collections", read.collections), sql.Named("searches", read.searches),
		sql.Named("probe", read.probeIdentity || itemCollection != "" || tag != ""),
		sql.Named("collection", itemCollection), sql.Named("tag", tag))
	if err != nil {
		return snapshotMirror{}, fmt.Errorf("reading snapshot mirror: %w", err)
	}
	defer rows.Close()

	synced := map[string]snapshotMirrorSync{}
	var mirror snapshotMirror
	var collections, searches []json.RawMessage
	var library, probeLibrary string
	for rows.Next() {
		var resource string
		var syncedAt store.NullTime
		var cursor, cursorSource sql.NullString
		var raw []byte
		if err := rows.Scan(&resource, &syncedAt, &cursor, &cursorSource, &raw); err != nil {
			return snapshotMirror{}, fmt.Errorf("reading snapshot mirror row: %w", err)
		}
		if raw == nil {
			// Match importItemsMirrorReady: an incremental cursor can
			// coexist with a completed initial pass and its source stamp.
			if syncedAt.Valid && (cursor.String == "" || cursorSource.String != "") {
				synced[resource] = snapshotMirrorSync{at: syncedAt.Time, source: cursorSource.String}
			}
			continue
		}
		row := json.RawMessage(raw)
		switch resource {
		case "identity":
			if err := observeSnapshotLibrary(&probeLibrary, []json.RawMessage{row}); err != nil {
				return snapshotMirror{}, err
			}
		case "items":
			if err := observeSnapshotLibrary(&library, []json.RawMessage{row}); err != nil {
				return snapshotMirror{}, err
			}
			if (read.limit == 0 || len(mirror.items) < read.limit) && (read.recordedKeys == nil || read.recordedKeys[exportItemKey(row)]) {
				mirror.items = append(mirror.items, row)
			}
		case "collections":
			collections = append(collections, row)
		case "searches":
			searches = append(searches, row)
		}
	}
	if err := rows.Err(); err != nil {
		return snapshotMirror{}, fmt.Errorf("reading snapshot mirror: %w", err)
	}
	if synced["items"].at.IsZero() {
		return snapshotMirror{}, snapshotNeedsSync("items")
	}
	if read.requireCollections && synced["collections"].at.IsZero() {
		return snapshotMirror{}, snapshotNeedsSync("collections")
	}

	if probeLibrary != "" {
		if library != "" && library != probeLibrary {
			return snapshotMirror{}, apiErr(fmt.Errorf("snapshot mirror contains libraries %s and %s", library, probeLibrary))
		}
		library = probeLibrary
	}
	stampedLibrary := snapshotConfiguredLibrary(synced["items"].source, "")
	if library != "" && stampedLibrary != "" {
		if err := requireSnapshotLibrary("items sync", stampedLibrary, library); err != nil {
			return snapshotMirror{}, err
		}
	}
	if library == "" {
		library = stampedLibrary
	}
	configured := snapshotConfiguredLibrary(cfg.BaseURL, flags.group)
	if configured == "" && flags.group == "" && snapshotLibraryPattern.MatchString("users/"+cfg.UserID) {
		configured = "users/" + cfg.UserID
	}
	if library != "" && configured != "" {
		if err := requireSnapshotLibrary("mirror", library, configured); err != nil {
			return snapshotMirror{}, err
		}
	}
	if library == "" {
		library = configured
	}
	oldest := synced["items"].at
	mirror.source = &snapshotSource{Plane: snapshotPlaneMirror, Library: library}
	mirror.resources = &snapshotResources{
		Collections: snapshotCoverage(snapshotCoverageOutOfScope, "not part of this snapshot scope"),
		Searches:    snapshotCoverage(snapshotCoverageOutOfScope, "not part of this snapshot scope"),
	}
	for _, resource := range []struct {
		name, branch string
		want         bool
		rows         []json.RawMessage
		section      **snapshotResourceSection
	}{
		{"collections", collection, read.collections, collections, &mirror.resources.Collections},
		{"searches", "", read.searches, searches, &mirror.resources.Searches},
	} {
		if !resource.want {
			continue
		}
		state := synced[resource.name]
		if state.at.IsZero() {
			*resource.section = snapshotCoverage(snapshotCoverageUnavailable, fmt.Sprintf("the mirror has no completed %s sync; run '%s' first", resource.name, syncCommandFor("zotio sync")))
			continue
		}
		stamped := snapshotConfiguredLibrary(state.source, "")
		if err := checkSnapshotResourceLibrary(library, stamped, resource.rows, true); err != nil {
			*resource.section = snapshotCoverage(snapshotCoverageUnavailable, err.Error())
			continue
		}
		*resource.section, err = completeSnapshotResource(resource.name, resource.rows, resource.branch)
		if err != nil {
			return snapshotMirror{}, err
		}
		if state.at.Before(oldest) {
			oldest = state.at
		}
	}
	if read.requireCollections && mirror.resources.Collections.Coverage != snapshotCoverageComplete {
		return snapshotMirror{}, preconditionErr(fmt.Errorf("cannot verify the selected collection in the mirror: %s; run '%s' against the selected library", mirror.resources.Collections.Reason, syncCommandFor("zotio sync --resources collections")))
	}
	mirror.source.SyncedAt = oldest.UTC().Format(time.RFC3339)
	return mirror, nil
}

func snapshotNeedsSync(resource string) error {
	return preconditionErr(fmt.Errorf("no completed local %s sync. Run '%s' first", resource, syncCommandFor("zotio sync")))
}
