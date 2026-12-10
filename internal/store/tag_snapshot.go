// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Tags use an exact replacement snapshot when their listing proves its total
// unusable. Record that provenance in the existing tags state, alongside the
// completed version. A normal sync overwrites it when switching planes.
const tagSnapshotScope = "tag-snapshot"

// TagSnapshotCheckpointContext returns the last authoritative tag snapshot
// version on this plane and whether an unfinished pass must retry it.
func (s *Store) TagSnapshotCheckpointContext(ctx context.Context, source string) (version int, unfinished bool, err error) {
	err = s.QueryRowContext(ctx, `SELECT library_version, COALESCE(last_cursor, '') != ''
		FROM sync_state WHERE resource_type = 'tags' AND cursor_source = ? AND cursor_scope = ?`,
		source, tagSnapshotScope).Scan(&version, &unfinished)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return version, unfinished, err
}

// ConfirmTagSnapshotContext refreshes the sync timestamp after a probe
// confirms an already completed snapshot. No rows or versions change.
func (s *Store) ConfirmTagSnapshotContext(ctx context.Context) error {
	_, err := s.ExecWrite(ctx, `UPDATE sync_state SET last_synced_at = ?, total_count = 0
		WHERE resource_type = 'tags'`, time.Now())
	return err
}

// RestartTagSnapshotContext marks a failed walk unfinished without losing the
// prior version or the evidence that it came from a full tag snapshot.
func (s *Store) RestartTagSnapshotContext(ctx context.Context) error {
	_, err := s.ExecWrite(ctx, `INSERT INTO sync_state (resource_type, last_cursor) VALUES ('tags', '0')
		ON CONFLICT(resource_type) DO UPDATE SET last_cursor = '0',
		cursor_scope = CASE WHEN cursor_scope = ? THEN cursor_scope ELSE NULL END`, tagSnapshotScope)
	return err
}

const mirroredItemTagsSQL = `SELECT EXISTS (
	SELECT 1 FROM resources WHERE resource_type = 'items'
	AND json_array_length(COALESCE(json_extract(data, '$.data.tags'), json_extract(data, '$.tags'))) > 0
)`

// TagSnapshotEmptyProbeNamesContext checks local evidence first, then returns
// up to three names to probe before an empty snapshot can replace the mirror.
func (s *Store) TagSnapshotEmptyProbeNamesContext(ctx context.Context) ([]string, error) {
	if err := checkMirroredItemTags(s.QueryRowContext(ctx, mirroredItemTagsSQL)); err != nil {
		return nil, err
	}
	rows, err := s.QueryContext(ctx, `SELECT DISTINCT
		COALESCE(json_extract(data, '$.tag'), json_extract(data, '$.data.tag')) AS name
		FROM resources WHERE resource_type = 'tags' ORDER BY name LIMIT 3`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if name == "" {
			return nil, errors.New("a mirrored tag has no name to probe")
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func checkMirroredItemTags(row interface{ Scan(...any) error }) error {
	var tagged bool
	if err := row.Scan(&tagged); err != nil {
		return fmt.Errorf("checking mirrored items for tags: %w", err)
	}
	if tagged {
		return errors.New("the tag listing is empty but mirrored items carry tags")
	}
	return nil
}

// PublishTagSnapshotContext replaces the tags mirror with a verified full
// listing. It commits the rows, their search index, and the checkpoint as one
// unit. The installation writer lock must cover the fetch and publication.
// emptyConfirmed reports whether item probes verified absence of mirrored tags.
func (s *Store) PublishTagSnapshotContext(ctx context.Context, source string, version int, tags map[string]json.RawMessage, emptyConfirmed bool) (reaped int, err error) {
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if len(tags) == 0 {
		if err := checkMirroredItemTags(tx.QueryRowContext(ctx, mirroredItemTagsSQL)); err != nil {
			return 0, err
		}
	}

	existing, err := resourceIDsLockedContext(ctx, tx, "tags")
	if err != nil {
		return 0, err
	}
	if len(tags) == 0 && len(existing) > 0 && !emptyConfirmed {
		return 0, errors.New("an empty tag listing cannot replace a non-empty mirror without item probes")
	}
	// The verified listing is authoritative even after a plane switch or a
	// library restore. Do not let an older observation's row version win.
	if _, err := tx.ExecContext(ctx, clearStoredVersionsSQL+` AND resource_type = 'tags'`); err != nil {
		return 0, fmt.Errorf("clearing prior tag row versions: %w", err)
	}
	for id, raw := range tags {
		if _, err := s.upsertGenericResourceTx(ctx, tx, "tags", id, raw, nil); err != nil {
			return 0, fmt.Errorf("upserting tag %q: %w", id, err)
		}
	}
	for id := range existing {
		if _, listed := tags[id]; listed {
			continue
		}
		if err := reapResourceLocked(ctx, tx, "tags", id); err != nil {
			return 0, err
		}
		reaped++
	}

	now := time.Now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO sync_state
		(resource_type, last_cursor, cursor_scope, last_synced_at, total_count, last_changed_at, library_version, cursor_source)
		VALUES ('tags', '', ?, ?, ?, CASE WHEN ? > 0 THEN ? ELSE NULL END, ?, ?)
		ON CONFLICT(resource_type) DO UPDATE SET last_cursor = '', cursor_scope = excluded.cursor_scope,
		last_synced_at = excluded.last_synced_at, total_count = excluded.total_count,
		last_changed_at = COALESCE(excluded.last_changed_at, sync_state.last_changed_at),
		library_version = excluded.library_version, cursor_source = excluded.cursor_source`,
		tagSnapshotScope, now, len(tags), len(tags)+reaped, now, version, source); err != nil {
		return 0, fmt.Errorf("persisting tag snapshot checkpoint: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return reaped, nil
}
