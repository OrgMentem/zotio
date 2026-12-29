// Copyright 2026 OrgMentem and contributors. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"zotio/internal/store"
)

func TestSyncCancelledBaselineCheckDoesNotReportMissingMirror(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := checkSinceVersionBaseline(ctx, filepath.Join(t.TempDir(), "absent.db"), "plane", []string{"items"}, 10)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("baseline check: %v, want cancellation", err)
	}
}

// TestSyncBatchContextCancelledLeavesStoreConsistent asserts a cancelled sync
// stops waiting on the SQLite write and leaves no half-written batch behind:
// the rows the plane sent either all land or none do.
func TestSyncBatchContextCancelledLeavesStoreConsistent(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "data.db")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	items := []json.RawMessage{
		json.RawMessage(`{"id": "X1"}`),
		json.RawMessage(`{"id": "X2"}`),
	}
	if _, _, err := upsertResourceBatch(ctx, db, "ctxbatch", items); !errors.Is(err, context.Canceled) {
		t.Fatalf("upsertResourceBatch err = %v, want context.Canceled", err)
	}

	stored, err := db.ResourceIDs("ctxbatch")
	if err != nil {
		t.Fatalf("read mirror: %v", err)
	}
	if len(stored) != 0 {
		t.Fatalf("cancelled batch left %d rows, want 0", len(stored))
	}
}
