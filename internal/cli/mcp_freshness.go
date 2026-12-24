// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"time"
)

// FreshnessJSON returns per-resource local sync freshness for MCP consumers.
func (l MCPLibrary) FreshnessJSON(ctx context.Context) ([]byte, error) {
	db, err := l.openStoreForRead(ctx)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return json.MarshalIndent(map[string]any{"synced": false, "note": "local store not synced; run sync"}, "", "  ")
	}
	defer db.Close()

	qs := localQueryStore{db}
	rows, err := qs.QueryRawContext(ctx, "SELECT resource_type FROM sync_state ORDER BY resource_type")
	if err != nil {
		return nil, err
	}

	// sync_state.total_count is the last pass's delta, zero after a no-op
	// sync; the count is what the mirror holds, as doctor reports it.
	countRows, err := qs.QueryRawContext(ctx, "SELECT resource_type, COUNT(*) AS count FROM resources GROUP BY resource_type")
	if err != nil {
		return nil, err
	}
	held := make(map[string]int, len(countRows))
	for _, row := range countRows {
		held[sqlStringValue(row["resource_type"])] = sqlIntValue(row["count"])
	}

	entries := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		rt := sqlStringValue(row["resource_type"])
		count := held[rt]
		_, lastSynced, _, syncErr := db.GetSyncStateContext(ctx, rt)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if syncErr != nil {
			entries = append(entries, map[string]any{
				"resource": rt,
				"count":    count,
				"error":    syncErr.Error(),
			})
			continue
		}
		age := time.Since(lastSynced)
		entry := map[string]any{
			"resource":       rt,
			"count":          count,
			"last_synced_at": lastSynced.UTC().Format(time.RFC3339),
			"age_seconds":    int(age.Seconds()),
			"age":            durationAgo(age),
		}
		if age < -futureSyncClockTolerance {
			entry["age"] = "in the future (clock changed)"
		}
		if lastSynced.IsZero() {
			entry["last_synced_at"] = ""
			entry["age"] = "never"
			entry["age_seconds"] = 0
		}
		entries = append(entries, entry)
	}

	return json.MarshalIndent(map[string]any{
		"synced":       true,
		"generated_at": time.Now().UTC().Format(time.RFC3339),
		"resources":    entries,
	}, "", "  ")
}
