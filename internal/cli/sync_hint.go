// Copyright 2026 OrgMentem and contributors. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"zotio/internal/store"
)

type syncHintState struct {
	hasState   bool
	lastSynced time.Time
}

func readSyncHintStateContext(ctx context.Context, db *store.Store, resourceType string) (syncHintState, error) {
	if db == nil {
		return syncHintState{}, nil
	}
	query := `SELECT resource_type, last_synced_at FROM sync_state`
	args := []any{}
	if trimmed := strings.TrimSpace(resourceType); trimmed != "" {
		query += ` WHERE resource_type = ?`
		args = append(args, trimmed)
	} else {
		query += ` WHERE last_synced_at IS NOT NULL`
	}
	rows, err := db.DB().QueryContext(ctx, query, args...)
	if err == nil {
		defer rows.Close()
		var state syncHintState
		var secondary bool // state comes from a resource a plain sync skips
		for rows.Next() {
			var resource string
			var synced store.NullTime
			if err := rows.Scan(&resource, &synced); err != nil {
				return syncHintState{}, err
			}
			if !synced.Valid {
				continue
			}
			// A plain sync does not refresh these, so their age says nothing
			// about the rest of the mirror. The stamps are local-time text,
			// which only sorts in Go.
			skipped := canonicalStoreResource(resource) != resource || slices.Contains([]string{"fulltext", "schema-item-type-fields", "schema-item-type-creator-types"}, resource)
			if !state.hasState || secondary && !skipped || secondary == skipped && synced.Time.Before(state.lastSynced) {
				state, secondary = syncHintState{hasState: true, lastSynced: synced.Time}, skipped
			}
		}
		return state, rows.Err()
	}
	if syncHintMissingTable(err) {
		return syncHintState{}, nil
	}
	return syncHintState{}, err
}

func readSyncHintState(db *store.Store, resourceType string) (syncHintState, error) {
	return readSyncHintStateContext(context.Background(), db, resourceType)
}

func syncHintMissingTable(err error) bool {
	for err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}
