// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"zotio/internal/store"
)

// One mirror holds one library.
//
// The desktop serves whichever account or profile is open under the same URL
// (users/0), so neither the URL nor the checkpoint shows a change of account:
// an incremental pass would add the newer objects of the new library to the
// rows of the old one. The same happens with one --db file, or a wrong base
// URL, for two libraries. sync therefore compares the library the API serves
// with the one the mirrored rows name before it changes the mirror, and
// refuses a difference. It never replaces a library on its own: a short visit
// to another profile would sweep the mirror of the first.
//
// Only evidence refuses. Rows without a library, or with ID 0 (a desktop that
// never signed in), and an API that serves no object name no library, and the
// run proceeds.

// syncLibraryRun is what a sync run is about to do to the mirror.
type syncLibraryRun struct {
	resources []string
	// replace is set for a full pass that no option narrows: the only kind
	// that removes every row the served library does not have.
	replace  bool
	fulltext bool
	dbFlag   string
}

type syncLibraryGuardKey struct{}

// syncLibraryGuard checks each page before it is stored: the first request
// may have failed, and the desktop can change profiles during a run.
type syncLibraryGuard struct {
	libraries []string
	dbFlag    string
	mu        sync.Mutex
	err       error
}

func syncLibraryGuardFrom(ctx context.Context) *syncLibraryGuard {
	guard, _ := ctx.Value(syncLibraryGuardKey{}).(*syncLibraryGuard)
	return guard
}

// check refuses a page that holds an object of a library the mirror lacks.
func (g *syncLibraryGuard) check(rows []json.RawMessage) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return g.err
	}
	for _, row := range rows {
		served := rowLibraryIdentity(row)
		if served == "" {
			continue
		}
		// An empty mirror has no identity until the first worker sees one.
		if len(g.libraries) == 0 {
			g.libraries = []string{served}
		} else if !slices.Contains(g.libraries, served) {
			g.err = foreignLibraryErr(g.libraries, served, g.dbFlag)
			return g.err
		}
	}
	return nil
}

// refused is the refusal of any page of the run, or nil.
func (g *syncLibraryGuard) refused() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}

// guardSyncLibrary refuses (exit 9) a run that would add a second library to
// the mirror. It returns the context that keeps the check active for every
// page of the run. A mirror that already mixes the served library with another
// keeps syncing, as it always has, with a warning that names the repair.
func guardSyncLibrary(ctx context.Context, c syncHTTPClient, db *store.Store, run syncLibraryRun) (context.Context, error) {
	if !run.fulltext && !slices.ContainsFunc(run.resources, func(r string) bool { return !isSchemaSyncResource(r) }) {
		// Even a schema run can owe a keyed restore after a cascade.
		keys, err := db.CascadedBelowLiveContext(ctx)
		if err != nil || len(keys) == 0 {
			return ctx, err
		}
	}
	mirrored, err := mirroredLibraryResources(ctx, db)
	if err != nil {
		return ctx, err
	}
	guard := &syncLibraryGuard{dbFlag: run.dbFlag}
	ctx = context.WithValue(ctx, syncLibraryGuardKey{}, guard)
	if len(mirrored) == 0 {
		return ctx, nil
	}
	libraries := make([]string, 0, len(mirrored))
	replaces := run.replace
	for library, resources := range mirrored {
		libraries = append(libraries, library)
		for _, resource := range resources {
			replaces = replaces && slices.Contains(run.resources, resource)
		}
	}
	slices.Sort(libraries)
	served := servedLibraryIdentity(ctx, c)
	guard.libraries = libraries
	if replaces && served != "" {
		// Only the library selected at preflight may supply replacement
		// rows, even if the desktop switches again during the walk.
		guard.libraries = []string{served}
		previous := slices.DeleteFunc(libraries, func(library string) bool { return library == served })
		if len(previous) == 0 {
			return ctx, nil
		}
		return ctx, prepareLibraryReplacement(ctx, db, strings.Join(previous, ", "), served)
	}
	if served != "" && !slices.Contains(libraries, served) {
		return ctx, foreignLibraryErr(libraries, served, run.dbFlag)
	}
	if len(libraries) > 1 {
		warnSyncLibrary(ctx, "mirror_holds_other_library", fmt.Sprintf("the local mirror holds objects of more than one library (%s), and this sync does not remove the others; run '%s' to keep only the library the API serves",
			strings.Join(libraries, ", "), replaceLibraryCommand(run.dbFlag)))
	}
	return ctx, nil
}

func warnSyncLibrary(ctx context.Context, reason, message string) {
	if humanFriendly {
		fmt.Fprintf(os.Stderr, "warning: %s\n", message)
		return
	}
	emitSyncEvent(ctx, struct {
		Event   string `json:"event"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}{"sync_warning", reason, message})
}

func foreignLibraryErr(libraries []string, served, dbFlag string) error {
	mirrored := strings.Join(libraries, ", ")
	return preconditionErr(fmt.Errorf("the local mirror holds library %s, but the API now serves library %s: storing both would mix them. Open the account of %s and retry, keep a second mirror with 'zotio sync --db <file>', or replace this mirror with '%s'",
		mirrored, served, mirrored, replaceLibraryCommand(dbFlag)))
}

// replaceLibraryCommand removes the page cap: a full pass that stops at the
// cap starts over, so a larger library would never complete.
func replaceLibraryCommand(dbFlag string) string {
	parts := []commandPart{commandText("sync --full --max-pages 0")}
	if dbFlag != "" {
		parts = append(parts, commandText("--db"), commandValue(dbFlag))
	}
	return renderFollowUpCommand(activeGroupIDLocked(), strconv.Quote, parts...)
}

// prepareLibraryReplacement reports the replacement and forgets the
// checkpoints, which belong to the previous library: until the new one has
// been read whole, the mirror counts as never synced, and a later pass must
// not ask for changes since a version of the other library. Pending edits of
// the previous library go too: no listing of the new one can confirm them.
func prepareLibraryReplacement(ctx context.Context, db *store.Store, previous, served string) error {
	warnSyncLibrary(ctx, "library_replaced", fmt.Sprintf("replacing library %s in the local mirror with library %s", previous, served))
	if err := db.ForgetLibraryCheckpointsContext(ctx, served); err != nil {
		return fmt.Errorf("forgetting the checkpoints of the previous library: %w", err)
	}
	return nil
}

// servedLibraryIdentity is the library the API serves: the one a Web API or
// group base URL names, else the one a served object names. Normally that is
// one request; the other lists are read only when a library has no live items.
// A failed request leaves the library unknown: the resource passes report the
// failure as they always have, and the guard still checks their pages.
func servedLibraryIdentity(ctx context.Context, c syncHTTPClient) string {
	if library := snapshotConfiguredLibrary(c.Plane(), ""); library != "" {
		return library
	}
	for _, path := range []string{"/items", "/items/trash", "/collections", "/searches"} {
		data, _, err := c.GetWithVersionContext(ctx, path, map[string]string{"start": "0", "limit": "1"})
		if err != nil {
			return ""
		}
		rows, err := decodeListPage[json.RawMessage](data, "library identity")
		if err != nil {
			return ""
		}
		for _, row := range rows {
			if library := rowLibraryIdentity(row); library != "" {
				return library
			}
		}
	}
	return ""
}

// rowLibraryIdentity is the library an object names, or "" for none.
func rowLibraryIdentity(row json.RawMessage) string {
	var object struct {
		Library struct {
			Type string `json:"type"`
			ID   int64  `json:"id"`
		} `json:"library"`
	}
	if json.Unmarshal(row, &object) != nil {
		return ""
	}
	library := object.Library.Type + "s/" + strconv.FormatInt(object.Library.ID, 10)
	if !snapshotLibraryPattern.MatchString(library) {
		return ""
	}
	return library
}

// libraryEvidenceSQL selects the mirrored rows that show which library the
// mirror holds. A row with an unconfirmed local write is no evidence: the Web
// API key can belong to another account than the desktop.
const libraryEvidenceSQL = `resources WHERE resource_type IN ('items', 'items-trash', 'collections', 'searches')
  AND json_extract(data, '$.library.type') IN ('user', 'group') AND CAST(json_extract(data, '$.library.id') AS INTEGER) > 0
  AND NOT EXISTS (SELECT 1 FROM pending_writes w WHERE w.resource_type = resources.resource_type AND w.id = resources.id)`

// ownLibraryRows drops the rows of a live read that name a library the mirror
// does not hold. Cached, they would make the mirror look already mixed, and
// guardSyncLibrary only warns about such a mirror. A mirror that names no
// library takes every row.
func ownLibraryRows(ctx context.Context, db *store.Store, rows []json.RawMessage) ([]json.RawMessage, error) {
	taken := map[string]bool{}
	kept := rows[:0]
	for _, row := range rows {
		if library := rowLibraryIdentity(row); library != "" {
			take, known := taken[library]
			if !known {
				if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+libraryEvidenceSQL+`
  AND json_extract(data, '$.library.type') || 's/' || CAST(json_extract(data, '$.library.id') AS INTEGER) = ?)
  OR NOT EXISTS(SELECT 1 FROM `+libraryEvidenceSQL+`)`, library).Scan(&take); err != nil {
					return nil, fmt.Errorf("reading the mirror's library: %w", err)
				}
				taken[library] = take
			}
			if !take {
				continue
			}
		}
		kept = append(kept, row)
	}
	return kept, nil
}

// mirroredLibraryResources lists, per library the mirrored rows name, the
// resources that hold them.
func mirroredLibraryResources(ctx context.Context, db *store.Store) (map[string][]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT resource_type, json_extract(data, '$.library.type') AS kind, CAST(json_extract(data, '$.library.id') AS INTEGER) AS library_id
FROM `+libraryEvidenceSQL)
	if err != nil {
		return nil, fmt.Errorf("reading the mirror's library: %w", err)
	}
	defer rows.Close()
	libraries := map[string][]string{}
	for rows.Next() {
		var resource, kind string
		var id int64
		if err := rows.Scan(&resource, &kind, &id); err != nil {
			return nil, fmt.Errorf("reading the mirror's library: %w", err)
		}
		library := kind + "s/" + strconv.FormatInt(id, 10)
		libraries[library] = append(libraries[library], resource)
	}
	return libraries, rows.Err()
}
