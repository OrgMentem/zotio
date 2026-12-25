// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
)

// syncChangesTableSQL creates the per-resource record of when a sync last
// changed the mirror. mark is an opaque token that a sync replaces when it
// changed or removed a row of the resource, so a reader compares it for
// equality only: it needs no clock and stays distinct when the mirror is
// deleted and rebuilt. in_flight is set before a sync writes and cleared when
// it records its outcome, so a set flag at the next sync means the previous
// one died and its rows were never accounted for.
//
// sync_state.last_changed_at cannot carry this signal: it moves whenever a
// pass brings rows back, and tags and schema rows come back whole every pass.
//
// The table is additive. An older binary ignores it and never records a mark,
// which reads as "no change", so it needs no StoreSchemaVersion bump.
const syncChangesTableSQL = `CREATE TABLE IF NOT EXISTS sync_changes (
	resource_type TEXT PRIMARY KEY,
	mark TEXT NOT NULL DEFAULT '',
	in_flight INTEGER NOT NULL DEFAULT 0
)`

// BeginSyncChangesContext declares that a sync is about to write resources.
// A resource an earlier sync left in flight gets a new mark, because that sync
// may have committed rows it never recorded.
func (s *Store) BeginSyncChangesContext(ctx context.Context, resources []string) error {
	return s.writeSyncChanges(ctx, func(tx *sql.Tx) error {
		for _, resource := range resources {
			if _, err := tx.ExecContext(ctx, `INSERT INTO sync_changes (resource_type, in_flight) VALUES (?, 1)
				ON CONFLICT(resource_type) DO UPDATE SET
				mark = CASE WHEN sync_changes.in_flight = 1 THEN ? ELSE sync_changes.mark END, in_flight = 1`,
				resource, uuid.NewString()); err != nil {
				return fmt.Errorf("marking the %s sync in flight: %w", resource, err)
			}
		}
		return nil
	})
}

// FinishSyncChangesContext records the outcome of a sync that
// BeginSyncChangesContext declared: every resource in changed gets a new mark,
// and no resource of the sync stays in flight.
func (s *Store) FinishSyncChangesContext(ctx context.Context, resources, changed []string) error {
	return s.writeSyncChanges(ctx, func(tx *sql.Tx) error {
		for _, resource := range resources {
			if _, err := tx.ExecContext(ctx,
				`UPDATE sync_changes SET in_flight = 0 WHERE resource_type = ?`, resource); err != nil {
				return fmt.Errorf("ending the %s sync: %w", resource, err)
			}
		}
		for _, resource := range changed {
			if _, err := tx.ExecContext(ctx, `INSERT INTO sync_changes (resource_type, mark) VALUES (?, ?)
				ON CONFLICT(resource_type) DO UPDATE SET mark = excluded.mark`,
				resource, uuid.NewString()); err != nil {
				return fmt.Errorf("recording the %s change: %w", resource, err)
			}
		}
		return nil
	})
}

func (s *Store) writeSyncChanges(ctx context.Context, fn func(tx *sql.Tx) error) error {
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// SyncChangeMarksContext returns the change mark of every resource a sync has
// changed. A resource still in flight reports a mark no finished sync leaves,
// so a sync that died reads as a change. Call it under the installation writer
// lock, where no live sync can be in flight. The map is never nil.
func (s *Store) SyncChangeMarksContext(ctx context.Context) (map[string]string, error) {
	rows, err := s.queryWithBusyRetryContext(ctx,
		`SELECT resource_type, mark || CASE WHEN in_flight = 1 THEN '+in-flight' ELSE '' END
		 FROM sync_changes WHERE mark != '' OR in_flight = 1`)
	if err != nil {
		return nil, fmt.Errorf("reading sync change marks: %w", err)
	}
	defer rows.Close()
	marks := map[string]string{}
	for rows.Next() {
		var resource, mark string
		if err := rows.Scan(&resource, &mark); err != nil {
			return nil, fmt.Errorf("reading sync change marks: %w", err)
		}
		marks[resource] = mark
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading sync change marks: %w", err)
	}
	return marks, nil
}
