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
	"testing"

	"zotio/internal/store"
)

const (
	librarySyncFirst  = 555
	librarySyncSecond = 777
)

func librarySyncObject(library, index, version int, fields string) deletedFeedObject {
	key := synccoreKey(index)
	return deletedFeedObject{key: key, version: version, raw: fmt.Sprintf(
		`{"key":%q,"version":%d,"library":{"type":"user","id":%d},"data":{"key":%q,"version":%d,%s}}`, key, version, library, key, version, fields)}
}

// openLibrary makes the fake serve a library of n objects per list, the way
// the desktop serves another profile under the same URL. Keys start at base.
func openLibrary(f *deletedFeedFake, library, version, base, n int) {
	var items, collections, searches []deletedFeedObject
	for i := range n {
		items = append(items, librarySyncObject(library, base+i, version, `"itemType":"book","title":"Book"`))
		collections = append(collections, librarySyncObject(library, base+300+i, version, `"name":"Collection"`))
		searches = append(searches, librarySyncObject(library, base+600+i, version, `"name":"Search","conditions":[]`))
	}
	f.set("items", items...)
	f.set("items/trash", librarySyncObject(library, base+900, version, `"itemType":"book","title":"Trashed","deleted":1`))
	f.set("collections", collections...)
	f.set("searches", searches...)
	f.mu.Lock()
	f.version = version
	f.mu.Unlock()
}

func newLibrarySync(t *testing.T) (*deletedFeedFake, string, string) {
	t.Helper()
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	openLibrary(fake, librarySyncFirst, 10, 0, 2)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	erasedTestSync(t, srv.URL+"/users/0", dbPath)
	return fake, srv.URL + "/users/0", dbPath
}

// librarySyncState is every row, checkpoint and marker of the mirror.
func librarySyncState(t *testing.T, dbPath string) string {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var state strings.Builder
	for _, query := range []string{
		`SELECT resource_type || '/' || id || ' ' || data FROM resources ORDER BY 1`,
		`SELECT resource_type || ' ' || COALESCE(library_version, 0) || ' ' || COALESCE(last_cursor, '') || ' ' || COALESCE(last_synced_at, '') FROM sync_state ORDER BY 1`,
		`SELECT resource_type || '/' || id || ' ' || deleted FROM pending_writes ORDER BY 1`,
	} {
		rows, err := db.QueryContext(context.Background(), query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			state.WriteString(line + "\n")
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return state.String()
}

func librarySyncLibraries(t *testing.T, dbPath string) map[string][]string {
	t.Helper()
	libraries, err := mirroredLibraryResources(context.Background(), erasedTestOpen(t, dbPath))
	if err != nil {
		t.Fatal(err)
	}
	return libraries
}

func requireLibraryRefusal(t *testing.T, err error, want ...string) {
	t.Helper()
	if ExitCode(err) != 9 {
		t.Fatalf("error = %v (exit %d), want exit 9", err, ExitCode(err))
	}
	for _, text := range append(want, "sync --full --max-pages 0") {
		if !strings.Contains(err.Error(), text) {
			t.Fatalf("error %q does not name %q", err, text)
		}
	}
}

func TestSyncFirstPassRefusesMixedLibraryRows(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	fake.set("collections",
		librarySyncObject(librarySyncFirst, 1, 10, `"name":"First"`),
		librarySyncObject(librarySyncSecond, 2, 10, `"name":"Second"`))
	srv := httptest.NewServer(fake)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	_, err := runDeletedFeedSync(t, srv.URL+"/users/0", dbPath, "--resources", "collections")
	requireLibraryRefusal(t, err, "users/555", "users/777")
	syncTestAssertStoreCount(t, erasedTestOpen(t, dbPath), "collections", 0)
}

func TestSyncRefusesAnotherLibraryAndChangesNothing(t *testing.T) {
	fake, base, dbPath := newLibrarySync(t)
	if _, err := erasedTestOpen(t, dbPath).ExecWrite(context.Background(),
		`INSERT INTO pending_writes (resource_type, id, changes, deleted) VALUES ('items', ?, '[]', 1)`, synccoreKey(950)); err != nil {
		t.Fatal(err)
	}
	before := librarySyncState(t, dbPath)
	// A lower version counts too: that run swept the first library.
	for _, version := range []int{5, 40} {
		openLibrary(fake, librarySyncSecond, version, 1000, 3)
		for _, args := range [][]string{
			{"--resources", deletedFeedResources},
			{"--resources", "items-top"},
			{"--resources", "tags"},
			{"--resources", "schema", "--fulltext"},
			{"--resources", deletedFeedResources, "--latest-only"},
			// Full passes that would leave rows of the first library behind.
			{"--resources", "items", "--full"},
			{"--resources", deletedFeedResources, "--full", "--since-version", "1"},
		} {
			_, err := runDeletedFeedSync(t, base, dbPath, args...)
			requireLibraryRefusal(t, err, "users/555", "users/777", "--db")
			if after := librarySyncState(t, dbPath); after != before {
				t.Fatalf("sync %v changed the mirror:\n%s\nwant\n%s", args, after, before)
			}
		}
	}
	// Back in the first account, the mirror continues where it was.
	openLibrary(fake, librarySyncFirst, 11, 0, 2)
	erasedTestSync(t, base, dbPath)
}

// The replacement must reach every row, or the next sync refuses again:
// collections and saved searches of more than one page included.
func TestSyncFullReplacesAnotherLibrary(t *testing.T) {
	fake, base, dbPath := newLibrarySync(t)
	db := erasedTestOpen(t, dbPath)
	if err := db.SaveLibraryVersionContext(context.Background(), "fulltext", base, 10); err != nil {
		t.Fatal(err)
	}
	openLibrary(fake, librarySyncSecond, 40, 1000, 120)
	events, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources, "--full", "--max-pages", "0")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(events); !strings.Contains(got, "library_replaced") || !strings.Contains(got, "users/555") || !strings.Contains(got, "users/777") {
		t.Fatalf("events = %s, want a library_replaced warning naming both", got)
	}
	libraries := librarySyncLibraries(t, dbPath)
	if len(libraries) != 1 || len(libraries["users/777"]) != 4 {
		t.Fatalf("mirrored libraries = %v, want users/777 in all four resources", libraries)
	}
	for _, resource := range []string{"items", "collections", "searches"} {
		syncTestAssertStoreCount(t, db, resource, 120)
	}
	if v, err := db.GetLibraryVersion("fulltext", base); err != nil || v != 0 {
		t.Fatalf("fulltext checkpoint = %d, %v; want 0 for the new library", v, err)
	}
	erasedTestSync(t, base, dbPath)
}

// headerDropper serves lists without a library version, as the desktop does.
type headerDropper struct{ http.ResponseWriter }

func (w headerDropper) Write(b []byte) (int, error) {
	w.Header().Del("Last-Modified-Version")
	return w.ResponseWriter.Write(b)
}

func TestSyncFullSweepsLongCollectionAndSearchListings(t *testing.T) {
	for _, versioned := range []bool{true, false} {
		t.Run(fmt.Sprintf("versioned=%v", versioned), func(t *testing.T) {
			fake, _, dbPath := newLibrarySync(t)
			openLibrary(fake, librarySyncFirst, 12, 1000, 120)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !versioned {
					w = headerDropper{w}
				}
				fake.ServeHTTP(w, r)
			}))
			defer srv.Close()
			erasedTestSync(t, srv.URL+"/users/0", dbPath, "--full")
			db := erasedTestOpen(t, dbPath)
			for _, resource := range []string{"items", "collections", "searches"} {
				syncTestAssertStoreCount(t, db, resource, 120)
			}
		})
	}
}

// When the identity request fails, or the profile changes after it, the pages
// themselves are checked before they are stored.
func TestSyncRefusesPagesOfAnotherLibrary(t *testing.T) {
	fake, _, dbPath := newLibrarySync(t)
	before := librarySyncLibraries(t, dbPath)
	openLibrary(fake, librarySyncSecond, 40, 1000, 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("limit") == "1" {
			http.Error(w, "not now", http.StatusBadRequest)
			return
		}
		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()
	for _, resources := range []string{deletedFeedResources, "collections"} {
		_, err := runDeletedFeedSync(t, srv.URL+"/users/0", dbPath, "--resources", resources)
		requireLibraryRefusal(t, err, "users/555", "users/777")
	}
	if after := librarySyncLibraries(t, dbPath); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("mirrored libraries = %v, want %v", after, before)
	}
}

func TestSyncRefusesForeignRecoveryBeforeFullSweep(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	db := erasedTestOpen(t, dbPath)
	old := librarySyncObject(librarySyncFirst, 1, 9, `"name":"Keep"`)
	if _, _, err := db.UpsertBatch("searches", []json.RawMessage{json.RawMessage(old.raw)}); err != nil {
		t.Fatal(err)
	}
	listed := librarySyncObject(librarySyncFirst, 2, 10, `"name":"Listed"`)
	foreign := librarySyncObject(librarySyncSecond, 3, 10, `"name":"Foreign"`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified-Version", "10")
		w.Header().Set("Total-Results", "2")
		switch {
		case r.URL.Query().Get("format") == "keys":
			fmt.Fprintf(w, "%s\n%s", listed.key, foreign.key)
		case r.URL.Query().Get("searchKey") != "":
			w.Header().Set("Total-Results", "1")
			fmt.Fprintf(w, "[%s]", foreign.raw)
		default:
			fmt.Fprintf(w, "[%s,%s]", listed.raw, listed.raw)
		}
	}))
	defer srv.Close()
	_, err := runDeletedFeedSync(t, srv.URL+"/users/555", dbPath, "--resources", "searches", "--full")
	requireLibraryRefusal(t, err, "users/555", "users/777")
	if _, err := db.Get("searches", old.key); err != nil {
		t.Fatalf("the foreign listing swept the original search: %v", err)
	}
}

// A mirror that an older version mixed keeps syncing, with a warning.
func TestSyncWarnsAboutAMirrorThatAlreadyMixesLibraries(t *testing.T) {
	fake, base, dbPath := newLibrarySync(t)
	db := erasedTestOpen(t, dbPath)
	foreign := librarySyncObject(librarySyncSecond, 980, 9, `"itemType":"book","title":"Foreign"`)
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{json.RawMessage(foreign.raw)}); err != nil {
		t.Fatal(err)
	}
	// An unconfirmed local write proves nothing: the API key can belong to
	// another account than the desktop.
	if _, err := db.ExecWrite(context.Background(), `INSERT INTO pending_writes (resource_type, id, changes) VALUES ('items', ?, '[]')`, foreign.key); err != nil {
		t.Fatal(err)
	}
	if libraries := librarySyncLibraries(t, dbPath); len(libraries) != 1 {
		t.Fatalf("libraries with an unconfirmed foreign write = %v, want one", libraries)
	}
	if _, err := db.ExecWrite(context.Background(), `DELETE FROM pending_writes`); err != nil {
		t.Fatal(err)
	}
	events, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources)
	if got := fmt.Sprint(events); err != nil || !strings.Contains(got, "mirror_holds_other_library") || !strings.Contains(got, "users/555, users/777") {
		t.Fatalf("sync of a mixed mirror = %s, %v; want a warning naming both", got, err)
	}
	openLibrary(fake, 888, 40, 1000, 1)
	_, err = runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources)
	requireLibraryRefusal(t, err, "users/555, users/777", "users/888", dbPath)
	openLibrary(fake, librarySyncFirst, 11, 0, 2)
	erasedTestSync(t, base, dbPath, "--full")
	erasedTestSync(t, base, dbPath)
	if libraries := librarySyncLibraries(t, dbPath); len(libraries) != 1 || libraries["users/555"] == nil {
		t.Fatalf("libraries after --full = %v, want users/555 alone", libraries)
	}
}

func TestSyncLibraryCheckRequests(t *testing.T) {
	fake, base, dbPath := newLibrarySync(t)
	db := erasedTestOpen(t, dbPath)
	guard := func(db *store.Store, base string, resources ...string) (int, error) {
		t.Helper()
		fake.mu.Lock()
		fake.requests = 0
		fake.mu.Unlock()
		_, err := guardSyncLibrary(context.Background(), syncTestClient(base), db, syncLibraryRun{resources: resources})
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return fake.requests, err
	}
	if n, err := guard(db, base, "items"); err != nil || n != 1 {
		t.Fatalf("same library: %d requests, %v; want one", n, err)
	}
	if n, err := guard(db, base, "schema"); err != nil || n != 0 {
		t.Fatalf("schema only: %d requests, %v; want none", n, err)
	}
	if n, err := guard(syncTestOpenStore(t), base, "items"); err != nil || n != 0 {
		t.Fatalf("first sync: %d requests, %v; want none", n, err)
	}
	// A base URL that names its library needs no request to be refused.
	n, err := guard(db, strings.TrimSuffix(base, "/users/0")+"/groups/42", "items")
	if n != 0 {
		t.Fatalf("named library: %d requests, want none", n)
	}
	requireLibraryRefusal(t, err, "users/555", "groups/42")
	// A library without live items is known by its other objects; one that
	// never signed in (ID 0) names none and does not refuse.
	openLibrary(fake, librarySyncSecond, 40, 1000, 0)
	_, err = guard(db, base, "items")
	requireLibraryRefusal(t, err, "users/777")
	openLibrary(fake, 0, 40, 1000, 1)
	if _, err := guard(db, base, "items"); err != nil {
		t.Fatalf("unknown library: %v; want no refusal", err)
	}
}

// Commands that refresh the mirror through a standalone pass are held to the
// same rule.
func TestSyncResourceRefusesAnotherLibrary(t *testing.T) {
	fake, base, dbPath := newLibrarySync(t)
	openLibrary(fake, librarySyncSecond, 40, 1000, 3)
	res := syncResource(context.Background(), syncTestClient(base), erasedTestOpen(t, dbPath), "items", 0, false, 0, false)
	requireLibraryRefusal(t, res.Err, "users/555", "users/777")
	if libraries := librarySyncLibraries(t, dbPath); libraries["users/777"] != nil {
		t.Fatalf("mirrored libraries = %v, want the second one absent", libraries)
	}
}

// A live read of another account answers, but caching its rows would make the
// mirror look already mixed, and sync only warns about such a mirror.
func TestLiveReadOfAnotherLibraryIsNotCached(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	helpersTestIsolateConfigEnv(t)
	fake := newDeletedFeedFake("/users/0")
	openLibrary(fake, librarySyncFirst, 10, 0, 2)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	base := srv.URL + "/users/0"
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	read := func() {
		t.Helper()
		data, prov, err := resolveRead(context.Background(), syncTestClient(base), &rootFlags{dataSource: "auto"}, "items", false, "/items", nil, nil)
		var rows []json.RawMessage
		if err != nil || prov.Source != "live" || json.Unmarshal(data, &rows) != nil || len(rows) == 0 {
			t.Fatalf("live read = %s, %+v, %v", data, prov, err)
		}
	}
	mirrored := func(library, index int) bool {
		t.Helper()
		ids, err := erasedTestOpen(t, dbPath).ResourceIDs("items")
		if err != nil {
			t.Fatal(err)
		}
		return ids[librarySyncObject(library, index, 1, `"itemType":"book"`).key]
	}

	// A mirror that names no library takes the rows of any.
	read()
	if !mirrored(librarySyncFirst, 0) {
		t.Fatal("a read into an empty mirror was not cached")
	}
	erasedTestSync(t, base, dbPath)

	openLibrary(fake, librarySyncSecond, 40, 1000, 2)
	read()
	if mirrored(librarySyncSecond, 1000) {
		t.Fatal("a read of another library was cached")
	}
	_, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources)
	requireLibraryRefusal(t, err, "users/555", "users/777")

	// ID 0 names no library.
	openLibrary(fake, 0, 40, 2000, 1)
	read()
	if !mirrored(0, 2000) {
		t.Fatal("a row without a library was not cached")
	}

	// A mirror that already mixes both keeps caching both.
	foreign := librarySyncObject(librarySyncSecond, 980, 9, `"itemType":"book","title":"Foreign"`)
	if _, _, err := erasedTestOpen(t, dbPath).UpsertBatch("items", []json.RawMessage{json.RawMessage(foreign.raw)}); err != nil {
		t.Fatal(err)
	}
	openLibrary(fake, librarySyncSecond, 40, 1000, 2)
	read()
	if !mirrored(librarySyncSecond, 1000) {
		t.Fatal("a mixed mirror stopped caching one of its libraries")
	}
}

// A replacement that stops early leaves a mirror that was never synced. The
// checkpoints of the first library would hide older objects of the second.
func TestSyncUnfinishedReplacementIsAnUnfinishedFirstSync(t *testing.T) {
	fake, base, dbPath := newLibrarySync(t)
	// The second library's objects are older than the first one's checkpoint.
	openLibrary(fake, librarySyncSecond, 5, 1000, 120)
	fake.mu.Lock()
	fake.version = 40
	fake.mu.Unlock()
	db := erasedTestOpen(t, dbPath)
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources, "--full", "--max-pages", "1"); err == nil {
		t.Fatal("a capped replacement = nil, want an incomplete full sync")
	}
	if ready, _, err := importItemsMirrorReady(context.Background(), db); err != nil || ready {
		t.Fatalf("mirror ready = %v, %v; want an unfinished first sync", ready, err)
	}
	for _, resource := range []string{"items", "collections", "searches"} {
		if synced, err := db.HasSyncBaselineContext(context.Background(), resource, base); err != nil || synced {
			t.Fatalf("%s baseline = %v, %v; want none", resource, synced, err)
		}
	}
	erasedTestSync(t, base, dbPath)
	// The two rows of the first library stay until a full sync completes.
	for _, resource := range []string{"items", "searches"} {
		syncTestAssertStoreCount(t, db, resource, 122)
	}
}
