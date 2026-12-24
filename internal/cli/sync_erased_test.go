// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// What the mirror keeps and drops when objects are erased on a plane that has
// no deletion feed. The fake's feed stays empty, as the desktop's does.

package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"zotio/internal/store"
)

func erasedTestSync(t *testing.T, baseURL, dbPath string, args ...string) {
	t.Helper()
	args = append([]string{"--resources", deletedFeedResources}, args...)
	if _, err := runDeletedFeedSync(t, baseURL, dbPath, args...); err != nil {
		t.Fatalf("sync %v: %v", args, err)
	}
}

func erasedTestOpen(t *testing.T, dbPath string) *store.Store {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func erasedTestHasFulltext(t *testing.T, db *store.Store, key string) bool {
	t.Helper()
	_, ok, err := db.Fulltext(key)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// A full sync removes the text of an erased attachment, including text an
// earlier sweep left behind without its item row.
func TestSyncFullRemovesErasedFulltext(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, srv.URL+"/users/0", dbPath)

	const leftover = "GONE2345"
	db := erasedTestOpen(t, dbPath)
	if _, err := db.UpsertFulltextContext(context.Background(), []string{leftover},
		[]json.RawMessage{json.RawMessage(`{"content":"leftover"}`)}, "test", map[string]int{leftover: 3}); err != nil {
		t.Fatal(err)
	}

	fake.set("items", deletedFeedItem(deletedFeedKeepKey, 8, `"itemType":"book","title":"Kept item"`))
	erasedTestSync(t, srv.URL+"/users/0", dbPath, "--full")

	for _, key := range []string{deletedFeedChildKey, leftover} {
		if erasedTestHasFulltext(t, db, key) {
			t.Errorf("full text of erased %s is still stored", key)
		}
	}
}

// With one worker the items sweep runs before the trash pass has stored the
// row, so the sweep alone cannot tell a trashed attachment from an erased one.
func TestSyncFullKeepsFulltextOfNewlyTrashedAttachment(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, srv.URL+"/users/0", dbPath)

	fake.set("items",
		deletedFeedItem(deletedFeedItemKey, 9, `"itemType":"book","title":"Ghost zebra item"`),
		deletedFeedItem(deletedFeedKeepKey, 8, `"itemType":"book","title":"Kept item"`))
	fake.set("items/trash", deletedFeedItem(deletedFeedChildKey, 11,
		`"itemType":"attachment","parentItem":"`+deletedFeedItemKey+`","deleted":1`))
	erasedTestSync(t, srv.URL+"/users/0", dbPath, "--full", "--concurrency", "1")

	if !erasedTestHasFulltext(t, erasedTestOpen(t, dbPath), deletedFeedChildKey) {
		t.Errorf("full text of a trashed attachment was removed; it must survive a restore")
	}
}

// trashedErasedTestMirror mirrors the ghost item and its attachment, then
// syncs the item's move to the trash: the attachment stays a live row that
// only the trashed parent above it hides.
func trashedErasedTestMirror(t *testing.T) (*deletedFeedFake, string, string) {
	t.Helper()
	syncTestWithHumanFriendly(t, false)
	fastRetryBackoff(t)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, base, dbPath)
	fake.set("items",
		deletedFeedItem(deletedFeedChildKey, 9, `"itemType":"attachment","parentItem":"`+deletedFeedItemKey+`","title":"Ghost zebra pdf"`),
		deletedFeedItem(deletedFeedKeepKey, 8, `"itemType":"book","title":"Kept item"`))
	fake.set("items/trash", deletedFeedItem(deletedFeedItemKey, 11, `"itemType":"book","title":"Ghost zebra item","deleted":1`))
	fake.version = 11
	erasedTestSync(t, base, dbPath)
	return fake, base, dbPath
}

func erasedTestHas(t *testing.T, db *store.Store, resource, key string) bool {
	t.Helper()
	ids, err := db.ResourceIDs(resource)
	if err != nil {
		t.Fatal(err)
	}
	return ids[key]
}

// Emptying the trash erases the item's children too. A failed check keeps the
// trash row, and with it the children hidden, until a sync can settle them.
func TestSyncIncrementalEmptiedTrashReapsChildren(t *testing.T) {
	fake, base, dbPath := trashedErasedTestMirror(t)
	fake.set("items", deletedFeedItem(deletedFeedKeepKey, 8, `"itemType":"book","title":"Kept item"`))
	fake.set("items/trash")
	fake.version = 12

	fake.keyedStatus = 500
	erasedTestSync(t, base, dbPath)
	db := erasedTestOpen(t, dbPath)
	if !erasedTestHas(t, db, "items-trash", deletedFeedItemKey) {
		t.Errorf("trash row dropped although its children could not be checked")
	}

	fake.keyedStatus = 0
	erasedTestSync(t, base, dbPath)
	for _, resource := range []string{"items", "items-trash", "fulltext"} {
		for _, key := range []string{deletedFeedItemKey, deletedFeedChildKey} {
			if erasedTestHas(t, db, resource, key) {
				t.Errorf("%s/%s survived the emptied trash", resource, key)
			}
		}
	}
	if hits, err := db.SearchContext(context.Background(), "zebra", -1); err != nil || len(hits) != 0 {
		t.Errorf("search hits = %d, err %v; want none", len(hits), err)
	}
	if n, err := db.PendingWriteCount(); err != nil || n != 0 {
		t.Errorf("pending writes = %d, err %v; want no deletion markers", n, err)
	}
}

// A child that moved away before the purge, and a child zotio created that the
// plane does not list yet, both survive it.
func TestSyncIncrementalEmptiedTrashKeepsSurvivingChildren(t *testing.T) {
	fake, base, dbPath := trashedErasedTestMirror(t)
	const created = "NEWC2345"
	db := erasedTestOpen(t, dbPath)
	if err := db.CreateMirroredItem(created, json.RawMessage(`{"key":"`+created+`","data":{"key":"`+created+`","itemType":"note","parentItem":"`+deletedFeedItemKey+`","note":"x"}}`),
		[]byte(`[{"field":"item","add":"note"}]`)); err != nil {
		t.Fatal(err)
	}
	// Version 9 keeps the moved child out of the items pass, so only the
	// keyed read can report its new parent.
	fake.set("items",
		deletedFeedItem(deletedFeedChildKey, 9, `"itemType":"attachment","parentItem":"`+deletedFeedKeepKey+`","title":"Ghost zebra pdf"`),
		deletedFeedItem(deletedFeedKeepKey, 8, `"itemType":"book","title":"Kept item"`))
	fake.set("items/trash")
	fake.version = 12
	erasedTestSync(t, base, dbPath)

	raw, err := db.Get("items", deletedFeedChildKey)
	if err != nil || !strings.Contains(string(raw), deletedFeedKeepKey) {
		t.Errorf("moved child = %s, err %v; want it under %s", raw, err, deletedFeedKeepKey)
	}
	if !erasedTestHasFulltext(t, db, deletedFeedChildKey) {
		t.Errorf("moved attachment lost its full text")
	}
	if !erasedTestHas(t, db, "items", created) {
		t.Errorf("unlisted create was reaped")
	}
}

// A permanent delete cascades through the mirror's parent links, which can be
// stale: a child that had moved must come back with what hangs below it, while
// a lagging plane and a child deleted by name stay suppressed.
func TestSyncRestoresChildMovedBeforePermanentDelete(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fastRetryBackoff(t)
	const (
		moved      = "MOVE2345"
		below      = "ANNO2345"
		deleted    = "DELE2345"
		belowExtra = `"itemType":"annotation","parentItem":"` + moved + `"`
	)
	parent := deletedFeedItem(deletedFeedItemKey, 5, `"itemType":"book","title":"Old parent"`)
	other := deletedFeedItem(deletedFeedKeepKey, 5, `"itemType":"book","title":"New parent"`)
	child := func(key string, version int, under string) deletedFeedObject {
		return deletedFeedItem(key, version, `"itemType":"attachment","parentItem":"`+under+`"`)
	}
	annotation := deletedFeedItem(below, 5, belowExtra)
	fake := newDeletedFeedFake("/users/0")
	fake.set("items", parent, other, child(moved, 5, deletedFeedItemKey), child(deleted, 5, deletedFeedItemKey), annotation)
	fake.set("items/trash")
	fake.set("collections")
	fake.set("searches")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	erasedTestSync(t, base, dbPath)

	db := erasedTestOpen(t, dbPath)
	for _, key := range []string{deletedFeedItemKey, deleted} {
		if err := db.ReapMirroredItem(key); err != nil {
			t.Fatal(err)
		}
	}
	stored := func(want bool, label string, keys ...string) {
		t.Helper()
		for _, key := range keys {
			if got := erasedTestHas(t, db, "items", key); got != want {
				t.Errorf("%s: %s stored = %v, want %v", label, key, got, want)
			}
		}
	}

	// The plane has seen neither the move nor the delete.
	erasedTestSync(t, base, dbPath, "--full")
	stored(false, "lagging plane", moved, below, deleted)

	fake.set("items", other, child(moved, 11, deletedFeedKeepKey), child(deleted, 11, deletedFeedKeepKey), annotation)
	fake.version = 11
	fake.keyedStatus = 500
	erasedTestSync(t, base, dbPath)
	stored(true, "after the move", moved)
	stored(false, "failed refetch", below, deleted)

	fake.keyedStatus = 0
	erasedTestSync(t, base, dbPath)
	stored(true, "retry", moved, below)
	stored(false, "deleted by name", deletedFeedItemKey, deleted)
}

// An expired field marker is retired only together with the plane's copy of the
// object, which a quiet incremental pass never lists again. The mirrored write
// carries a newer version than the plane, and the plane still wins.
func TestSyncExpiredWriteTakesThePlaneCopy(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fastRetryBackoff(t)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	erasedTestSync(t, base, dbPath)

	db := erasedTestOpen(t, dbPath)
	written := json.RawMessage(`{"key":"` + deletedFeedKeepKey + `","version":12,"data":{"key":"` + deletedFeedKeepKey + `","version":12,"itemType":"book","tags":[{"tag":"foo"}]}}`)
	if err := db.UpsertMirroredWrite("items", deletedFeedKeepKey, written, []byte(`[{"field":"tags","add":"foo"}]`)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec(`UPDATE pending_writes SET written_at = ?`, time.Now().Add(-2*pendingWriteTTL)); err != nil {
		t.Fatal(err)
	}
	check := func(wantFoo bool, wantMarkers int) {
		t.Helper()
		raw, err := db.Get("items", deletedFeedKeepKey)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(raw), "foo"); got != wantFoo {
			t.Errorf("replayed tag mirrored = %v, want %v: %s", got, wantFoo, raw)
		}
		if n, err := db.PendingWriteCount(); err != nil || n != wantMarkers {
			t.Errorf("pending writes = %d, err %v; want %d", n, err, wantMarkers)
		}
	}

	fake.keyedStatus = 500
	erasedTestSync(t, base, dbPath)
	check(true, 1)

	fake.keyedStatus = 0
	erasedTestSync(t, base, dbPath)
	check(false, 0)
}

// On the desktop the keyed listing hides trashed items and what hangs below
// them, adds children nobody asked for, and ignores collectionKey altogether.
// Only a 404 for the object itself may count as absence.
func TestReadByKeyOnTheDesktopPlaneNeverTakesAHiddenKeyForErased(t *testing.T) {
	object := func(key string) string { return `{"key":"` + key + `","version":1,"data":{"key":"` + key + `"}}` }
	// What the single-object routes hold, trashed objects included.
	held := map[string]bool{
		"items/LIVE2345": true, "items/TRSH2345": true, "items/UNDR2345": true,
		"collections/COLL2345": true, "collections/TRCL2345": true,
	}
	routeLocalAPIToHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		route := strings.TrimPrefix(r.URL.Path, "/api/users/0/")
		if r.URL.Query().Has("limit") {
			t.Errorf("keyed read %s sent a limit, which cuts the desktop's listing", r.URL)
		}
		switch {
		case route == "items":
			// TRSH2345 and UNDR2345 are hidden; NOTE2345 is LIVE2345's child.
			_, _ = w.Write([]byte("[" + object("LIVE2345") + "," + object("NOTE2345") + "]"))
		case route == "collections":
			_, _ = w.Write([]byte("[" + object("OTHR2345") + "," + object("COLL2345") + "]"))
		case held[route]:
			_, _ = w.Write([]byte(object(route[strings.Index(route, "/")+1:])))
		default:
			http.NotFound(w, r)
		}
	}))
	c := syncTestClient("http://localhost:23119/api/users/0")

	for _, tc := range []struct {
		path, keyParam string
		keys, absent   []string
	}{
		{"/items", "itemKey", []string{"LIVE2345", "TRSH2345", "UNDR2345", "GONE2345"}, []string{"GONE2345"}},
		{"/collections", "collectionKey", []string{"COLL2345", "TRCL2345", "GONE2345"}, []string{"GONE2345"}},
	} {
		absent, err := confirmAbsent(context.Background(), c, tc.path, tc.keyParam, map[string]string{"includeTrashed": "1"}, tc.keys, 0)
		if err != nil || !slices.Equal(absent, tc.absent) {
			t.Errorf("%s absent = %v, err %v; want %v", tc.path, absent, err, tc.absent)
		}
	}
}
