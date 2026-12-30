// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"zotio/internal/store"
)

const (
	restoredSyncBase = "http://localhost:23119/api/users/0"
	restoredSyncItem = "RSTR2345"
	restoredSyncKeep = "KEEP2345"
	restoredSyncGone = "LATE2345"
)

// newRestoredSync mirrors a desktop library at version 20. Since version 10,
// one item went to the trash, one was edited and one was added.
func newRestoredSync(t *testing.T, args ...string) (*deletedFeedFake, string) {
	t.Helper()
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/api/users/0")
	seedDeletedFeedFake(fake)
	fake.version = 20
	fake.set("items",
		deletedFeedItem(restoredSyncKeep, 19, `"itemType":"book","title":"Edited later"`),
		deletedFeedItem(restoredSyncGone, 20, `"itemType":"book","title":"Added later"`))
	fake.set("items/trash", deletedFeedItem(restoredSyncItem, 18, `"itemType":"book","title":"Restored","deleted":1`))
	routeLocalAPIToHandler(t, fake)
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	erasedTestSync(t, restoredSyncBase, dbPath, args...)
	return fake, dbPath
}

// restoreOlderLibrary puts back the database as it was at version 10.
func restoreOlderLibrary(fake *deletedFeedFake) {
	fake.mu.Lock()
	fake.version = 10
	fake.mu.Unlock()
	fake.set("items",
		deletedFeedItem(restoredSyncItem, 5, `"itemType":"book","title":"Restored"`),
		deletedFeedItem(restoredSyncKeep, 6, `"itemType":"book","title":"Before the edit"`))
	fake.set("items/trash")
}

func requireRestoredMirror(t *testing.T, dbPath string) {
	t.Helper()
	db := erasedTestOpen(t, dbPath)
	for resource, want := range map[string]map[string]string{
		"items":       {restoredSyncItem: "Restored", restoredSyncKeep: "Before the edit"},
		"items-trash": {},
	} {
		ids, err := db.ResourceIDs(resource)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != len(want) {
			t.Errorf("%s keys = %v, want %v", resource, ids, want)
		}
		for key, title := range want {
			if got := deletedFeedTitle(t, db, resource, key); got != title {
				t.Errorf("%s/%s title = %q, want %q", resource, key, got, title)
			}
		}
		if v := deletedFeedVersion(t, db, resource); v != 10 {
			t.Errorf("%s checkpoint = %d, want the restored library's 10", resource, v)
		}
	}
}

// One item feed can notice a restored library while the other does not, or is
// not even selected. Both states must still come from the restored library.
func TestSyncRestoredLibraryReplacesBothItemStates(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		// prepare, when set, changes the mirror before the restore.
		prepare func(t *testing.T, db *store.Store)
	}{
		{name: "default", args: []string{"--resources", deletedFeedResources}},
		{name: "one worker", args: []string{"--resources", deletedFeedResources, "--concurrency", "1"}},
		{name: "trash only", args: []string{"--resources", "items-trash"}},
		{name: "head only", args: []string{"--resources", "items-trash", "--latest-only"}},
		{name: "full", args: []string{"--resources", "items-trash", "--full"}},
		{name: "live checkpoint below the restored version", args: []string{"--resources", "items"}, prepare: func(t *testing.T, db *store.Store) {
			if err := db.ResetLibraryVersionContext(t.Context(), "items", restoredSyncBase, 9); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unfinished first pass", args: []string{"--resources", "items"}, prepare: func(t *testing.T, db *store.Store) {
			if _, err := db.ExecWrite(t.Context(), `UPDATE sync_state SET library_version = NULL, cursor_source = NULL, last_synced_at = NULL WHERE resource_type IN ('items', 'items-trash')`); err != nil {
				t.Fatal(err)
			}
			scope := fmt.Sprintf(`{"plane":%q,"mode":"incremental","since":0,"watermark":20,"total_results":2,"listing_version":20}`, restoredSyncBase)
			for _, resource := range []string{"items", "items-trash"} {
				if err := db.SaveSyncResumeStateContext(t.Context(), resource, "1", scope, 1); err != nil {
					t.Fatal(err)
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, dbPath := newRestoredSync(t)
			if tc.prepare != nil {
				tc.prepare(t, erasedTestOpen(t, dbPath))
			}
			restoreOlderLibrary(fake)
			events, err := runDeletedFeedSync(t, restoredSyncBase, dbPath, tc.args...)
			if err != nil {
				t.Fatalf("sync after the restore: %v", err)
			}
			requireRestoredMirror(t, dbPath)
			reported := 0
			for _, ev := range events {
				if ev["reason"] == "library_version_regressed" && strings.HasPrefix(ev["resource"].(string), "items") {
					reported++
				}
			}
			if want := 2; reported != want && tc.name != "full" {
				t.Errorf("library_version_regressed events for items = %d, want one per item state", reported)
			}
			// The next run is an ordinary incremental one.
			fake.mu.Lock()
			fake.version = 11
			fake.mu.Unlock()
			events, err = runDeletedFeedSync(t, restoredSyncBase, dbPath, tc.args...)
			if err != nil {
				t.Fatalf("second sync: %v", err)
			}
			for _, ev := range events {
				if ev["reason"] == "library_version_regressed" && strings.HasPrefix(ev["resource"].(string), "items") {
					t.Errorf("second sync restarted: %v", ev)
				}
			}
		})
	}
}

func TestSyncRepairsLegacyCascadeAfterAChildMoved(t *testing.T) {
	fake, path := newRestoredSync(t)
	db := erasedTestOpen(t, path)
	child := func(parent string) deletedFeedObject {
		return deletedFeedItem(deletedFeedChildKey, 17, `"itemType":"attachment","parentItem":"`+parent+`"`)
	}
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{json.RawMessage(child(restoredSyncGone).raw)}); err != nil {
		t.Fatal(err)
	}
	if err := db.ReapMirroredItem(restoredSyncGone); err != nil {
		t.Fatal(err)
	}
	if err := db.ClearPendingWrite(t.Context(), "items", deletedFeedChildKey); err != nil {
		t.Fatal(err)
	}
	moved := child(restoredSyncKeep)
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{json.RawMessage(moved.raw)}); err != nil {
		t.Fatal(err)
	}
	fake.set("items", deletedFeedItem(restoredSyncKeep, 19, `"itemType":"book","title":"Edited later"`), moved)
	// A whole listing would put the child back and mask a bad repair.
	// Zotero 10 honors since=20, so the child at version 17 is not in it.
	var checked atomic.Bool
	routeLocalAPIToHandler(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Zotero-Version", "10.0.10")
		if strings.HasSuffix(req.URL.Path, "/items/"+deletedFeedChildKey) {
			checked.Store(true)
		}
		fake.ServeHTTP(w, req)
	}))
	if _, err := runDeletedFeedSync(t, restoredSyncBase, path, "--resources", "items"); err != nil {
		t.Fatal(err)
	}
	if !checked.Load() || !erasedTestHas(t, db, "items", deletedFeedChildKey) {
		t.Fatal("repair did not confirm and keep the child that moved to a different parent")
	}
	if marked, err := db.PendingDeletion("items-trash", deletedFeedChildKey); err != nil || marked {
		t.Fatalf("old cascade marker = %v, %v; the plane confirms the move", marked, err)
	}
}

func TestSyncRepairsLegacyDeletionOverAnEdit(t *testing.T) {
	_, path := newRestoredSync(t)
	db := erasedTestOpen(t, path)
	raw, err := db.Get("items", restoredSyncKeep)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReapMirroredItem(restoredSyncKeep); err != nil {
		t.Fatal(err)
	}
	if err := db.ClearPendingWrite(t.Context(), "items", restoredSyncKeep); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{raw}); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordPendingWrite("items", restoredSyncKeep, []byte(`[{"field":"title","add":"An edit"}]`)); err != nil {
		t.Fatal(err)
	}
	if _, err := runDeletedFeedSync(t, restoredSyncBase, path, "--resources", "items"); err != nil {
		t.Fatal(err)
	}
	if ids, err := db.ResourceIDs("items"); err != nil || ids[restoredSyncKeep] {
		t.Fatalf("live keys = %v, %v; deletion must supersede the legacy edit", ids, err)
	}
	if deleted, err := db.PendingDeletion("items", restoredSyncKeep); err != nil || !deleted {
		t.Fatalf("missing repaired live deletion: %t, %v", deleted, err)
	}
}

func TestSyncRepairsLegacyOneSidedDeletion(t *testing.T) {
	fake, path := newRestoredSync(t)
	db := erasedTestOpen(t, path)
	if err := db.ReapMirroredItem(restoredSyncKeep); err != nil {
		t.Fatal(err)
	}
	// An older trash sweep retired only this side while the live API
	// still listed the key. The next change moves it to the trash.
	if err := db.ClearPendingWrite(t.Context(), "items-trash", restoredSyncKeep); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.version = 21
	fake.mu.Unlock()
	fake.set("items", deletedFeedItem(restoredSyncGone, 20, `"itemType":"book","title":"Added later"`))
	fake.set("items/trash", deletedFeedItem(restoredSyncKeep, 21, `"itemType":"book","title":"Purged","deleted":1`))
	if _, err := runDeletedFeedSync(t, restoredSyncBase, path, "--resources", "items"); err != nil {
		t.Fatal(err)
	}
	for _, resource := range []string{"items", "items-trash"} {
		keys, err := db.ResourceIDs(resource)
		if err != nil || keys[restoredSyncKeep] {
			t.Fatalf("%s keys = %v, %v; purged key must not return", resource, keys, err)
		}
		if marked, err := db.PendingDeletion(resource, restoredSyncKeep); err != nil || !marked {
			t.Fatalf("%s marker = %v, %v; want both guards until confirmed absent", resource, marked, err)
		}
	}
}

// The pass that succeeds replaces the checkpoint that showed the restore, and
// the library can grow past the old version. The next run must still finish.
func TestSyncRestoredLibraryRetriesAfterAFailedPass(t *testing.T) {
	for _, failing := range []string{"items", "items/trash"} {
		t.Run(failing, func(t *testing.T) {
			fake, dbPath := newRestoredSync(t)
			db := erasedTestOpen(t, dbPath)
			kept := map[string]string{"items": "items", "items/trash": "items-trash"}[failing]
			if err := db.ResetLibraryVersionContext(t.Context(), kept, restoredSyncBase, 9); err != nil {
				t.Fatal(err)
			}
			restoreOlderLibrary(fake)
			fake.failList = failing
			if _, err := runDeletedFeedSync(t, restoredSyncBase, dbPath, "--resources", "items-trash", "--concurrency", "1"); err == nil {
				t.Fatal("sync with a failing listing succeeded")
			}
			fake.mu.Lock()
			fake.failList = ""
			fake.version = 40
			fake.mu.Unlock()
			if _, err := runDeletedFeedSync(t, restoredSyncBase, dbPath, "--resources", "items-trash"); err != nil {
				t.Fatalf("retry: %v", err)
			}
			for _, resource := range []string{"items", "items-trash"} {
				if v := deletedFeedVersion(t, db, resource); v != 40 {
					t.Errorf("%s checkpoint = %d, want 40", resource, v)
				}
				if err := db.ResetLibraryVersionContext(t.Context(), resource, restoredSyncBase, 10); err != nil {
					t.Fatal(err)
				}
			}
			requireRestoredMirror(t, dbPath)
			if v := deletedFeedVersion(t, db, store.ItemsRestoredResource); v != 0 {
				t.Errorf("restored-library record = %d after a complete run, want 0", v)
			}
		})
	}
}

// A desktop that sends no version hides the restore from the check before the
// run. The pass that notices it repairs its own state, and the next run both.
func TestSyncRestoredLibraryNoticedByOnePass(t *testing.T) {
	fake, dbPath := newRestoredSync(t)
	restoreOlderLibrary(fake)
	routeLocalAPIToHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if limit := r.URL.Query().Get("limit"); limit == "1" {
			http.Error(w, "busy", http.StatusBadRequest)
			return
		}
		fake.ServeHTTP(w, r)
	}))
	for range 2 {
		if _, err := runDeletedFeedSync(t, restoredSyncBase, dbPath, "--resources", "items-trash"); err != nil {
			t.Fatal(err)
		}
	}
	requireRestoredMirror(t, dbPath)
}

// A pending edit survives the restore of a library that still has the item.
func TestSyncRestoredLibrarySettlesPendingWrites(t *testing.T) {
	fake, dbPath := newRestoredSync(t)
	db := erasedTestOpen(t, dbPath)
	for _, key := range []string{restoredSyncItem, restoredSyncGone} {
		resource := "items"
		if key == restoredSyncItem {
			resource = "items-trash"
		}
		if err := db.RecordPendingWrite(resource, key, []byte(`[{"field":"extra","add":"note"}]`)); err != nil {
			t.Fatal(err)
		}
	}
	restoreOlderLibrary(fake)
	events, err := runDeletedFeedSync(t, restoredSyncBase, dbPath, "--resources", "items")
	if err != nil {
		t.Fatal(err)
	}
	deleted, _ := json.Marshal(deletedFeedSummary(t, events)["deleted_upstream"])
	if string(deleted) != `[{"key":"LATE2345","resource":"items"}]` {
		t.Errorf("deleted_upstream = %s, want only the item the restored library lacks", deleted)
	}
	if pending, err := db.PendingWrites("items-trash"); err != nil || len(pending) != 1 {
		t.Errorf("pending trash writes = %v, %v; want the edit of the restored item", pending, err)
	}
}

// The default page cap would stop every automatic full pass of a large library
// at the same page.
func TestSyncAutomaticFullPassIgnoresTheDefaultCap(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	world := &synccoreResumeWorld{version: 60}
	server := httptest.NewServer(http.HandlerFunc(world.serve))
	defer server.Close()
	c := syncTestClient(server.URL)
	for _, chosen := range []bool{false, true} {
		db := syncTestOpenStore(t)
		if err := db.SaveLibraryVersion("items", c.Plane(), 500); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		if !chosen {
			ctx = context.WithValue(ctx, syncDefaultPageCapContextKey{}, true)
		}
		result := syncResource(ctx, c, db, "items", 0, false, 1, false)
		if chosen != (result.Err != nil) {
			t.Errorf("cap chosen by the user = %t: error = %v", chosen, result.Err)
		}
		db.Close()
	}
}

// The full text of a restored library is older too: a document can return to a
// version that no since filter would list.
func TestSyncRestoredLibraryRereadsFulltext(t *testing.T) {
	fake, dbPath := newRestoredSync(t)
	fulltextVersion := 19
	routeLocalAPIToHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/api/users/0") {
		case "/fulltext":
			if r.URL.Query().Get("since") >= fmt.Sprintf("%02d", fulltextVersion) {
				_, _ = w.Write([]byte(`{}`))
				return
			}
			w.Header().Set("Last-Modified-Version", fmt.Sprint(fulltextVersion))
			fmt.Fprintf(w, `{%q:%d}`, restoredSyncKeep, fulltextVersion)
		case "/items/" + restoredSyncKeep + "/fulltext":
			fmt.Fprintf(w, `{"content":"text %d"}`, fulltextVersion)
		default:
			fake.ServeHTTP(w, r)
		}
	}))
	erasedTestSync(t, restoredSyncBase, dbPath, "--fulltext")
	restoreOlderLibrary(fake)
	fulltextVersion = 7
	// The restore is noticed by a run that reads no full text.
	erasedTestSync(t, restoredSyncBase, dbPath)
	erasedTestSync(t, restoredSyncBase, dbPath, "--fulltext")
	raw, found, err := erasedTestOpen(t, dbPath).Fulltext(restoredSyncKeep)
	if err != nil || !found || !strings.Contains(string(raw), "text 7") {
		t.Errorf("full text = %s, %t, %v; want the restored document", raw, found, err)
	}
}

// pendingTrashMove mirrors an item with an unconfirmed edit that Zotero then
// moves to the trash without the edit.
func pendingTrashMove(t *testing.T) (*deletedFeedFake, string, string) {
	t.Helper()
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	base, dbPath := srv.URL+"/users/0", filepath.Join(t.TempDir(), "sync.db")
	erasedTestSync(t, base, dbPath)
	db := erasedTestOpen(t, dbPath)
	if err := db.UpsertMirroredWrite("items", deletedFeedKeepKey,
		json.RawMessage(`{"key":"`+deletedFeedKeepKey+`","data":{"key":"`+deletedFeedKeepKey+`","itemType":"book","title":"My edit"}}`),
		[]byte(`[{"field":"title","add":"My edit","was":["Kept item"]}]`)); err != nil {
		t.Fatal(err)
	}
	return fake, base, dbPath
}

func pendingItemWrites(t *testing.T, dbPath string) int {
	t.Helper()
	pending, err := erasedTestOpen(t, dbPath).PendingWrites("items")
	if err != nil {
		t.Fatal(err)
	}
	return len(pending)
}

func TestFullSyncKeepsPendingEditOfItemMovedToTrash(t *testing.T) {
	for _, concurrency := range []string{"1", "4"} {
		fake, base, dbPath := pendingTrashMove(t)
		live := fake.lists["items"]
		fake.mu.Lock()
		fake.version = 11
		fake.lists["items"] = live[:2]
		fake.lists["items/trash"] = []deletedFeedObject{deletedFeedItem(deletedFeedKeepKey, 11, `"itemType":"book","title":"Kept item","deleted":1`)}
		fake.mu.Unlock()
		events, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources, "--full", "--concurrency", concurrency)
		if err != nil {
			t.Fatal(err)
		}
		if got := deletedFeedSummary(t, events)["deleted_upstream"].([]any); len(got) != 0 {
			t.Errorf("deleted_upstream = %v; the item is only in the trash", got)
		}
		if n := pendingItemWrites(t, dbPath); n != 1 {
			t.Fatalf("pending edits after the move = %d, want 1", n)
		}
		// Taken out of the trash, the lagging copy still lacks the edit.
		fake.mu.Lock()
		fake.version = 12
		fake.lists["items"] = append(live[:2:2], deletedFeedItem(deletedFeedKeepKey, 12, `"itemType":"book","title":"Kept item"`))
		fake.lists["items/trash"] = nil
		fake.mu.Unlock()
		erasedTestSync(t, base, dbPath)
		if got := deletedFeedTitle(t, erasedTestOpen(t, dbPath), "items", deletedFeedKeepKey); got != "My edit" {
			t.Errorf("restored item title = %q, want the pending edit", got)
		}
	}
}

func TestFullSyncReportsPendingEditOfErasedItem(t *testing.T) {
	fake, base, dbPath := pendingTrashMove(t)
	fake.mu.Lock()
	fake.version = 11
	fake.lists["items"] = fake.lists["items"][:2]
	fake.mu.Unlock()
	// The trash listing fails: one listing alone proves nothing about the item.
	fake.failList = "items/trash"
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items", "--full"); err == nil {
		t.Fatal("sync with a failing trash listing succeeded")
	}
	if n := pendingItemWrites(t, dbPath); n != 1 {
		t.Fatalf("pending edits after an incomplete run = %d, want 1", n)
	}
	fake.mu.Lock()
	fake.failList = ""
	fake.mu.Unlock()
	events, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items", "--full")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(deletedFeedSummary(t, events)["deleted_upstream"])
	if want := `[{"key":"` + deletedFeedKeepKey + `","resource":"items"}]`; string(got) != want {
		t.Errorf("deleted_upstream = %s, want %s", got, want)
	}
	if n := pendingItemWrites(t, dbPath); n != 0 {
		t.Errorf("pending edits of an erased item = %d, want 0", n)
	}
}

// An item that moves between the two listings of one run is in neither.
func TestFullSyncKeepsPendingEditOfItemMovedBetweenListings(t *testing.T) {
	fake, _, dbPath := pendingTrashMove(t)
	db := erasedTestOpen(t, dbPath)
	if err := db.UpsertMirroredWrite("items", deletedFeedKeepKey,
		json.RawMessage(`{"key":"`+deletedFeedKeepKey+`","data":{"key":"`+deletedFeedKeepKey+`","itemType":"book","title":"My edit"}}`),
		[]byte(`[{"field":"title","add":"My edit","was":["Kept item"]}]`)); err != nil {
		t.Fatal(err)
	}
	var walked atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/users/0/items" && !walked.Swap(true) {
			// The trash was listed before: with one worker the passes run in
			// the order they were asked for.
			fake.mu.Lock()
			fake.version = 11
			fake.lists["items/trash"] = []deletedFeedObject{deletedFeedItem(deletedFeedKeepKey, 11, `"itemType":"book","title":"Kept item","deleted":1`)}
			fake.lists["items"] = fake.lists["items"][:2]
			fake.mu.Unlock()
		}
		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()
	events, err := runDeletedFeedSync(t, srv.URL+"/users/0", dbPath, "--resources", "items-trash,items", "--full", "--concurrency", "1")
	if err != nil {
		t.Fatal(err)
	}
	if !walked.Load() {
		t.Fatal("the item never moved")
	}
	if got := deletedFeedSummary(t, events)["deleted_upstream"].([]any); len(got) != 0 {
		t.Errorf("deleted_upstream = %v; the item moved to the trash", got)
	}
	if n := pendingItemWrites(t, dbPath); n != 1 {
		t.Errorf("pending edits = %d, want 1", n)
	}
}

// A library replacement must not carry an edit of the old library over to an
// object of the new one, nor report it as deleted.
func TestLibraryReplacementForgetsPendingEditsOfTheOldLibrary(t *testing.T) {
	fake, base, dbPath := newLibrarySync(t)
	db := erasedTestOpen(t, dbPath)
	for _, index := range []int{0, 1} {
		if err := db.RecordPendingWrite("items", synccoreKey(index), []byte(`[{"field":"title","add":"Edit of the first library"}]`)); err != nil {
			t.Fatal(err)
		}
	}
	// An edit whose row moved to the trash, and a create that names no library.
	if err := db.RecordPendingWrite("items", synccoreKey(900), []byte(`[{"field":"title","add":"Edit of the first library"}]`)); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateMirroredItem("NEWK2345", json.RawMessage(`{"key":"NEWK2345","data":{"key":"NEWK2345","itemType":"book"}}`), []byte(`[{"field":"item","add":{"itemType":"book"}}]`)); err != nil {
		t.Fatal(err)
	}
	openLibrary(fake, librarySyncSecond, 5, 1000, 2)
	fake.set("items/trash", librarySyncObject(librarySyncSecond, 0, 5, `"itemType":"book","title":"Other","deleted":1`))
	events, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources, "--full", "--max-pages", "0")
	if err != nil {
		t.Fatal(err)
	}
	if got := deletedFeedSummary(t, events)["deleted_upstream"].([]any); len(got) != 0 {
		t.Errorf("deleted_upstream = %v; nothing was deleted", got)
	}
	if n := pendingItemWrites(t, dbPath); n != 0 {
		t.Errorf("pending edits of the replaced library = %d, want 0", n)
	}
}
