// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"zotio/internal/store"
)

func TestFreshnessJSONCountsRowsAndNamesAFutureSync(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("ZOTERO_GROUP", "")
	t.Setenv("ZOTERO_PROFILE", "")
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", baselineSeedHealthItems()[:3]); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// A no-op sync pass records a delta of zero.
	if err := db.SaveSyncState("items", "", 0); err != nil {
		t.Fatalf("sync state: %v", err)
	}
	if _, err := db.DB().Exec(`UPDATE sync_state SET last_synced_at = ? WHERE resource_type = 'items'`, time.Now().Add(48*time.Hour).UTC()); err != nil {
		t.Fatalf("future sync time: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	data, err := mustResolveMCPLibrary(t).FreshnessJSON(context.Background())
	if err != nil {
		t.Fatalf("FreshnessJSON: %v", err)
	}
	var payload struct {
		Resources []struct {
			Resource string `json:"resource"`
			Count    int    `json:"count"`
			Age      string `json:"age"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Resources) != 1 || payload.Resources[0].Count != 3 {
		t.Fatalf("resources = %+v, want items count 3", payload.Resources)
	}
	if payload.Resources[0].Age == "just now" {
		t.Errorf("a sync time two days ahead reads as %q", payload.Resources[0].Age)
	}
}
