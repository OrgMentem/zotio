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

	"zotio/internal/client"
	"zotio/internal/store"
)

const (
	recoveryCollKey = "CCCC0001"
	recoveryMemberA = "MMMM0001"
	recoveryMemberB = "MMMM0002"
)

func recoveryMember(key string, collections ...string) json.RawMessage {
	quoted := make([]string, len(collections))
	for i, c := range collections {
		quoted[i] = fmt.Sprintf("%q", c)
	}
	list := strings.Join(quoted, ",")
	return json.RawMessage(fmt.Sprintf(`{"key":%q,"version":5,"data":{"key":%q,"version":5,"itemType":"book","title":%q,"collections":[%s]}}`, key, key, key, list))
}

// recoveryPlane serves a plane on which collection C was erased: its key
// listing is empty and its members, at their unchanged version 5, name no
// collection. failBatch makes the itemKey batch refetch answer 500.
func recoveryPlane(t *testing.T, failBatch *atomic.Bool) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Last-Modified-Version", "11")
		switch {
		case r.URL.Path == "/users/0/collections" && r.URL.Query().Get("format") == "keys":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Total-Results", "0")
		case r.URL.Path == "/users/0/items":
			if failBatch.Load() {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			var rows []string
			for _, key := range strings.Split(r.URL.Query().Get("itemKey"), ",") {
				rows = append(rows, string(recoveryMember(key)))
			}
			w.Header().Set("Total-Results", fmt.Sprint(len(rows)))
			_, _ = w.Write([]byte("[" + strings.Join(rows, ",") + "]"))
		case strings.HasPrefix(r.URL.Path, "/users/0/items/"):
			_, _ = w.Write(recoveryMember(strings.TrimPrefix(r.URL.Path, "/users/0/items/")))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return syncTestClient(srv.URL + "/users/0")
}

func recoverySeed(t *testing.T, dbPath string) *store.Store {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("collections", []json.RawMessage{
		json.RawMessage(`{"key":"` + recoveryCollKey + `","version":5,"data":{"key":"` + recoveryCollKey + `","version":5,"name":"Gone"}}`),
	}); err != nil {
		t.Fatalf("seed collection: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		recoveryMember(recoveryMemberA, recoveryCollKey),
		recoveryMember(recoveryMemberB, recoveryCollKey),
	}); err != nil {
		t.Fatalf("seed members: %v", err)
	}
	return db
}

func recoveryMemberCollections(t *testing.T, db *store.Store, key string) []any {
	t.Helper()
	raw, err := db.Get("items", key)
	if err != nil {
		t.Fatalf("Get(items/%s): %v", key, err)
	}
	var obj struct {
		Data struct {
			Collections []any `json:"collections"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("decode %s: %v", key, err)
	}
	return obj.Data.Collections
}

func recoveryCollectionMirrored(t *testing.T, db *store.Store) bool {
	t.Helper()
	ids, err := db.ResourceIDs("collections")
	if err != nil {
		t.Fatalf("ResourceIDs(collections): %v", err)
	}
	return ids[recoveryCollKey]
}

var recoveryClean = map[string]bool{"collections": true, "items": true}

// The desktop's itemKey listing adds the members' children and leaves trashed
// members out. Neither may stall the repair, and a trashed member must not stay
// a live row naming the erased collection.
func TestIncrementalCollectionReapRepairsMembersOnTheDesktopPlane(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	trashed := `{"key":"` + recoveryMemberB + `","version":6,"data":{"key":"` + recoveryMemberB + `","version":6,"itemType":"book","collections":[],"deleted":1}}`
	child := `{"key":"NOTE2345","version":5,"data":{"key":"NOTE2345","version":5,"itemType":"note","parentItem":"` + recoveryMemberA + `"}}`
	routeLocalAPIToHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/api/users/0/") {
		case "collections":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Total-Results", "0")
		case "items":
			_, _ = w.Write([]byte("[" + string(recoveryMember(recoveryMemberA)) + "," + child + "]"))
		case "items/" + recoveryMemberA:
			_, _ = w.Write(recoveryMember(recoveryMemberA))
		case "items/" + recoveryMemberB:
			_, _ = w.Write([]byte(trashed))
		default:
			http.NotFound(w, r)
		}
	}))
	db := recoverySeed(t, filepath.Join(t.TempDir(), "mirror.db"))
	defer db.Close()

	out := reconcileIncrementalSync(context.Background(), syncTestClient("http://localhost:23119/api/users/0"), db,
		[]string{"collections", "items"}, recoveryClean, true)

	if out.incomplete || recoveryCollectionMirrored(t, db) {
		t.Errorf("incomplete = %v, collection mirrored = %v; want the repair to finish", out.incomplete, recoveryCollectionMirrored(t, db))
	}
	if got := recoveryMemberCollections(t, db, recoveryMemberA); len(got) != 0 {
		t.Errorf("member still names %v", got)
	}
	live, err := db.ResourceIDs("items")
	if err != nil {
		t.Fatal(err)
	}
	trash, err := db.ResourceIDs("items-trash")
	if err != nil {
		t.Fatal(err)
	}
	if live[recoveryMemberB] || !trash[recoveryMemberB] {
		t.Errorf("trashed member: live = %v, trash = %v; want only trash", live[recoveryMemberB], trash[recoveryMemberB])
	}
}

// Erasing a collection bumps no member version, so the mirrored collection row
// is the only thing that makes a later sync probe it and repair its members.
// The reap used to commit first: a process that died before the member repair
// left the members naming an erased collection, with nothing left to find the
// work again.
func TestIncrementalCollectionReapRecoversInterruptedMemberRepair(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fastRetryBackoff(t)
	ctx := context.Background()

	t.Run("process dies after the collection sweep", func(t *testing.T) {
		var failBatch atomic.Bool
		c := recoveryPlane(t, &failBatch)
		dbPath := filepath.Join(t.TempDir(), "mirror.db")
		db := recoverySeed(t, dbPath)

		var out incrementalReapOutcome
		plan := sweepIncrementalCollections(ctx, c, db, &out)
		if len(plan.confirmed) != 1 || plan.confirmed[0] != recoveryCollKey {
			t.Fatalf("confirmed-erased collections = %v, want [%s]", plan.confirmed, recoveryCollKey)
		}
		if !recoveryCollectionMirrored(t, db) {
			t.Fatal("the erased collection row was removed before its members were repaired; a crash here loses the repair for good")
		}
		// The process dies here: nothing in memory survives.
		if err := db.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		db, err := store.OpenWithContext(ctx, dbPath)
		if err != nil {
			t.Fatalf("reopen store: %v", err)
		}
		defer db.Close()

		restart := reconcileIncrementalSync(ctx, c, db, []string{"collections", "items"}, recoveryClean, true)
		if restart.incomplete {
			t.Errorf("restarted reconciliation incomplete: %+v", restart)
		}
		for _, key := range []string{recoveryMemberA, recoveryMemberB} {
			if got := recoveryMemberCollections(t, db, key); len(got) != 0 {
				t.Errorf("member %s data.collections = %v after the restarted sync, want [] (repaired without --full)", key, got)
			}
		}
		if recoveryCollectionMirrored(t, db) {
			t.Error("the erased collection row survived a fully repaired restart")
		}
	})

	t.Run("member batch fails, next sync retries it", func(t *testing.T) {
		var failBatch atomic.Bool
		c := recoveryPlane(t, &failBatch)
		db := recoverySeed(t, filepath.Join(t.TempDir(), "mirror.db"))
		defer db.Close()

		failBatch.Store(true)
		first := reconcileIncrementalSync(ctx, c, db, []string{"collections", "items"}, recoveryClean, true)
		if !first.incomplete {
			t.Error("a failed member refetch was not reported as an incomplete reconciliation")
		}
		if !recoveryCollectionMirrored(t, db) {
			t.Fatal("the collection row was removed although a member refetch failed; the next sync could no longer find the unrepaired member")
		}
		if got := recoveryMemberCollections(t, db, recoveryMemberB); len(got) != 1 {
			t.Fatalf("member %s data.collections = %v, want it still naming the collection after the failed batch", recoveryMemberB, got)
		}

		failBatch.Store(false)
		second := reconcileIncrementalSync(ctx, c, db, []string{"collections", "items"}, recoveryClean, true)
		if second.incomplete {
			t.Errorf("retry reconciliation incomplete: %+v", second)
		}
		for _, key := range []string{recoveryMemberA, recoveryMemberB} {
			if got := recoveryMemberCollections(t, db, key); len(got) != 0 {
				t.Errorf("member %s data.collections = %v after the retry, want []", key, got)
			}
		}
		if recoveryCollectionMirrored(t, db) {
			t.Error("the erased collection row survived the successful retry")
		}
	})

	t.Run("items not synced keeps the row for a later sync", func(t *testing.T) {
		var failBatch atomic.Bool
		c := recoveryPlane(t, &failBatch)
		db := recoverySeed(t, filepath.Join(t.TempDir(), "mirror.db"))
		defer db.Close()

		out := reconcileIncrementalSync(ctx, c, db, []string{"collections"}, map[string]bool{"collections": true}, true)
		if !out.incomplete {
			t.Error("reaping an erased collection without syncing its members was not reported incomplete")
		}
		if !recoveryCollectionMirrored(t, db) {
			t.Fatal("the collection row was removed although items did not sync; a later `zotio sync` could no longer repair the members")
		}
		full := reconcileIncrementalSync(ctx, c, db, []string{"collections", "items"}, recoveryClean, true)
		if full.incomplete || recoveryCollectionMirrored(t, db) {
			t.Errorf("a later sync with items did not finish the repair: incomplete=%v mirrored=%v", full.incomplete, recoveryCollectionMirrored(t, db))
		}
		if got := recoveryMemberCollections(t, db, recoveryMemberA); len(got) != 0 {
			t.Errorf("member %s data.collections = %v, want []", recoveryMemberA, got)
		}
	})
}

func TestIncrementalCollectionReapRetriesFailedSharedProbe(t *testing.T) {
	const trashed = "CCCC0002"
	ctx := context.Background()
	db := recoverySeed(t, filepath.Join(t.TempDir(), "mirror.db"))
	defer db.Close()
	if _, _, err := db.UpsertBatch("collections", []json.RawMessage{
		json.RawMessage(`{"key":"` + trashed + `","version":5,"data":{"name":"Trashed"}}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		recoveryMember(recoveryMemberB, recoveryCollKey, trashed),
	}); err != nil {
		t.Fatal(err)
	}

	var failShared atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/users/0/collections":
			w.Header().Set("Total-Results", "0")
		case "/users/0/items/" + recoveryMemberA:
			_, _ = w.Write(recoveryMember(recoveryMemberA))
		case "/users/0/items/" + recoveryMemberB:
			if failShared.Load() {
				http.Error(w, "unavailable", http.StatusBadRequest)
				return
			}
			_, _ = w.Write(recoveryMember(recoveryMemberB, trashed))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := syncTestClient(srv.URL + "/users/0")
	resources := []string{"collections", "items"}
	// A proves the first collection was erased. B is also the witness for
	// the trashed collection, so the repair inherits B's failed probe.
	failShared.Store(true)
	reconcileIncrementalSync(ctx, c, db, resources, recoveryClean, true)
	if !recoveryCollectionMirrored(t, db) {
		t.Error("reaped the erased collection while its shared member still needs repair")
	}
	failShared.Store(false)
	reconcileIncrementalSync(ctx, c, db, resources, recoveryClean, true)
	if got := recoveryMemberCollections(t, db, recoveryMemberB); len(got) != 1 || got[0] != trashed {
		t.Errorf("shared member collections after retry = %v, want [%s]", got, trashed)
	}
	if recoveryCollectionMirrored(t, db) {
		t.Error("kept the erased collection after repairing its shared member")
	}
}

func TestReparentedMemberCannotProveCollectionErasure(t *testing.T) {
	db := recoverySeed(t, filepath.Join(t.TempDir(), "mirror.db"))
	defer db.Close()
	var erased atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/users/0/collections":
			w.Header().Set("Total-Results", "0")
		case "/users/0/items/" + recoveryMemberA:
			_, _ = fmt.Fprintf(w, `{"key":%q,"version":6,"data":{"key":%q,"version":6,"itemType":"note","parentItem":%q}}`, recoveryMemberA, recoveryMemberA, recoveryMemberB)
		case "/users/0/items/" + recoveryMemberB:
			if erased.Load() {
				_, _ = w.Write(recoveryMember(recoveryMemberB))
			} else {
				_, _ = w.Write(recoveryMember(recoveryMemberB, recoveryCollKey))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := syncTestClient(srv.URL + "/users/0")
	resources := []string{"collections", "items"}
	reconcileIncrementalSync(t.Context(), c, db, resources, recoveryClean, true)
	if !recoveryCollectionMirrored(t, db) {
		t.Fatal("B still names the trashed collection")
	}
	erased.Store(true)
	reconcileIncrementalSync(t.Context(), c, db, resources, recoveryClean, true)
	if recoveryCollectionMirrored(t, db) || len(recoveryMemberCollections(t, db, recoveryMemberA)) != 0 {
		t.Fatal("B confirmed erasure but the collection or A's stale link survived")
	}
}

func TestForeignMemberStopsCollectionAndTrashSweeps(t *testing.T) {
	db := recoverySeed(t, filepath.Join(t.TempDir(), "mirror.db"))
	defer db.Close()
	if _, _, err := db.UpsertBatch("collections", []json.RawMessage{
		json.RawMessage(`{"key":"EMPTY234","data":{"key":"EMPTY234","name":"No members"}}`),
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/users/0/collections":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Total-Results", "0")
		case "/users/0/items/" + recoveryMemberA:
			_, _ = fmt.Fprintf(w, `{"key":%q,"library":{"type":"user","id":456},"data":{"collections":[]}}`, recoveryMemberA)
		default:
			t.Errorf("unexpected request after library switch: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	guard := &syncLibraryGuard{libraries: []string{"users/123"}}
	ctx := context.WithValue(t.Context(), syncLibraryGuardKey{}, guard)
	reconcileIncrementalSync(ctx, syncTestClient(srv.URL+"/users/0"), db,
		[]string{"collections", "items", "items-trash"}, map[string]bool{"collections": true, "items": true, "items-trash": true}, true)
	ids, err := db.ResourceIDs("collections")
	if err != nil || guard.refused() == nil || !ids[recoveryCollKey] || !ids["EMPTY234"] {
		t.Fatalf("collections = %v, err = %v; a foreign probe must prevent every reap", ids, err)
	}
}

func TestIncrementalCollectionReapRejectsWrongMember(t *testing.T) {
	db := recoverySeed(t, filepath.Join(t.TempDir(), "mirror.db"))
	defer db.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified-Version", "11")
		switch r.URL.Path {
		case "/users/0/collections":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Total-Results", "0")
		case "/users/0/items/" + recoveryMemberA:
			_, _ = w.Write(recoveryMember(recoveryMemberB))
		case "/users/0/items":
			_, _ = fmt.Fprintf(w, "[%s]", recoveryMember(recoveryMemberB))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	out := reconcileIncrementalSync(t.Context(), syncTestClient(srv.URL+"/users/0"), db,
		[]string{"collections", "items"}, recoveryClean, true)
	if !out.incomplete || !recoveryCollectionMirrored(t, db) {
		t.Fatal("a different member cannot prove the collection erased")
	}
	if got := recoveryMemberCollections(t, db, recoveryMemberB); len(got) != 1 || got[0] != recoveryCollKey {
		t.Fatalf("unrequested member changed: %v", got)
	}
}

func TestIncrementalCollectionReapRetriesUnreadableMarker(t *testing.T) {
	db := recoverySeed(t, filepath.Join(t.TempDir(), "mirror.db"))
	defer db.Close()
	// B is the only witness. A failed marker lookup for B does not prove
	// that the collection has no live members.
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{recoveryMember(recoveryMemberA)}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec(`INSERT INTO pending_writes(resource_type, id, changes, deleted)
		VALUES ('items', ?, '[]', 'unreadable')`, recoveryMemberB); err != nil {
		t.Fatal(err)
	}
	var failBatch atomic.Bool
	c := recoveryPlane(t, &failBatch)
	ctx := context.Background()
	resources := []string{"collections", "items"}
	first := reconcileIncrementalSync(ctx, c, db, resources, recoveryClean, true)
	if !first.incomplete || !recoveryCollectionMirrored(t, db) {
		t.Error("an unreadable marker must report an incomplete pass and keep the collection")
	}
	if _, err := db.DB().Exec(`DELETE FROM pending_writes WHERE resource_type = 'items' AND id = ?`, recoveryMemberB); err != nil {
		t.Fatal(err)
	}
	reconcileIncrementalSync(ctx, c, db, resources, recoveryClean, true)
	if got := recoveryMemberCollections(t, db, recoveryMemberB); len(got) != 0 || recoveryCollectionMirrored(t, db) {
		t.Errorf("retry did not finish the repair: member collections = %v", got)
	}
}

// A one-page listing proves the erasure at once, but the collection row must
// outlast an items pass that failed: it is what repairs the members later.
func TestSyncFullKeepsErasedCollectionUntilItemsSync(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	fake.set("collections")
	fake.set("items", deletedFeedObject{key: recoveryMemberA, version: 5, raw: string(recoveryMember(recoveryMemberA))},
		deletedFeedObject{key: recoveryMemberB, version: 5, raw: string(recoveryMember(recoveryMemberB))})
	fake.set("items/trash")
	var failItems atomic.Bool
	failItems.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failItems.Load() && r.URL.Path == "/users/0/items" {
			http.Error(w, "refused", http.StatusBadRequest)
			return
		}
		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	recoverySeed(t, dbPath).Close()

	sync := func() error {
		_, err := runDeletedFeedSync(t, srv.URL+"/users/0", dbPath, "--full", "--resources", "collections,items,items-trash")
		return err
	}
	mirrored := func() (bool, int) {
		db := erasedTestOpen(t, dbPath)
		defer db.Close()
		return recoveryCollectionMirrored(t, db), len(recoveryMemberCollections(t, db, recoveryMemberA))
	}
	if err := sync(); err == nil {
		t.Fatal("sync --full = nil with a failed items pass")
	}
	if kept, links := mirrored(); !kept || links != 1 {
		t.Errorf("after the failed pass: collection kept = %v, links = %d; want both", kept, links)
	}
	failItems.Store(false)
	if err := sync(); err != nil {
		t.Fatal(err)
	}
	if kept, links := mirrored(); kept || links != 0 {
		t.Errorf("after the clean pass: collection kept = %v, links = %d; want neither", kept, links)
	}
}

// The desktop leaves a trashed collection out of its listing while the members
// still name it. A full pass with clean items removes the row all the same.
func TestSyncFullRemovesTrashedCollection(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	fake.set("collections")
	fake.set("items", deletedFeedObject{key: recoveryMemberA, version: 5, raw: string(recoveryMember(recoveryMemberA, recoveryCollKey))})
	fake.set("items/trash")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	recoverySeed(t, dbPath).Close()
	if _, err := runDeletedFeedSync(t, srv.URL+"/users/0", dbPath, "--full", "--resources", "collections,items,items-trash"); err != nil {
		t.Fatal(err)
	}
	db := erasedTestOpen(t, dbPath)
	if recoveryCollectionMirrored(t, db) || len(recoveryMemberCollections(t, db, recoveryMemberA)) != 1 {
		t.Error("want the collection row removed and the member link kept")
	}
}

func TestSyncRefusesFullWithLatestOnly(t *testing.T) {
	_, err := runDeletedFeedSync(t, "http://127.0.0.1:0/users/0", filepath.Join(t.TempDir(), "sync.db"), "--full", "--latest-only")
	if ExitCode(err) != 2 {
		t.Errorf("sync --full --latest-only: exit %d (%v), want 2", ExitCode(err), err)
	}
}

// Another client can erase a collection after the items pass read its members.
// The read by key no longer names it, so the row stays: it is what makes a
// later sync repair them.
func TestSyncFullKeepsCollectionErasedDuringTheRun(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	members := func(collections ...string) {
		fake.set("items",
			deletedFeedObject{key: recoveryMemberA, version: 5, raw: string(recoveryMember(recoveryMemberA, collections...))},
			deletedFeedObject{key: recoveryMemberB, version: 5, raw: string(recoveryMember(recoveryMemberB, collections...))})
	}
	fake.set("collections")
	fake.set("items/trash")
	members(recoveryCollKey)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The erase lands between the items listing and the read of a member.
		if key, ok := strings.CutPrefix(r.URL.Path, "/users/0/items/"); ok && key != "trash" {
			w.Header().Set("Last-Modified-Version", "10")
			_, _ = w.Write(recoveryMember(key))
			return
		}
		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	recoverySeed(t, dbPath).Close()
	db := erasedTestOpen(t, dbPath)
	sync := func(args ...string) {
		t.Helper()
		args = append([]string{"--resources", "collections,items,items-trash"}, args...)
		if _, err := runDeletedFeedSync(t, srv.URL+"/users/0", dbPath, args...); err != nil {
			t.Fatalf("sync %v: %v", args, err)
		}
	}
	sync("--full")
	if !recoveryCollectionMirrored(t, db) {
		t.Fatal("removed a collection erased during the run, with its members unrepaired")
	}
	members()
	sync()
	if links := recoveryMemberCollections(t, db, recoveryMemberA); recoveryCollectionMirrored(t, db) || len(links) != 0 {
		t.Errorf("after the next sync: collection mirrored = %v, links = %v; want neither", recoveryCollectionMirrored(t, db), links)
	}
}
