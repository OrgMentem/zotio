// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"zotio/internal/client"
	"zotio/internal/mutation"
	"zotio/internal/store"
)

func TestTrashEmptyRejectsOverflowingAge(t *testing.T) {
	p := newMultiPlane(t, trashEmptyFixture())
	cmd := newItemsTrashEmptyCmd(&rootFlags{asJSON: true, yes: true, allowDestructive: true, maxChanges: -1})
	_, err := runKeyed(t, cmd, "", "--older-than", "106752d")
	if err == nil || ExitCode(err) != 2 || p.reads != 0 || p.writeCount() != 0 {
		t.Fatalf("err=%v reads=%d writes=%d; an overflowing age must not select the entire trash", err, p.reads, p.writeCount())
	}
}

func TestTrashEmptyRefusesIncompleteSelectionBeforeDeleting(t *testing.T) {
	rows := make([]map[string]any, zoteroPageMax)
	for i := range rows {
		rows[i] = map[string]any{"key": itemsCreateWebTestKey(i), "version": 1, "meta": map[string]int{"numChildren": 0}}
	}
	for _, tc := range []struct {
		name, total string
		page        []map[string]any
	}{
		{"repeated page", "", rows},
		{"early end", "3", rows[:2]},
		// With no dates or parent links the keys decide deletion order.
		// ITEMK222 must come before the unguarded item.
		{"missing version", "", []map[string]any{rows[0], {"key": "ZZZZAB23", "meta": map[string]int{"numChildren": 0}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helpersTestIsolateConfigEnv(t)
			var deletes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deletes.Add(1)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if tc.total != "" {
					w.Header().Set("Total-Results", tc.total)
				}
				_ = json.NewEncoder(w).Encode(tc.page)
			}))
			t.Cleanup(srv.Close)
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			cmd := newItemsTrashEmptyCmd(&rootFlags{asJSON: true, yes: true, allowDestructive: true, maxChanges: -1})
			_, err := runKeyed(t, cmd, "")
			if err == nil || deletes.Load() != 0 {
				t.Fatalf("err=%v DELETEs=%d, want refusal before the first delete", err, deletes.Load())
			}
		})
	}
}

func TestItemsTrashEmptyJournalsUnresolvedDelete(t *testing.T) {
	const key = "TRASH001"
	helpersTestIsolateConfigEnv(t)
	withJournal(t)
	var deletes, reconciliationReads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/0/items/trash":
			_, _ = w.Write([]byte(`[{"key":"TRASH001","version":7,"meta":{"numChildren":0}}]`))
		case r.Method == http.MethodDelete && r.URL.Path == "/users/0/items/"+key:
			deletes.Add(1)
			if version := r.Header.Get("If-Unmodified-Since-Version"); version != "7" {
				t.Errorf("DELETE precondition = %q, want 7", version)
			}
			http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
		case r.Method == http.MethodGet && r.URL.Path == "/users/0/items/"+key:
			reconciliationReads.Add(1)
			if deletes.Load() != 1 {
				t.Error("reconciliation GET arrived before the DELETE")
			}
			writeGuardObject(w, key, 7, map[string]any{"deleted": 1})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	flags := &rootFlags{asJSON: true, yes: true, allowDestructive: true, maxChanges: -1}
	env, err := runKeyed(t, newItemsTrashEmptyCmd(flags), "")
	if !client.IsAmbiguousWriteError(err) || apiStatus(err) != http.StatusGatewayTimeout {
		t.Fatalf("trash empty error = %v, want ambiguous gateway timeout", err)
	}
	if deletes.Load() != 1 || reconciliationReads.Load() != 1 {
		t.Fatalf("DELETEs = %d, reconciliation GETs = %d, want one of each", deletes.Load(), reconciliationReads.Load())
	}
	if env.Result == nil || len(env.Result.Items) != 1 || env.Result.Items[0].Status != "failed" {
		t.Fatalf("result = %+v, want one failed delete", env.Result)
	}
	reason, _ := env.Result.Items[0].Reason.(map[string]any)
	if reason["outcome"] != "unknown" || reason["committed"] != true {
		t.Fatalf("delete reason = %#v, want committed unknown outcome", env.Result.Items[0].Reason)
	}
	entry := requireJournaledUnknownOutcome(t, env)
	inverse, refused := mutation.InverseOps(entry)
	if len(inverse) != 0 || len(refused) != 1 || refused[0].Key != key || !strings.Contains(refused[0].Reason, "write outcome is unknown") {
		t.Fatalf("undo = %+v, refusals = %+v, want an unknown-outcome refusal for %s", inverse, refused, key)
	}
}

func TestItemsTrashEmptyRequiresLiveSelection(t *testing.T) {
	t.Run("ignores stale cached trash", func(t *testing.T) {
		helpersTestIsolateConfigEnv(t)
		const staleKey = "STALE001"
		p := newMultiPlane(t, map[string]*multiPlaneItem{staleKey: {version: 6, deleted: true}})
		// An auto read caches the trash; --data-source live would bypass it.
		displayFlags := &rootFlags{asJSON: true}
		runTrashWithFlags(t, displayFlags)
		const key = "TRASH234"
		p.mu.Lock()
		p.items[staleKey].deleted = false
		p.items[key] = &multiPlaneItem{version: 7, deleted: true}
		p.mu.Unlock()
		out, _ := runTrashWithFlags(t, displayFlags)
		if rows := trashResults(t, out); len(rows) != 1 || rows[0]["key"] != staleKey {
			t.Fatalf("display rows = %+v, want the cached key %s", rows, staleKey)
		}

		flags := &rootFlags{asJSON: true, allowDestructive: true, maxChanges: -1}
		preview, err := runKeyed(t, newItemsTrashEmptyCmd(flags), key, "--keys-from", "-")
		if err != nil || len(preview.Plan.Operations) != 1 || preview.Plan.Operations[0].Key != key {
			t.Fatalf("preview plan = %+v, error = %v; want live key %s", preview.Plan, err, key)
		}
		if p.writeCount() != 0 {
			t.Fatal("preview wrote to Zotero")
		}

		p.mu.Lock()
		p.items[key].version = 8
		p.mu.Unlock()
		flags.yes = true
		applied, err := runKeyed(t, newItemsTrashEmptyCmd(flags), key, "--keys-from", "-")
		if err != nil || applied.Result == nil || applied.Result.Summary.Applied != 1 {
			t.Fatalf("apply result = %+v, error = %v; want one successful delete", applied.Result, err)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if len(p.writes) != 1 || p.writes[0].method != http.MethodDelete || p.writes[0].key != key || p.writes[0].version != "8" {
			t.Fatalf("writes = %+v, want DELETE %s with live version 8", p.writes, key)
		}
	})

	t.Run("does not fall back to mirror", func(t *testing.T) {
		helpersTestIsolateConfigEnv(t)
		db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
		if err != nil {
			t.Fatal(err)
		}
		_, _, seedErr := db.UpsertBatch("items-trash", []json.RawMessage{
			json.RawMessage(`{"key":"TRASH001","version":7,"data":{"key":"TRASH001","itemType":"book","deleted":1}}`),
		})
		if err := errors.Join(seedErr, db.Close()); err != nil {
			t.Fatalf("seed mirror trash: %v", err)
		}

		var deletes atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/users/0/items/trash":
				// A dropped listing body is a network failure, but DELETE still works.
				w.Header().Set("Content-Length", "2")
				_, _ = w.Write([]byte("["))
			case r.Method == http.MethodDelete && r.URL.Path == "/users/0/items/TRASH001":
				deletes.Add(1)
				w.WriteHeader(http.StatusNoContent)
			default:
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
		flags := &rootFlags{asJSON: true, dataSource: "auto", maxChanges: -1}
		out, _ := runTrashWithFlags(t, flags)
		if rows := trashResults(t, out); len(rows) != 1 || rows[0]["key"] != "TRASH001" {
			t.Fatalf("display rows = %+v, want the mirror key", rows)
		}

		flags.yes, flags.allowDestructive = true, true
		_, err = runKeyed(t, newItemsTrashEmptyCmd(flags), "")
		var readErr *client.BodyReadError
		if !errors.As(err, &readErr) || deletes.Load() != 0 {
			t.Fatalf("trash empty error = %v, DELETEs = %d; want a listing failure and no deletes", err, deletes.Load())
		}
	})
}
