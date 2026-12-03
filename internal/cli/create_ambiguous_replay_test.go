// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

// A lost create response must refuse automatic retry, not report a plain
// retryable failure: the request may already be committed in Zotero.
func TestIsCommittedCreateConflictRefusesLostWriteResponse(t *testing.T) {
	ambiguous := &client.AmbiguousWriteError{Method: "POST", Path: "/items", Attempts: 1, Err: errors.New("connection reset")}
	if !isCommittedCreateConflict(ambiguous) {
		t.Fatal("isCommittedCreateConflict(lost POST /items response) = false, want true")
	}
	refusal := ambiguousCreateRefusal("import file", "the 1 record(s) starting at record 1", ambiguous)
	for _, want := range []string{"refusing automatic retry", "may already be committed", "duplicates"} {
		if !strings.Contains(refusal.Error(), want) {
			t.Fatalf("refusal = %q, want %q", refusal.Error(), want)
		}
	}
}

// A server can commit a create before answering 500. The write token protects
// a replay, but the caller must still report the unknown outcome as a conflict.
func TestIsCommittedCreateConflictRefusesServerError(t *testing.T) {
	final := &client.APIError{Method: "POST", Path: "/items", StatusCode: 500, Body: "internal error"}
	ambiguous := &client.AmbiguousWriteError{Method: "POST", Path: "/items", Attempts: 4, Err: final}
	if !isCommittedCreateConflict(ambiguous) {
		t.Fatal("isCommittedCreateConflict(retried HTTP 500) = false, want true")
	}
}

func TestItemsCreateRetryForbiddenRetainsUnknownOutcome(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	withJournal(t)
	fastRetryBackoff(t)
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/users/0/items" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Zotero-Write-Token") == "" {
			t.Error("create request has no write token")
		}
		if posts.Add(1) == 1 {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "write forbidden", http.StatusForbidden)
	}))
	defer srv.Close()
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	flags := &rootFlags{yes: true, asJSON: true, via: "web", maxChanges: -1}
	env, err := runKeyed(t, newItemsCreateCmd(flags), "", "--items", `{"itemType":"book","title":"Example"}`)
	if !client.IsAmbiguousWriteError(err) || apiStatus(err) != http.StatusForbidden || posts.Load() != 2 {
		t.Fatalf("create error = %v, attempts = %d; want ambiguous write ending in 403 after two attempts", err, posts.Load())
	}
	assertCreateRouteUnknown(t, env)
	requireJournaledUnknownOutcome(t, env)
}

func requireJournaledUnknownOutcome(t *testing.T, env mutation.Envelope) mutation.JournalEntry {
	t.Helper()
	entry, err := mutation.ReadEntry(helpersTestJournalDir(t), journalRunID(t, env))
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	if len(entry.Ops) != 1 {
		t.Fatalf("journal operations = %+v, want one", entry.Ops)
	}
	reason, _ := entry.Ops[0].Reason.(map[string]any)
	if reason["committed"] != true || reason["outcome"] != "unknown" {
		t.Fatalf("journal reason = %#v, want committed unknown outcome", entry.Ops[0].Reason)
	}
	return entry
}

// A replayed write token answered 412 proves the batch already committed, so
// rerunning the same input must reconcile or refuse instead of duplicating.
func TestCreateBatchWriteTokenIsStableForSamePayload(t *testing.T) {
	payload := []map[string]any{{"itemType": "journalArticle", "title": "Same"}}
	first := createBatchWriteToken("zotio.import.file", "0", payload)
	second := createBatchWriteToken("zotio.import.file", "0", payload)
	if first == "" || first != second {
		t.Fatalf("tokens = %q, %q; want a stable non-empty token", first, second)
	}
	if other := createBatchWriteToken("zotio.import.file", "50", payload); other == first {
		t.Fatal("batch position 50 reused the batch 0 token; identical payloads in different windows must not share a token")
	}
}
