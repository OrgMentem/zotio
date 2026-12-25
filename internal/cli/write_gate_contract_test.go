// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Regression coverage for the write-safety claims shipped in 5702f40/4b1b84a:
// a failed delete must never be journaled, and journal undo must refuse the exact op/field shapes those CRUD commands actually emit.

package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"zotio/internal/mutation"
)

// TestItemsDeleteFailureIsNotJournaled proves recordMutationJournal's
// applied-only guard: when the pre-write version GET 404s, items delete --yes
// now fails honestly (N4-2 — a 404 is not "already deleted"; it may mean the
// item has not yet propagated to the write plane, and reporting success there
// was a false success). Nothing was applied, so nothing may be journaled.
func TestItemsDeleteFailureIsNotJournaled(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "unexpected method "+r.Method, http.StatusMethodNotAllowed)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	flags := &rootFlags{asJSON: true, yes: true, maxChanges: -1}
	cmd := newItemsDeleteCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"GONE"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("items delete on a 404 reported success; want an honest failure (N4-2)")
	}

	entries, err := mutation.ListEntries(helpersTestJournalDir(t))
	if err != nil {
		t.Fatalf("list journal entries: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("journal entries = %d, want 0 for a failed delete", len(entries))
	}
}

// TestJournalUndoRefusesCrudOps is the safety net behind "journaled but not
// undoable": every Kind/Change shape the shipped CRUD commands actually
// record -- item_update/title, item_delete/deleted, item_create/item, and
// collection_delete/collection — must land in InverseOps' refused list with
// no inverse op produced. reversibleFields only recognizes "tags"/"collections"
// membership toggles; if any of these fields were ever folded into that set,
// journal undo would silently fabricate an inverse for an op it cannot safely
// reverse (a title overwrite, a trash, or a whole-collection delete). Item
// creates are intentionally covered separately: a recorded real key is safely
// moved to the reversible trash.
func TestJournalUndoRefusesCrudOps(t *testing.T) {
	cases := []struct {
		kind   string
		change mutation.Change
	}{
		{kind: "item_update", change: mutation.Change{Field: "title", Add: "x"}},
		{kind: "item_delete", change: mutation.Change{Field: "deleted", Add: true}},
		{kind: "collection_delete", change: mutation.Change{Field: "collection", Add: true}},
	}

	for _, tc := range cases {
		entry := mutation.JournalEntry{
			Ops: []mutation.JournalOp{{
				ID:      "op",
				Key:     "K",
				Kind:    tc.kind,
				Status:  "applied",
				Changes: []mutation.Change{tc.change},
			}},
		}
		inverse, refused := mutation.InverseOps(entry)
		if len(inverse) != 0 {
			t.Fatalf("inverse = %+v, want none for a non-reversible %s change", inverse, tc.kind)
		}
		if len(refused) != 1 {
			t.Fatalf("refused = %+v, want exactly one refusal for %s", refused, tc.kind)
		}
		if refused[0].Kind != tc.kind {
			t.Errorf("refused kind = %q, want %q", refused[0].Kind, tc.kind)
		}
	}
}

// TestItemsUpdateChangesUseReplaceSafeFieldNames pins the naming contract
// documented on itemsUpdateChanges: tags/collections are whole-list REPLACEs,
// so they must be recorded as "tags_set"/"collections_set", never the bare
// "tags"/"collections" names reversibleFields treats as reversible per-item
// membership toggles. Emitting "tags" would let journal undo invert a
// full-list REPLACE into a bogus per-tag removal -- undo has no way to know
// the whole list was replaced rather than one tag added.
func TestItemsUpdateChangesUseReplaceSafeFieldNames(t *testing.T) {
	body := map[string]any{
		"title":       "New Title",
		"tags":        []map[string]any{{"tag": "ml"}},
		"collections": []string{"COL1"},
		"version":     3,
	}
	changes := itemsUpdateChanges(body)

	byField := map[string]mutation.Change{}
	for _, c := range changes {
		byField[c.Field] = c
	}

	if _, ok := byField["tags"]; ok {
		t.Error(`itemsUpdateChanges emitted Field:"tags"; journal undo would treat a whole-list replace as a reversible per-tag toggle`)
	}
	if _, ok := byField["collections"]; ok {
		t.Error(`itemsUpdateChanges emitted Field:"collections"; journal undo would treat a whole-list replace as a reversible per-collection toggle`)
	}
	if _, ok := byField["title"]; !ok {
		t.Error("itemsUpdateChanges dropped the title change")
	}
	if _, ok := byField["tags_set"]; !ok {
		t.Error(`itemsUpdateChanges did not emit Field:"tags_set" for a tags update`)
	}
	if _, ok := byField["collections_set"]; !ok {
		t.Error(`itemsUpdateChanges did not emit Field:"collections_set" for a collections update`)
	}
	if _, ok := byField["version"]; ok {
		t.Error("itemsUpdateChanges emitted a change for the version precondition, which is not a user-visible edit")
	}
	if len(changes) != 3 {
		t.Fatalf("changes = %+v, want 3 (title, tags_set, collections_set; version excluded)", changes)
	}

	// The safety property the naming buys: every Change itemsUpdateChanges can
	// produce must be refused by InvertChange, not silently inverted.
	for _, c := range changes {
		if _, ok := mutation.InvertChange(c); ok {
			t.Errorf("InvertChange(%+v) = ok, want refused (itemsUpdateChanges output must never be treated as reversible)", c)
		}
	}
}
