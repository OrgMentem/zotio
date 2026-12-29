// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// What the mirror keeps and drops when objects are erased on a plane that has
// no deletion feed. The fake's feed stays empty, as the desktop's does.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	_, summary, err := runDeletedFeedSyncSummary(t, base, dbPath, "--resources", deletedFeedResources)
	if err != nil {
		t.Fatal(err)
	}
	stored(true, "retry", moved, below)
	if summary.Upserted == 0 {
		t.Errorf("restored rows did not count as changes")
	}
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
		case r.URL.Query().Get("format") == "keys" && (route == "items" || route == "items/trash"):
			keys := []string{"LIVE2345", "KIDS2345"}
			if route == "items/trash" {
				keys = []string{"TRSH2345", "UNDR2345"}
			}
			w.Header().Set("Last-Modified-Version", "7")
			w.Header().Set("Total-Results", "2")
			_, _ = w.Write([]byte(strings.Join(keys, "\n")))
		case route == "items/GONE2345":
			t.Errorf("read GONE2345 on its own although both key listings leave it out")
			http.NotFound(w, r)
		case route == "items":
			// TRSH2345 and UNDR2345 are hidden; KIDS2345 is LIVE2345's child.
			_, _ = w.Write([]byte("[" + object("LIVE2345") + "," + object("KIDS2345") + "]"))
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

func TestDesktopRechecksMissingKeyAfterLibraryVersionChanges(t *testing.T) {
	var at atomic.Int32
	at.Store(7)
	routeLocalAPIToHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		version := int(at.Load())
		w.Header().Set("Last-Modified-Version", fmt.Sprint(version))
		key := strings.TrimPrefix(r.URL.Path, "/api/users/0/items/")
		switch {
		case r.URL.Query().Get("format") == "keys":
			if key == "trash" && version != 7 {
				w.Header().Set("Total-Results", "1")
				if version == 8 {
					_, _ = io.WriteString(w, "TRSH2345")
				} else {
					_, _ = io.WriteString(w, "TRSH2346")
				}
				return
			}
			w.Header().Set("Total-Results", "0")
		case key == "TRSH2345" || key == "TRSH2346":
			_, _ = io.WriteString(w, deletedFeedItem(key, version, `"itemType":"book","deleted":1`).raw)
		case r.URL.Path == "/api/users/0/items":
			_, _ = io.WriteString(w, `[]`)
		default:
			t.Errorf("unexpected single GET for an absent key at version %d: %s", version, r.URL)
			http.NotFound(w, r)
		}
	}))
	reader := &keyReader{c: syncTestClient("http://localhost:23119/api/users/0")}
	read := func(k string) json.RawMessage {
		t.Helper()
		rows, err := reader.read(t.Context(), "/items", "itemKey", map[string]string{"includeTrashed": "1"}, []string{k}, 0)
		if err != nil {
			t.Fatal(err)
		}
		return rows[k]
	}
	if read("GONE2345") != nil {
		t.Fatal("a key missing from both listings should be absent")
	}
	for _, tc := range []struct {
		version int32
		key     string
	}{{8, "TRSH2345"}, {6, "TRSH2346"}} {
		at.Store(tc.version)
		if !planeItemTrashed(read(tc.key)) {
			t.Errorf("a stale listing cannot rule out a trashed item at version %d", tc.version)
		}
		if read("GONE2346") != nil {
			t.Errorf("a key absent from both refreshed listings should be absent at version %d", tc.version)
		}
	}
}

// The desktop lists the children of a trashed item in the trash. Restoring the
// parent leaves such a child unchanged, so only a read by key shows it is live.
func TestSyncDesktopRestoreKeepsLeafNote(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	const note = "NOTE2345"
	fake := newDeletedFeedFake("/api/users/0")
	seedDeletedFeedFake(fake)
	noteObject := deletedFeedItem(note, 9, `"itemType":"note","parentItem":"`+deletedFeedItemKey+`","note":"x"`)
	fake.set("items")
	fake.set("items/trash", deletedFeedItem(deletedFeedItemKey, 9, `"itemType":"book","deleted":1`), noteObject)
	routeLocalAPIToHandler(t, fake)
	base := "http://localhost:23119/api/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	erasedTestSync(t, base, dbPath)

	fake.set("items", deletedFeedItem(deletedFeedItemKey, 11, `"itemType":"book"`), noteObject)
	fake.set("items/trash")
	fake.version = 11
	erasedTestSync(t, base, dbPath)

	if !erasedTestHas(t, erasedTestOpen(t, dbPath), "items", note) {
		t.Errorf("note of the restored item is gone")
	}
}

// An interrupted sync --full can drop the note of a just-trashed item from the
// live rows before the trash pass stores it. The note itself never changes, so
// a plain sync must notice that the mirror lacks a listed trash key.
func TestSyncDesktopStoresTrashChildTheMirrorLacks(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	const note = "NNTE2345"
	fake := newDeletedFeedFake("/api/users/0")
	seedDeletedFeedFake(fake)
	fake.set("items")
	fake.set("items/trash",
		deletedFeedItem(deletedFeedItemKey, 9, `"itemType":"book","deleted":1`),
		deletedFeedItem(note, 3, `"itemType":"note","parentItem":"`+deletedFeedItemKey+`","note":"x"`))
	routeLocalAPIToHandler(t, fake)
	base := "http://localhost:23119/api/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	erasedTestSync(t, base, dbPath)
	db := erasedTestOpen(t, dbPath)
	if err := db.ReapResource("items-trash", note); err != nil {
		t.Fatal(err)
	}

	fake.version = 11
	erasedTestSync(t, base, dbPath)

	if !erasedTestHas(t, db, "items-trash", note) {
		t.Error("the listed note is still missing from the mirrored trash")
	}
}

// One object the API cannot serve must not keep its batch, or a later one, out.
func TestStoreUnseenKeysKeepsWhatSurroundsAnUnreadableObject(t *testing.T) {
	const bad = "BADK2345"
	keys := []string{bad}
	for i := range keyedReadBatchSize + 5 {
		keys = append(keys, fmt.Sprintf("GDDK%c%c22", 'A'+i%8, 'A'+i/8))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked := strings.Split(r.URL.Query().Get("itemKey"), ",")
		if slices.Contains(asked, bad) {
			http.Error(w, "cannot serialize", http.StatusBadRequest)
			return
		}
		rows := make([]string, 0, len(asked))
		for _, key := range asked {
			rows = append(rows, deletedFeedItem(key, 3, `"itemType":"book"`).raw)
		}
		w.Header().Set("Last-Modified-Version", "9")
		_, _ = io.WriteString(w, "["+strings.Join(rows, ",")+"]")
	}))
	defer srv.Close()
	db := erasedTestOpen(t, filepath.Join(t.TempDir(), "sync.db"))
	stored, err := storeUnseenKeys(context.Background(), syncTestClient(srv.URL+"/users/0"), db, "items", "/items", keys)
	if err == nil || stored != len(keys)-1 {
		t.Errorf("stored %d of %d, err %v; want all but the unreadable one and its error", stored, len(keys), err)
	}
}

// A trash pass cut short by --latest-only has not stored the rest of the trash
// yet: reading that rest by key would cost more than the listing it skipped.
func TestSyncDesktopLatestOnlyDoesNotReadTheRestOfTheTrash(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/api/users/0")
	seedDeletedFeedFake(fake)
	trash := make([]deletedFeedObject, 150)
	for i := range trash {
		trash[i] = deletedFeedItem(fmt.Sprintf("TRSH%c%c%c2", 'A'+i%8, 'A'+i/8%8, 'A'+i/64), 9, `"itemType":"book","deleted":1`)
	}
	fake.set("items/trash", trash...)
	routeLocalAPIToHandler(t, fake)
	erasedTestSync(t, "http://localhost:23119/api/users/0", filepath.Join(t.TempDir(), "sync.db"), "--latest-only")
	if len(fake.keyedReads) != 0 {
		t.Errorf("keyed reads = %d, want none", len(fake.keyedReads))
	}
}

// A purge elsewhere erases a child with an unconfirmed write: the write is
// dropped, and said so.
func TestSyncEmptiedTrashReportsDroppedWrite(t *testing.T) {
	fake, base, dbPath := trashedErasedTestMirror(t)
	db := erasedTestOpen(t, dbPath)
	if err := db.RecordPendingWrite("items", deletedFeedChildKey, []byte(`[{"field":"tags","add":"foo"}]`)); err != nil {
		t.Fatal(err)
	}
	fake.set("items", deletedFeedItem(deletedFeedKeepKey, 8, `"itemType":"book","title":"Kept item"`))
	fake.set("items/trash")
	fake.version = 12
	events, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(events, func(ev map[string]any) bool {
		return ev["reason"] == "deleted_upstream" && ev["key"] == deletedFeedChildKey
	}) {
		t.Errorf("no deleted_upstream warning for %s in %v", deletedFeedChildKey, events)
	}
}

// A merge moved the child on the Web API, the desktop has not heard of it, and
// the new parent is then deleted: the old parent the desktop still shows is not
// proof that the child survived.
func TestSyncKeepsChildOfUnconfirmedMoveSuppressed(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	const child = "MOVE2345"
	parent := deletedFeedItem(deletedFeedItemKey, 5, `"itemType":"book"`)
	other := deletedFeedItem(deletedFeedKeepKey, 5, `"itemType":"book"`)
	fake := newDeletedFeedFake("/users/0")
	fake.set("items", parent, other, deletedFeedItem(child, 5, `"itemType":"attachment","parentItem":"`+deletedFeedItemKey+`"`))
	fake.set("items/trash")
	fake.set("collections")
	fake.set("searches")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	erasedTestSync(t, base, dbPath)

	db := erasedTestOpen(t, dbPath)
	moved := json.RawMessage(`{"key":"` + child + `","data":{"key":"` + child + `","itemType":"attachment","parentItem":"` + deletedFeedKeepKey + `"}}`)
	if err := db.UpsertMirroredWrite("items", child, moved,
		[]byte(`[{"field":"parentItem","remove":"`+deletedFeedItemKey+`","add":"`+deletedFeedKeepKey+`"}]`)); err != nil {
		t.Fatal(err)
	}
	if err := db.ReapMirroredItem(deletedFeedKeepKey); err != nil {
		t.Fatal(err)
	}
	erasedTestSync(t, base, dbPath, "--full")

	if erasedTestHas(t, db, "items", child) {
		t.Errorf("erased child came back from a lagging desktop")
	}
}

// One key that cannot be read costs its own batch, not the confirmed ones.
func TestReapErasedFulltextKeepsProgressPastAFailingBatch(t *testing.T) {
	fastRetryBackoff(t)
	const bad = "ZZZZ2345"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Query().Get("itemKey"), bad) {
			http.Error(w, "unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Total-Results", "0")
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()
	db := syncTestOpenStore(t)
	defer db.Close()
	keys := []string{bad}
	for i := range keyedReadBatchSize {
		keys = append(keys, fmt.Sprintf("AAAA%04d", i))
	}
	for _, key := range keys {
		if _, err := db.UpsertFulltextContext(context.Background(), []string{key},
			[]json.RawMessage{json.RawMessage(`{"content":"words"}`)}, "test", map[string]int{key: 1}); err != nil {
			t.Fatal(err)
		}
	}

	reaped, err := reapErasedFulltext(context.Background(), syncTestClient(srv.URL), db)

	if err == nil || reaped != keyedReadBatchSize {
		t.Errorf("reaped = %d, err %v; want the confirmed batch of %d and the failure reported", reaped, err, keyedReadBatchSize)
	}
}

// Expiry replaces both item states from one read, so it is over before either
// item pass lists anything.
func TestSyncExpiresItemWritesBeforeListing(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/items") {
			mu.Lock()
			requests = append(requests, r.URL.RawQuery)
			mu.Unlock()
		}
		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	erasedTestSync(t, base, dbPath)
	db := erasedTestOpen(t, dbPath)
	// Recorded under items-trash, the second item worker's resource.
	if err := db.RecordPendingWrite("items-trash", deletedFeedKeepKey, []byte(`[{"field":"tags","add":"foo"}]`)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec(`UPDATE pending_writes SET written_at = ?`, time.Now().Add(-2*pendingWriteTTL)); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	requests = nil
	mu.Unlock()

	// One worker runs the items pass first, which has no markers of its own.
	erasedTestSync(t, base, dbPath, "--concurrency", "1")

	mu.Lock()
	defer mu.Unlock()
	if len(requests) == 0 || !strings.Contains(requests[0], "itemKey="+deletedFeedKeepKey) {
		t.Errorf("item requests = %v, want the expiry's keyed read first", requests)
	}
}

// A delete through Zotero 10 reaps along mirrored links, which a move made in
// Zotero since the last sync leaves stale. The next sync reads what hung below
// the deleted item: what moved away comes back, and what was erased with it
// leaves no marker.
func TestSyncRestoresWhatMovedBeforeALocalPermanentDelete(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	const parent, target, moved, annotation, erased = "PARENT22", "TARGET22", "MOVED222", "ANNOT222", "ERASED22"
	item := func(key string, version int, below string) deletedFeedObject {
		if below != "" {
			below = `,"parentItem":"` + below + `"`
		}
		return deletedFeedItem(key, version, `"itemType":"note"`+below)
	}
	fake := newDeletedFeedFake("/api/users/0")
	fake.set("items", item(parent, 9, ""), item(target, 9, ""), item(moved, 9, parent), item(annotation, 9, moved), item(erased, 9, parent))
	fake.set("items/trash")
	fake.set("collections")
	fake.set("searches")
	routeLocalAPIToHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Zotero-Version", "10.0.10")
		fake.ServeHTTP(w, r)
	}))
	base := "http://localhost:23119/api/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	erasedTestSync(t, base, dbPath)

	// Zotero moves the child to the other item, then the parent is deleted.
	fake.set("items", item(target, 9, ""), item(moved, 11, target), item(annotation, 9, moved))
	fake.mu.Lock()
	fake.version = 11
	fake.mu.Unlock()
	db := erasedTestOpen(t, dbPath)
	if err := db.ReapErasedItem(parent); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{parent, moved, annotation, erased} {
		if deleted, err := db.PendingDeletion("items", key); err != nil || deleted {
			t.Errorf("%s reads as a pending deletion: %v, %v", key, deleted, err)
		}
	}
	if overdue, err := db.UnconfirmedDeletions(context.Background(), "items", time.Now().Add(time.Hour)); err != nil || len(overdue) != 0 {
		t.Errorf("unconfirmed deletions = %v, %v; want none", overdue, err)
	}

	erasedTestSync(t, base, dbPath)
	ids, err := db.ResourceIDs("items")
	if err != nil {
		t.Fatal(err)
	}
	if !ids[moved] || !ids[annotation] || ids[erased] || ids[parent] {
		t.Errorf("mirrored: moved %v, its annotation %v, erased %v, parent %v; want the first two", ids[moved], ids[annotation], ids[erased], ids[parent])
	}
	if n, err := db.PendingWriteCount(); err != nil || n != 0 {
		t.Errorf("pending writes = %d, %v; want every marker settled", n, err)
	}
}
