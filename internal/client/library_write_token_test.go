// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package client

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"zotio/internal/config"
)

// Zotero remembers write tokens per API key, not per library. The fake server
// does the same: one token set for every path. The same intent must create in
// both the personal library and a group, while a replay inside one library
// still meets Zotero's 412.
func TestWriteTokenIsScopedToTheDestinationLibrary(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]bool{}
	sent := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("Zotero-Write-Token")
		mu.Lock()
		defer mu.Unlock()
		sent[r.URL.Path] = token
		if token == "" || seen[token] {
			http.Error(w, "Write token already used", http.StatusPreconditionFailed)
			return
		}
		seen[token] = true
		_, _ = w.Write([]byte(`{"success":{"0":"ABCD2345"}}`))
	}))
	defer srv.Close()

	const intent = "0123456789abcdef0123456789abcdef"
	headers := map[string]string{"Zotero-Write-Token": intent}
	post := func(library string) int {
		t.Helper()
		c := New(&config.Config{BaseURL: srv.URL + "/" + library}, 5*time.Second, 0)
		c.NoCache = true
		_, status, _ := c.PostWithHeaders("/items", []map[string]any{{"itemType": "note"}}, headers)
		return status
	}

	if status := post("users/1"); status != http.StatusOK {
		t.Fatalf("personal create status = %d, want 200", status)
	}
	if status := post("groups/2"); status != http.StatusOK {
		t.Fatalf("group create with the same intent status = %d, want 200 (token leaked across libraries)", status)
	}
	if status := post("groups/3"); status != http.StatusOK {
		t.Fatalf("second group create with the same intent status = %d, want 200", status)
	}
	if status := post("groups/2"); status != http.StatusPreconditionFailed {
		t.Fatalf("replay in the same group status = %d, want 412", status)
	}
	if status := post("users/1"); status != http.StatusPreconditionFailed {
		t.Fatalf("replay in the personal library status = %d, want 412", status)
	}
	// One group spelled with leading zeros is the same library, so the same
	// intent there is a replay, not a fresh create.
	if status := post("groups/002"); status != http.StatusPreconditionFailed {
		t.Fatalf("replay in groups/002 status = %d, want 412 (same library as groups/2)", status)
	}
	// The personal token is the caller's own, so a retry of a create an older
	// zotio sent still replays the token that version used.
	personal, group := sent["/users/1/items"], sent["/groups/2/items"]
	if personal != intent || len(group) != 32 {
		t.Fatalf("tokens personal=%q group=%q, want the unchanged intent and a 32-character group token", personal, group)
	}
}
