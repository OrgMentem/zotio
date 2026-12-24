// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"testing"
)

// `items trash` keeps the live row until the next sync and writes an
// items-trash row beside it.
func TestLibraryHealthScopeCountExcludesJustTrashedItems(t *testing.T) {
	db := seedHealthStore(t)
	before, err := countCiteableItems(context.Background(), db)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if _, err := db.UpsertKeyed("items-trash", []string{"P1"}, []json.RawMessage{json.RawMessage(`{"key":"P1","data":{"key":"P1","deleted":1}}`)}); err != nil {
		t.Fatalf("trash: %v", err)
	}
	after, err := countCiteableItems(context.Background(), db)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if after != before-1 {
		t.Fatalf("count = %d after trashing one of %d", after, before)
	}
}
