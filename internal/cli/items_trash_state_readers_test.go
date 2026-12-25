// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zotio/internal/store"
)

// After `items delete --yes` the mirror keeps the live row next to an
// items-trash row until the next sync. No reader may count that item or its
// children.
func TestMirrorReadersSkipItemsInTheTrash(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db, err := store.OpenWithContext(t.Context(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	gone := `{"key":"GONE","version":1,"data":{"key":"GONE","itemType":"book","publisher":"Gone Press","dateAdded":"2020-01-01T00:00:00Z","tags":[{"tag":"gone-tag","type":1}]}}`
	pdf := `{"key":"GONEPDF","version":1,"data":{"key":"GONEPDF","itemType":"attachment","parentItem":"KEPT","contentType":"application/pdf"}}`
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(gone), json.RawMessage(pdf),
		json.RawMessage(`{"key":"KEPT","version":1,"data":{"key":"KEPT","itemType":"book","publisher":"Kept Press","dateAdded":"2020-01-02T00:00:00Z","tags":[{"tag":"kept-tag","type":1}]}}`),
	}); err != nil {
		t.Fatal(err)
	}
	// UpsertKeyed, as mirrorTrashedItem does it: the live rows stay.
	if _, err := db.UpsertKeyed("items-trash", []string{"GONE", "GONEPDF"}, []json.RawMessage{json.RawMessage(gone), json.RawMessage(pdf)}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveSyncState("items", "", 3); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("mirror reader used the network: %s", r.URL)
	}))
	t.Cleanup(srv.Close)

	for _, tc := range []struct {
		args       []string
		want, gone string
	}{
		{[]string{"items", "stale", "--no-pdf"}, `"KEPT"`, `"GONE"`},
		{[]string{"items", "unfiled"}, `"KEPT"`, `"GONE"`},
		{[]string{"items", "venues"}, "Kept Press", "Gone Press"},
		{[]string{"tags", "prune", "--automatic", "--dry-run"}, "kept-tag", "gone-tag"},
	} {
		out, err := runItemsNewTestCmd(t, srv, append([]string{"--json"}, tc.args...)...)
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if !strings.Contains(out, tc.want) || strings.Contains(out, tc.gone) {
			t.Errorf("%v = %s, want %s and not %s", tc.args, out, tc.want, tc.gone)
		}
	}
}
