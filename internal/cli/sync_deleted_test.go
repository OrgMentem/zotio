// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"zotio/internal/store"
)

// serveTestDeletedFeed answers GET <library>/deleted for a test fake of the
// Web API: no deletions, at the library version the fake already set on this
// response (or a version above any checkpoint when it set none). Incremental
// sync reads this route on the Web plane and refuses a feed without the
// header. It reports whether it answered.
func serveTestDeletedFeed(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasSuffix(r.URL.Path, "/deleted") {
		return false
	}
	version := w.Header().Get("Last-Modified-Version")
	if version == "" {
		version = strconv.Itoa(1 << 30)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Last-Modified-Version", version)
	_, _ = w.Write([]byte(`{"collections":[],"searches":[],"items":[],"tags":[],"settings":[]}`))
	return true
}

// deletedFeedObject is one object of the fake plane, with its own version.
type deletedFeedObject struct {
	key     string
	version int
	raw     string
}

// deletedFeedFake answers like the Zotero Web API: every listing carries
// Last-Modified-Version and Total-Results, `since` filters by object version,
// format=keys lists every key, keyed reads (itemKey, collectionKey,
// searchKey) return the listed objects that exist, and /deleted reports the
// keys deleted after `since` at the current library version.
type deletedFeedFake struct {
	mu      sync.Mutex
	prefix  string
	version int
	lists   map[string][]deletedFeedObject // collections, items, items/trash, searches
	deleted map[string]map[string]int      // bucket -> key -> version deleted at
	// deletedStatus, when non-zero, is the /deleted status; deletedNoVersion
	// drops its Last-Modified-Version header; deletedBody replaces its body.
	deletedStatus    int
	deletedNoVersion bool
	deletedBody      string
	// keyedStatus, when non-zero, fails every keyed read.
	keyedStatus int
	// keyedExtra, when non-empty, is a raw object every keyed read appends.
	keyedExtra string
	keyedTotal string
	// failList, when non-empty, fails ordinary listings of that list.
	failList string
	// onDeleted runs, under the fake's lock, before /deleted answers: it
	// models changes that land after the passes read their listings.
	onDeleted    func(f *deletedFeedFake)
	deletedSince []string
	keyedReads   []string
	requests     int
}

func newDeletedFeedFake(prefix string) *deletedFeedFake {
	return &deletedFeedFake{prefix: prefix, version: 10, lists: map[string][]deletedFeedObject{}, deleted: map[string]map[string]int{}}
}

func deletedFeedItem(key string, version int, fields string) deletedFeedObject {
	return deletedFeedObject{key: key, version: version, raw: fmt.Sprintf(`{"key":%q,"version":%d,"data":{"key":%q,"version":%d,%s}}`, key, version, key, version, fields)}
}

func (f *deletedFeedFake) set(list string, objs ...deletedFeedObject) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists[list] = objs
}

// deleteKeysLocked logs keys of bucket as deleted at version. The caller
// holds f.mu.
func (f *deletedFeedFake) deleteKeysLocked(bucket string, version int, keys ...string) {
	if f.deleted[bucket] == nil {
		f.deleted[bucket] = map[string]int{}
	}
	for _, k := range keys {
		f.deleted[bucket][k] = version
	}
}

func (f *deletedFeedFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	path := strings.TrimPrefix(r.URL.Path, f.prefix)
	q := r.URL.Query()
	if path == "/deleted" {
		f.deletedSince = append(f.deletedSince, q.Get("since"))
		if f.onDeleted != nil {
			f.onDeleted(f)
		}
		if f.deletedStatus != 0 {
			http.Error(w, "unavailable", f.deletedStatus)
			return
		}
		if !f.deletedNoVersion {
			w.Header().Set("Last-Modified-Version", strconv.Itoa(f.version))
		}
		w.Header().Set("Content-Type", "application/json")
		if f.deletedBody != "" {
			_, _ = w.Write([]byte(f.deletedBody))
			return
		}
		since, _ := strconv.Atoi(q.Get("since"))
		body := map[string][]string{"collections": {}, "searches": {}, "items": {}, "tags": {}, "settings": {}}
		for bucket, keys := range f.deleted {
			for key, at := range keys {
				if at > since {
					body[bucket] = append(body[bucket], key)
				}
			}
			sort.Strings(body[bucket])
		}
		_ = json.NewEncoder(w).Encode(body)
		return
	}
	if key, ok := strings.CutPrefix(path, "/items/"); ok && key != "trash" {
		for _, o := range append(slices.Clone(f.lists["items"]), f.lists["items/trash"]...) {
			if o.key == key {
				w.Header().Set("Last-Modified-Version", strconv.Itoa(f.version))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(o.raw))
				return
			}
		}
		http.NotFound(w, r)
		return
	}
	list := strings.TrimPrefix(path, "/")
	objs, ok := f.lists[list]
	if !ok {
		http.NotFound(w, r)
		return
	}
	version := strconv.Itoa(f.version)
	for _, keyParam := range []string{"itemKey", "collectionKey", "searchKey"} {
		keyed := q.Get(keyParam)
		if keyed == "" {
			continue
		}
		f.keyedReads = append(f.keyedReads, list+"?"+keyParam+"="+keyed)
		if f.keyedStatus != 0 {
			http.Error(w, "unavailable", f.keyedStatus)
			return
		}
		want := map[string]bool{}
		for _, k := range strings.Split(keyed, ",") {
			want[k] = true
		}
		pool := objs
		if list == "items" && q.Get("includeTrashed") == "1" {
			pool = append(slices.Clone(objs), f.lists["items/trash"]...)
		}
		var found []string
		for _, o := range pool {
			if want[o.key] {
				found = append(found, o.raw)
			}
		}
		if f.keyedExtra != "" {
			found = append(found, f.keyedExtra)
		}
		w.Header().Set("Last-Modified-Version", version)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Total-Results", strconv.Itoa(len(found)))
		if f.keyedTotal != "" {
			w.Header().Set("Total-Results", f.keyedTotal)
		}
		_, _ = w.Write([]byte("[" + strings.Join(found, ",") + "]"))
		return
	}
	if f.failList == list {
		http.Error(w, "unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Last-Modified-Version", version)
	if q.Get("format") == "keys" {
		keys := make([]string, 0, len(objs))
		for _, o := range objs {
			keys = append(keys, o.key)
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
		_, _ = w.Write([]byte(strings.Join(keys, "\n")))
		return
	}
	since, _ := strconv.Atoi(q.Get("since"))
	var matched []string
	for _, o := range objs {
		if o.version > since {
			matched = append(matched, o.raw)
		}
	}
	start, _ := strconv.Atoi(q.Get("start"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = len(matched)
	}
	end := min(start+limit, len(matched))
	page := []string{}
	if start < len(matched) {
		page = matched[start:end]
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Total-Results", strconv.Itoa(len(matched)))
	_, _ = w.Write([]byte("[" + strings.Join(page, ",") + "]"))
}

// runDeletedFeedSync runs one sync against baseURL and returns its JSON event
// lines and the command error.
func runDeletedFeedSync(t *testing.T, baseURL, dbPath string, args ...string) ([]map[string]any, error) {
	t.Helper()
	events, _, err := runDeletedFeedSyncSummary(t, baseURL, dbPath, args...)
	return events, err
}

// runDeletedFeedSyncSummary also returns the change summary that
// `watch --workflow-on-change` reads.
func runDeletedFeedSyncSummary(t *testing.T, baseURL, dbPath string, args ...string) ([]map[string]any, syncChangeSummary, error) {
	t.Helper()
	var summary syncChangeSummary
	cmd := newSyncCmdWithSummary(&rootFlags{configPath: testConfigFile(t, baseURL), timeout: 30 * time.Second}, &summary)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(append([]string{"--db", dbPath}, args...))
	err := cmd.Execute()
	var events []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(line), &ev) == nil {
			events = append(events, ev)
		}
	}
	return events, summary, err
}

func deletedFeedSummary(t *testing.T, events []map[string]any) map[string]any {
	t.Helper()
	for _, ev := range events {
		if ev["event"] == "sync_summary" {
			return ev
		}
	}
	t.Fatalf("no sync_summary event in %v", events)
	return nil
}

func deletedFeedVersion(t *testing.T, db *store.Store, resource string) int {
	t.Helper()
	v, _, err := db.StoredLibraryVersionContext(context.Background(), resource)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

const (
	deletedFeedItemKey   = "GHST2345"
	deletedFeedChildKey  = "GHST3456"
	deletedFeedCollKey   = "GHCL2345"
	deletedFeedSearchKey = "GHSR2345"
	deletedFeedKeepKey   = "KEEP2345"
)

// seedDeletedFeedFake gives the plane, at version 10, an item with an
// attachment child, a kept item, a collection and a saved search.
func seedDeletedFeedFake(f *deletedFeedFake) {
	f.set("items",
		deletedFeedItem(deletedFeedItemKey, 9, `"itemType":"book","title":"Ghost zebra item"`),
		deletedFeedItem(deletedFeedChildKey, 9, `"itemType":"attachment","parentItem":"`+deletedFeedItemKey+`","title":"Ghost zebra pdf"`),
		deletedFeedItem(deletedFeedKeepKey, 8, `"itemType":"book","title":"Kept item"`),
	)
	f.set("items/trash")
	f.set("collections", deletedFeedItem(deletedFeedCollKey, 9, `"name":"Ghost collection"`))
	f.set("searches", deletedFeedItem(deletedFeedSearchKey, 9, `"name":"Ghost search","conditions":[]`))
}

// deleteUpstream moves the plane to version 11 with the ghost objects gone
// and named by the deletion feed.
func deleteUpstream(f *deletedFeedFake) {
	f.mu.Lock()
	f.version = 11
	f.mu.Unlock()
	f.set("items", deletedFeedItem(deletedFeedKeepKey, 8, `"itemType":"book","title":"Kept item"`))
	f.set("collections")
	f.set("searches")
	f.mu.Lock()
	f.deleteKeysLocked("items", 11, deletedFeedItemKey, deletedFeedChildKey)
	f.deleteKeysLocked("collections", 11, deletedFeedCollKey)
	f.deleteKeysLocked("searches", 11, deletedFeedSearchKey)
	f.mu.Unlock()
}

const deletedFeedResources = "collections,items,items-trash,searches"

// baselineDeletedFeedMirror runs a plain first sync and adds a full-text row
// for the attachment child.
func baselineDeletedFeedMirror(t *testing.T, f *deletedFeedFake, baseURL, dbPath string) {
	t.Helper()
	if _, err := runDeletedFeedSync(t, baseURL, dbPath, "--resources", deletedFeedResources); err != nil {
		t.Fatalf("baseline sync: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.UpsertFulltextContext(context.Background(), []string{deletedFeedChildKey},
		[]json.RawMessage{json.RawMessage(`{"content":"ghost zebra full text","indexedPages":1,"totalPages":1}`)}, "test", map[string]int{deletedFeedChildKey: 9}); err != nil {
		t.Fatal(err)
	}
	if hits, err := db.SearchContext(context.Background(), "zebra", -1); err != nil || len(hits) == 0 {
		t.Fatalf("baseline search hits = %d, err %v; want the ghost rows indexed", len(hits), err)
	}
}

// An object another client deleted is absent from every incremental listing.
// The Web API deletion feed is the evidence: incremental sync reads it once
// and reaps the rows, full-text and FTS entries in the transaction that
// advances the cursors.
func TestSyncIncrementalReapsUpstreamDeletions(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, base, dbPath)
	// A full-text row whose attachment row is gone counts too.
	const textOnly = "TXTN2345"
	func() {
		db, err := store.OpenWithContext(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.UpsertFulltextContext(context.Background(), []string{textOnly},
			[]json.RawMessage{json.RawMessage(`{"content":"orphan text","indexedPages":1,"totalPages":1}`)}, "test", map[string]int{textOnly: 9}); err != nil {
			t.Fatal(err)
		}
	}()

	deleteUpstream(fake)
	fake.mu.Lock()
	fake.deleteKeysLocked("items", 11, textOnly)
	fake.mu.Unlock()
	events, changes, err := runDeletedFeedSyncSummary(t, base, dbPath, "--resources", deletedFeedResources)
	if err != nil {
		t.Fatalf("incremental sync: %v (events %v)", err, events)
	}
	if got := fake.deletedSince; len(got) != 1 || got[0] != "10" {
		t.Fatalf("/deleted requests = %v, want exactly one with since=10", got)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, check := range []struct{ resource, key string }{
		{"items", deletedFeedItemKey}, {"items", deletedFeedChildKey}, {"items-trash", deletedFeedItemKey},
		{"collections", deletedFeedCollKey}, {"searches", deletedFeedSearchKey},
	} {
		if ids, err := db.ResourceIDs(check.resource); err != nil || ids[check.key] {
			t.Errorf("%s/%s still mirrored (err %v)", check.resource, check.key, err)
		}
	}
	if ids, _ := db.ResourceIDs("items"); !ids[deletedFeedKeepKey] {
		t.Error("the kept item was reaped")
	}
	if _, ok, err := db.Fulltext(deletedFeedChildKey); err != nil || ok {
		t.Errorf("full text of the deleted attachment kept = %v (err %v)", ok, err)
	}
	if hits, err := db.SearchContext(context.Background(), "zebra", -1); err != nil || len(hits) != 0 {
		t.Errorf("search hits after reap = %d (err %v), want 0", len(hits), err)
	}
	var ftsRows int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM resources_fts WHERE id IN (?, ?, ?, ?)`,
		deletedFeedItemKey, deletedFeedChildKey, deletedFeedCollKey, deletedFeedSearchKey).Scan(&ftsRows); err != nil || ftsRows != 0 {
		t.Errorf("FTS rows for deleted objects = %d (err %v), want 0", ftsRows, err)
	}
	for _, resource := range strings.Split(deletedFeedResources, ",") {
		if v := deletedFeedVersion(t, db, resource); v != 11 {
			t.Errorf("%s checkpoint = %d, want 11", resource, v)
		}
		if cursor, _, _, err := db.GetSyncState(resource); err != nil || cursor != "" {
			t.Errorf("%s cursor = %q (err %v), want cleared", resource, cursor, err)
		}
	}
	summary := deletedFeedSummary(t, events)
	reaped, _ := summary["reaped"].(map[string]any)
	for resource, want := range map[string]float64{"items": 2, "collections": 1, "searches": 1, "fulltext": 2} {
		if got, _ := reaped[resource].(float64); got != want {
			t.Errorf("summary reaped[%s] = %v, want %v (summary %v)", resource, reaped[resource], want, summary)
		}
	}
	// The change total watch --workflow-on-change reads counts every reaped
	// row, the full-text-only one included.
	if changes.Deleted != 6 {
		t.Errorf("change summary Deleted = %d, want 6", changes.Deleted)
	}
	if _, ok, _ := db.Fulltext(textOnly); ok {
		t.Error("the full text of a deleted key with no item row survived")
	}
	completes := map[string]bool{}
	for _, ev := range events {
		if ev["event"] == "sync_complete" {
			completes[fmt.Sprint(ev["resource"])] = true
		}
	}
	for _, resource := range strings.Split(deletedFeedResources, ",") {
		if !completes[resource] {
			t.Errorf("no sync_complete event for %s after its checkpoint committed", resource)
		}
	}
}

// A deletion feed that fails, that does not say which version it covers,
// whose buckets are missing or not lists, or whose listed keys cannot be
// confirmed by a keyed read keeps every checkpoint and the rows, counts the
// held resources as no success, and the run exits 13.
func TestSyncKeepsCheckpointsWhenDeletionFeedIsUnreadable(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fastRetryBackoff(t)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, base, dbPath)
	deleteUpstream(fake)

	for _, tc := range []struct {
		name        string
		status      int
		noVersion   bool
		body        string
		keyedStatus int
		keyedExtra  string
		keyedTotal  string
	}{
		{name: "server error", status: http.StatusInternalServerError},
		{name: "no version header", noVersion: true},
		{name: "empty object", body: `{}`},
		{name: "null items bucket", body: `{"collections":[],"searches":[],"items":null}`},
		{name: "object items bucket", body: `{"collections":[],"searches":[],"items":{}}`},
		{name: "keyed read fails", keyedStatus: http.StatusInternalServerError},
		{name: "keyed read omits a live result", keyedTotal: "1"},
		{name: "keyed read without count evidence", keyedTotal: " "},
		{name: "keyed read returns unrequested key", keyedExtra: deletedFeedItem("ZZZZ2345", 10, `"itemType":"book","title":"Stray"`).raw},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake.mu.Lock()
			fake.deletedStatus, fake.deletedNoVersion, fake.deletedBody, fake.keyedStatus, fake.keyedExtra = tc.status, tc.noVersion, tc.body, tc.keyedStatus, tc.keyedExtra
			fake.keyedTotal = tc.keyedTotal
			fake.mu.Unlock()
			events, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources)
			if code := ExitCode(err); code != 13 {
				t.Fatalf("exit = %d (%v), want 13", code, err)
			}
			for _, ev := range events {
				if ev["event"] == "sync_complete" {
					t.Errorf("sync_complete for %v although its checkpoint was kept", ev["resource"])
				}
			}
			if got, _ := deletedFeedSummary(t, events)["success"].(float64); got != 0 {
				t.Errorf("summary success = %v, want 0 (every resource waited on the feed)", got)
			}
			db, err := store.OpenWithContext(context.Background(), dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, resource := range []string{"items", "items-trash", "searches"} {
				if v := deletedFeedVersion(t, db, resource); v != 10 {
					t.Errorf("%s checkpoint = %d, want 10 (kept)", resource, v)
				}
			}
			if ids, _ := db.ResourceIDs("items"); !ids[deletedFeedItemKey] {
				t.Error("item reaped without a trusted deletion feed")
			}
		})
	}

	// The next readable feed covers the same window.
	fake.mu.Lock()
	fake.deletedStatus, fake.deletedNoVersion, fake.deletedBody, fake.keyedStatus, fake.keyedExtra, fake.deletedSince = 0, false, "", 0, "", nil
	fake.keyedTotal = ""
	fake.mu.Unlock()
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
		t.Fatalf("retry sync: %v", err)
	}
	if got := fake.deletedSince; len(got) != 1 || got[0] != "10" {
		t.Fatalf("retry /deleted since = %v, want [10]", got)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if ids, _ := db.ResourceIDs("items"); ids[deletedFeedItemKey] {
		t.Error("retry did not reap the deleted item")
	}
}

// The desktop plane has no /deleted route; sync never asks it.
func TestSyncDesktopPlaneSendsNoDeletionFeedRequest(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/api/users/0")
	seedDeletedFeedFake(fake)
	routeLocalAPIToHandler(t, fake)
	base := "http://localhost:23119/api/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
		t.Fatalf("baseline sync: %v", err)
	}
	deleteUpstream(fake)
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
		t.Fatalf("incremental sync: %v", err)
	}
	if got := fake.deletedSince; len(got) != 0 {
		t.Fatalf("desktop /deleted requests = %v, want none", got)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if v := deletedFeedVersion(t, db, "items"); v != 11 {
		t.Errorf("desktop items checkpoint = %d, want 11", v)
	}
}

// A key with a pending local write that is not a delete is not dropped
// silently: the row and the write go, and the key is reported as
// deleted_upstream. A deletion marker this installation wrote stays.
func TestSyncReportsPendingWriteDeletedUpstream(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, base, dbPath)

	const purgedHere = "PRGD2345"
	func() {
		db, err := store.OpenWithContext(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.RecordPendingWrite("items", deletedFeedItemKey, []byte(`[{"field":"title","add":"Edited"}]`)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.UpsertKeyed("items", []string{purgedHere}, []json.RawMessage{json.RawMessage(`{"key":"PRGD2345","data":{"key":"PRGD2345","itemType":"book"}}`)}); err != nil {
			t.Fatal(err)
		}
		if err := db.ReapMirroredItem(purgedHere); err != nil {
			t.Fatal(err)
		}
	}()
	deleteUpstream(fake)
	fake.mu.Lock()
	fake.deleteKeysLocked("items", 11, purgedHere)
	fake.mu.Unlock()

	events, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources)
	if err != nil {
		t.Fatalf("incremental sync: %v", err)
	}
	summary := deletedFeedSummary(t, events)
	reported, _ := summary["deleted_upstream"].([]any)
	if len(reported) != 1 {
		t.Fatalf("deleted_upstream = %v, want exactly the pending write", summary["deleted_upstream"])
	}
	if entry, _ := reported[0].(map[string]any); entry["resource"] != "items" || entry["key"] != deletedFeedItemKey {
		t.Fatalf("deleted_upstream[0] = %v, want items/%s", reported[0], deletedFeedItemKey)
	}
	warned := false
	for _, ev := range events {
		if ev["event"] == "sync_warning" && ev["reason"] == "deleted_upstream" && ev["key"] == deletedFeedItemKey {
			warned = true
		}
	}
	if !warned {
		t.Error("no deleted_upstream sync_warning event for the pending write")
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pending, err := db.PendingWrites("items")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pending[deletedFeedItemKey]; ok {
		t.Error("the pending write for the deleted key survived")
	}
	if mark, ok := pending[purgedHere]; !ok || !mark.Deleted {
		t.Errorf("deletion marker for %s = %+v (present %v), want kept", purgedHere, mark, ok)
	}
}

func TestDeletionConfirmationRejectsAnotherLibrary(t *testing.T) {
	guard := &syncLibraryGuard{libraries: []string{"users/123"}}
	ctx := context.WithValue(t.Context(), syncLibraryGuardKey{}, guard)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Last-Modified-Version", "11")
		w.Header().Set("Total-Results", "1")
		_, _ = fmt.Fprint(w, `[{"key":"KEEP2345","library":{"type":"user","id":456}}]`)
	}))
	defer srv.Close()
	absent, err := confirmAbsent(ctx, syncTestClient(srv.URL), "/items", "itemKey", nil,
		[]string{"KEEP2345", "GHST2345"}, 11)
	if err == nil || guard.refused() == nil || len(absent) != 0 {
		t.Fatalf("absent = %v, err = %v; another library cannot prove a deletion", absent, err)
	}
}

func TestSyncReportsDeletedWriteAfterTrashSweepRemovedItsRow(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, base, dbPath)
	db := openDeletedFeedMirror(t, dbPath)
	const key = "TRSH2345"
	row := deletedFeedItem(key, 9, `"itemType":"book","deleted":1`)
	if _, _, err := db.UpsertBatch("items-trash", []json.RawMessage{json.RawMessage(row.raw)}); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordPendingWrite("items", key, []byte(`[{"field":"title","add":"Edited"}]`)); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.version = 11
	fake.deleteKeysLocked("items", 11, key)
	fake.mu.Unlock()
	events, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := db.PendingWriteCount(); err != nil || n != 0 {
		t.Fatalf("pending writes = %d, %v; want none", n, err)
	}
	if !slices.ContainsFunc(events, func(ev map[string]any) bool {
		return ev["reason"] == "deleted_upstream" && ev["key"] == key
	}) {
		t.Errorf("missing deleted_upstream warning for %s", key)
	}
}

// --since-version on a resource without a completed unfiltered pass would
// store only recent objects behind a completion stamp; it is refused before
// any request or write. A resource with a baseline keeps accepting it.
func TestSyncSinceVersionNeedsBaseline(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")

	_, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources, "--since-version", "5")
	if code := ExitCode(err); code != 9 {
		t.Fatalf("first --since-version exit = %d (%v), want 9", code, err)
	}
	if err == nil || !strings.Contains(err.Error(), "items") || !strings.Contains(err.Error(), "zotio sync") {
		t.Errorf("refusal %q must name the resource and the plain sync remedy", err)
	}
	if fake.requests != 0 {
		t.Errorf("refused sync sent %d requests, want 0", fake.requests)
	}
	if _, statErr := os.Stat(dbPath); !os.IsNotExist(statErr) {
		t.Errorf("refused sync created the mirror (stat err %v)", statErr)
	}

	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
		t.Fatalf("plain sync: %v", err)
	}
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources, "--since-version", "5"); err != nil {
		t.Fatalf("--since-version after a baseline: %v", err)
	}
	// A resource outside the baseline is still refused, by name.
	_, err = runDeletedFeedSync(t, base, dbPath, "--resources", "items,schema", "--since-version", "5")
	if code := ExitCode(err); code != 9 || !strings.Contains(fmt.Sprint(err), "schema") {
		t.Fatalf("--since-version with an unsynced resource: exit %d (%v), want 9 naming schema", code, err)
	}
}

// --max-pages and --latest-only cap a first pass without filtering it. A
// capped first pass keeps its resume cursor and stamps no completion, so it
// is no baseline for --since-version either.
func TestSyncCappedFirstPassStampsNoCompletion(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	for _, tc := range []struct {
		name     string
		args     []string
		wantExit int
	}{
		{name: "max-pages", args: []string{"--max-pages", "1"}, wantExit: 13},
		{name: "latest-only", args: []string{"--latest-only"}, wantExit: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newDeletedFeedFake("/users/0")
			var items []deletedFeedObject
			for i := range 150 {
				items = append(items, deletedFeedItem(fmt.Sprintf("CAP%05d", i), 9, `"itemType":"book","title":"Capped"`))
			}
			fake.set("items", items...)
			fake.set("items/trash")
			srv := httptest.NewServer(fake)
			defer srv.Close()
			base := srv.URL + "/users/0"
			dbPath := filepath.Join(t.TempDir(), "sync.db")
			_, err := runDeletedFeedSync(t, base, dbPath, append([]string{"--resources", "items"}, tc.args...)...)
			code := 0
			if err != nil {
				code = ExitCode(err)
			}
			if code != tc.wantExit {
				t.Fatalf("exit = %d (%v), want %d", code, err, tc.wantExit)
			}
			db, err := store.OpenWithContext(context.Background(), dbPath)
			if err != nil {
				t.Fatal(err)
			}
			cursor, lastSynced, _, err := db.GetSyncState("items")
			if err != nil {
				t.Fatal(err)
			}
			if cursor == "" || !lastSynced.IsZero() {
				t.Errorf("capped first pass: cursor %q, last_synced_at %v; want a resume cursor and no completion stamp", cursor, lastSynced)
			}
			if v := deletedFeedVersion(t, db, "items"); v != 0 {
				t.Errorf("capped first pass checkpoint = %d, want 0", v)
			}
			db.Close()
			_, err = runDeletedFeedSync(t, base, dbPath, "--resources", "items", "--since-version", "5")
			if code := ExitCode(err); code != 9 {
				t.Errorf("--since-version after a capped first pass: exit %d (%v), want 9", code, err)
			}
		})
	}
}

// An item zotio created and then moved to the trash is listed only by
// /items/trash. Its create marker, recorded under items, is confirmed there.
func TestSyncConfirmsCreateMarkerSeenOnlyInTrash(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
		t.Fatalf("baseline sync: %v", err)
	}
	const created = "NEWK2345"
	func() {
		db, err := store.OpenWithContext(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.CreateMirroredItem(created, json.RawMessage(`{"key":"NEWK2345","data":{"key":"NEWK2345","itemType":"book","title":"Created"}}`),
			[]byte(`[{"field":"item","add":{"itemType":"book","title":"Created"}}]`)); err != nil {
			t.Fatal(err)
		}
		if n, _ := db.PendingWriteCount(); n != 1 {
			t.Fatalf("pending writes after create = %d, want 1", n)
		}
	}()
	fake.mu.Lock()
	fake.version = 11
	fake.mu.Unlock()
	fake.set("items/trash", deletedFeedItem(created, 11, `"itemType":"book","title":"Created","deleted":1`))

	events, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got, _ := deletedFeedSummary(t, events)["pending_writes"].(float64); got != 0 {
		t.Errorf("summary pending_writes = %v, want 0", got)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pending, err := db.PendingWrites("items")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pending[created]; ok {
		keys := make([]string, 0, len(pending))
		for k := range pending {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Errorf("create marker for %s still pending (%v)", created, keys)
	}
}

// openDeletedFeedMirror opens the test mirror and closes it with the test.
func openDeletedFeedMirror(t *testing.T, dbPath string) *store.Store {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func deletedFeedTitle(t *testing.T, db *store.Store, resource, key string) string {
	t.Helper()
	raw, err := db.Get(resource, key)
	if err != nil {
		return ""
	}
	var obj struct {
		Data struct {
			Title string `json:"title"`
		} `json:"data"`
	}
	_ = json.Unmarshal(raw, &obj)
	return obj.Data.Title
}

// A key deleted and re-created under the same key inside one window (a
// snapshot restore does this) is listed by the pass and named by the feed.
// The keyed read finds it, so it stays.
func TestSyncKeepsKeyRecreatedInTheSameWindow(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, base, dbPath)

	fake.mu.Lock()
	fake.version = 12
	fake.deleteKeysLocked("items", 11, deletedFeedItemKey)
	fake.deleteKeysLocked("searches", 11, deletedFeedSearchKey)
	fake.lists["items"] = []deletedFeedObject{
		deletedFeedItem(deletedFeedItemKey, 12, `"itemType":"book","title":"Restored item"`),
		deletedFeedItem(deletedFeedChildKey, 9, `"itemType":"attachment","parentItem":"`+deletedFeedItemKey+`","title":"Ghost zebra pdf"`),
		deletedFeedItem(deletedFeedKeepKey, 8, `"itemType":"book","title":"Kept item"`),
	}
	fake.lists["searches"] = []deletedFeedObject{deletedFeedItem(deletedFeedSearchKey, 12, `"name":"Restored search","conditions":[]`)}
	fake.mu.Unlock()

	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if len(fake.keyedReads) == 0 {
		t.Fatal("no keyed read confirmed the listed keys")
	}
	db := openDeletedFeedMirror(t, dbPath)
	if got := deletedFeedTitle(t, db, "items", deletedFeedItemKey); got != "Restored item" {
		t.Errorf("re-created item title = %q, want it kept as Restored item", got)
	}
	if ids, _ := db.ResourceIDs("searches"); !ids[deletedFeedSearchKey] {
		t.Error("re-created search was reaped")
	}
	if v := deletedFeedVersion(t, db, "items"); v != 12 {
		t.Errorf("items checkpoint = %d, want 12", v)
	}
}

// A key re-created after the pass read its listing is not in the mirror's new
// rows, but the feed (read later) still names its deletion. The keyed read
// finds it, so the old row stays, the checkpoint stops at the pass's version,
// and the next sync brings the re-created object in.
func TestSyncKeepsKeyRecreatedAfterThePass(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, base, dbPath)

	deleteUpstream(fake)
	fake.mu.Lock()
	fake.onDeleted = func(f *deletedFeedFake) {
		f.version = 12
		f.lists["items"] = append(f.lists["items"], deletedFeedItem(deletedFeedItemKey, 12, `"itemType":"book","title":"Restored item"`))
		f.onDeleted = nil
	}
	fake.mu.Unlock()
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	func() {
		db, err := store.OpenWithContext(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if ids, _ := db.ResourceIDs("items"); !ids[deletedFeedItemKey] || ids[deletedFeedChildKey] {
			t.Errorf("after the first sync items = %v; want the re-created key kept and its deleted child reaped", ids)
		}
		if v := deletedFeedVersion(t, db, "items"); v != 11 {
			t.Errorf("items checkpoint = %d, want 11 (the pass's version)", v)
		}
	}()
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	db := openDeletedFeedMirror(t, dbPath)
	if got := deletedFeedTitle(t, db, "items", deletedFeedItemKey); got != "Restored item" {
		t.Errorf("item title after the next sync = %q, want Restored item", got)
	}
}

// The reap removes the keys the feed names and nothing reached through a
// mirrored parent link: an attachment moved to another parent before its old
// parent was deleted keeps its row and text even while the mirror still holds
// the stale link.
func TestSyncReapsOnlyKeysTheFeedNames(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, base, dbPath)

	fake.mu.Lock()
	fake.version = 11
	fake.deleteKeysLocked("items", 11, deletedFeedItemKey)
	fake.lists["items"] = []deletedFeedObject{deletedFeedItem(deletedFeedKeepKey, 8, `"itemType":"book","title":"Kept item"`)}
	// The move lands after the pass read its listing.
	fake.onDeleted = func(f *deletedFeedFake) {
		f.version = 12
		f.lists["items"] = append(f.lists["items"], deletedFeedItem(deletedFeedChildKey, 12, `"itemType":"attachment","parentItem":"`+deletedFeedKeepKey+`","title":"Ghost zebra pdf"`))
		f.onDeleted = nil
	}
	fake.mu.Unlock()
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
		t.Fatalf("sync: %v", err)
	}
	db := openDeletedFeedMirror(t, dbPath)
	ids, _ := db.ResourceIDs("items")
	if ids[deletedFeedItemKey] || !ids[deletedFeedChildKey] {
		t.Errorf("items = %v; want the named parent reaped and the moved attachment kept", ids)
	}
	if _, ok, _ := db.Fulltext(deletedFeedChildKey); !ok {
		t.Error("the moved attachment lost its full text")
	}
}

// One database fed by two libraries: a row recorded for another library is
// not reaped on this library's feed, and the run warns once.
func TestSyncKeepsRowsOfAnotherLibrary(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	const lib = `"library":{"type":"user","id":12345}`
	fake := newDeletedFeedFake("/users/12345")
	fake.set("items", deletedFeedObject{key: deletedFeedKeepKey, version: 8,
		raw: `{"key":"` + deletedFeedKeepKey + `","version":8,` + lib + `,"data":{"key":"` + deletedFeedKeepKey + `","version":8,"itemType":"book","title":"Kept item"}}`})
	fake.set("items/trash")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/12345"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items"); err != nil {
		t.Fatalf("baseline sync: %v", err)
	}
	const other = "GRPX2345"
	func() {
		db, err := store.OpenWithContext(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.UpsertKeyed("items", []string{other}, []json.RawMessage{json.RawMessage(
			`{"key":"GRPX2345","version":3,"library":{"type":"group","id":99},"data":{"key":"GRPX2345","version":3,"itemType":"book","title":"Group item"}}`)}); err != nil {
			t.Fatal(err)
		}
	}()
	fake.mu.Lock()
	fake.version = 11
	fake.deleteKeysLocked("items", 11, other)
	fake.mu.Unlock()
	events, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items")
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	warnings := 0
	for _, ev := range events {
		if ev["event"] == "sync_warning" && ev["reason"] == "mixed_libraries" {
			warnings++
		}
	}
	if warnings != 1 {
		t.Errorf("mixed_libraries warnings = %d, want 1", warnings)
	}
	db := openDeletedFeedMirror(t, dbPath)
	if ids, _ := db.ResourceIDs("items"); !ids[other] {
		t.Error("a row of another library was reaped by this library's feed")
	}
}

// A create confirmed by the read plane must not clear an update recorded
// after it that the listed copy does not show yet, whether the copy is listed
// under items-trash or under items.
func TestSyncConfirmsCreateButKeepsUnconfirmedUpdate(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	for _, list := range []string{"items/trash", "items"} {
		t.Run(list, func(t *testing.T) {
			fake := newDeletedFeedFake("/users/0")
			seedDeletedFeedFake(fake)
			srv := httptest.NewServer(fake)
			defer srv.Close()
			base := srv.URL + "/users/0"
			dbPath := filepath.Join(t.TempDir(), "sync.db")
			if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
				t.Fatalf("baseline sync: %v", err)
			}
			const created = "NEWK2345"
			func() {
				db, err := store.OpenWithContext(context.Background(), dbPath)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				row := json.RawMessage(`{"key":"NEWK2345","data":{"key":"NEWK2345","itemType":"book","title":"Created"}}`)
				if err := db.CreateMirroredItem(created, row, []byte(`[{"field":"item","add":{"itemType":"book","title":"Created"}}]`)); err != nil {
					t.Fatal(err)
				}
				if err := db.UpsertMirroredWrite("items", created, json.RawMessage(`{"key":"NEWK2345","data":{"key":"NEWK2345","itemType":"book","title":"Updated"}}`),
					[]byte(`[{"field":"title","add":"Updated","was":["Created"]}]`)); err != nil {
					t.Fatal(err)
				}
			}()
			fake.mu.Lock()
			fake.version = 11
			fake.lists[list] = append(fake.lists[list], deletedFeedItem(created, 11, `"itemType":"book","title":"Created"`))
			fake.mu.Unlock()
			if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
				t.Fatalf("sync: %v", err)
			}
			db := openDeletedFeedMirror(t, dbPath)
			pending, err := db.PendingWrites("items")
			if err != nil {
				t.Fatal(err)
			}
			mark, ok := pending[created]
			if !ok {
				t.Fatal("the unconfirmed update was cleared with the confirmed create")
			}
			if strings.Contains(string(mark.Changes), `"item"`) || !strings.Contains(string(mark.Changes), "Updated") {
				t.Errorf("marker changes = %s; want only the update", mark.Changes)
			}
		})
	}
}

// A completed --full pass of items and items-trash proves absence: a create
// or update marker for a key in neither complete listing is dropped and
// reported. An incremental sync whose feed does not name the key keeps it.
func TestFullSyncDropsPendingWriteForUnlistedKey(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
		t.Fatalf("baseline sync: %v", err)
	}
	const gone = "GONE2345"
	func() {
		db, err := store.OpenWithContext(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.RecordPendingWrite("items", gone, []byte(`[{"field":"item","add":{"itemType":"book","title":"Gone"}}]`)); err != nil {
			t.Fatal(err)
		}
	}()
	pendingFor := func() bool {
		db, err := store.OpenWithContext(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		pending, err := db.PendingWrites("items")
		if err != nil {
			t.Fatal(err)
		}
		_, ok := pending[gone]
		return ok
	}
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
		t.Fatalf("incremental sync: %v", err)
	}
	if !pendingFor() {
		t.Fatal("an incremental sync whose feed does not name the key dropped its marker")
	}
	events, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources, "--full")
	if err != nil {
		t.Fatalf("full sync: %v", err)
	}
	if pendingFor() {
		t.Fatal("a complete --full pass left the marker of a key it did not list")
	}
	reported, _ := deletedFeedSummary(t, events)["deleted_upstream"].([]any)
	if len(reported) != 1 || reported[0].(map[string]any)["key"] != gone {
		t.Errorf("deleted_upstream = %v, want %s", reported, gone)
	}
}

// The deferred checkpoints stop at the lower of each pass's watermark and the
// feed's version, with unequal stored checkpoints per resource.
func TestSyncDeletionCheckpointsFollowTheFeedVersion(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	for _, tc := range []struct {
		name        string
		feedVersion int
		want        int
	}{
		{name: "feed above the watermark", feedVersion: 20, want: 18},
		{name: "feed below the watermark", feedVersion: 16, want: 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newDeletedFeedFake("/users/0")
			seedDeletedFeedFake(fake)
			srv := httptest.NewServer(fake)
			defer srv.Close()
			base := srv.URL + "/users/0"
			dbPath := filepath.Join(t.TempDir(), "sync.db")
			baselineDeletedFeedMirror(t, fake, base, dbPath)
			// Searches alone advance to 15: the stored checkpoints differ.
			fake.mu.Lock()
			fake.version = 15
			fake.mu.Unlock()
			if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", "searches"); err != nil {
				t.Fatalf("searches sync: %v", err)
			}
			fake.mu.Lock()
			fake.version = 18
			fake.deleteKeysLocked("items", 12, deletedFeedItemKey)
			fake.lists["items"] = []deletedFeedObject{
				deletedFeedItem(deletedFeedChildKey, 9, `"itemType":"attachment","parentItem":"`+deletedFeedItemKey+`","title":"Ghost zebra pdf"`),
				deletedFeedItem(deletedFeedKeepKey, 17, `"itemType":"book","title":"Kept item edited"`),
			}
			feedVersion := tc.feedVersion
			fake.onDeleted = func(f *deletedFeedFake) { f.version = feedVersion }
			fake.mu.Unlock()
			if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
				t.Fatalf("sync: %v", err)
			}
			if got := fake.deletedSince; got[len(got)-1] != "10" {
				t.Errorf("/deleted since = %v, want the lowest stored checkpoint 10", got)
			}
			db := openDeletedFeedMirror(t, dbPath)
			for _, resource := range strings.Split(deletedFeedResources, ",") {
				if v := deletedFeedVersion(t, db, resource); v != tc.want {
					t.Errorf("%s checkpoint = %d, want %d", resource, v, tc.want)
				}
			}
			if ids, _ := db.ResourceIDs("items"); ids[deletedFeedItemKey] {
				t.Error("the deleted item was not reaped")
			}
		})
	}
}

// A run whose searches pass fails commits the other checkpoints; the next
// clean run rereads the searches window from its own checkpoint.
func TestSyncPartialRunThenCleanRun(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fastRetryBackoff(t)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, base, dbPath)
	deleteUpstream(fake)
	fake.mu.Lock()
	fake.failList = "searches"
	fake.mu.Unlock()
	_, _ = runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources)
	func() {
		db, err := store.OpenWithContext(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if v := deletedFeedVersion(t, db, "items"); v != 11 {
			t.Errorf("items checkpoint after the partial run = %d, want 11", v)
		}
		if v := deletedFeedVersion(t, db, "searches"); v != 10 {
			t.Errorf("searches checkpoint after its failed pass = %d, want 10", v)
		}
	}()
	fake.mu.Lock()
	fake.failList, fake.deletedSince = "", nil
	fake.mu.Unlock()
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources); err != nil {
		t.Fatalf("clean run: %v", err)
	}
	if got := fake.deletedSince; len(got) != 1 || got[0] != "10" {
		t.Errorf("clean run /deleted since = %v, want [10] (the searches checkpoint)", got)
	}
	db := openDeletedFeedMirror(t, dbPath)
	if v := deletedFeedVersion(t, db, "searches"); v != 11 {
		t.Errorf("searches checkpoint after the clean run = %d, want 11", v)
	}
	if ids, _ := db.ResourceIDs("searches"); ids[deletedFeedSearchKey] {
		t.Error("the deleted search survived the clean run")
	}
}

// A deletion transaction that fails rolls back every reap and every
// checkpoint together, and the run exits 13.
func TestSyncDeletionTransactionRollsBack(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, base, dbPath)
	deleteUpstream(fake)
	func() {
		db, err := store.OpenWithContext(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.DB().Exec(`CREATE TRIGGER fail_search_reap BEFORE DELETE ON resources
			WHEN OLD.resource_type = 'searches' BEGIN SELECT RAISE(ABORT, 'injected reap failure'); END`); err != nil {
			t.Fatal(err)
		}
	}()
	_, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items,searches")
	if code := ExitCode(err); code != 13 {
		t.Fatalf("exit = %d (%v), want 13", code, err)
	}
	db := openDeletedFeedMirror(t, dbPath)
	if ids, _ := db.ResourceIDs("items"); !ids[deletedFeedItemKey] {
		t.Error("an item reap committed although the transaction failed")
	}
	for _, resource := range []string{"items", "items-trash", "searches"} {
		if v := deletedFeedVersion(t, db, resource); v != 10 {
			t.Errorf("%s checkpoint = %d, want 10 (rolled back)", resource, v)
		}
	}
}

// The --since-version baseline check reads the mirror read-only: a file it
// cannot read as a mirror stays exactly as it was.
func TestSyncSinceVersionCheckWritesNothing(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	fake := newDeletedFeedFake("/users/0")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := runDeletedFeedSync(t, srv.URL+"/users/0", dbPath, "--resources", "items", "--since-version", "5")
	if code := ExitCode(err); code != 9 {
		t.Fatalf("exit = %d (%v), want 9", code, err)
	}
	if info, statErr := os.Stat(dbPath); statErr != nil || info.Size() != 0 {
		t.Errorf("the refused sync wrote the mirror file (size %v, err %v)", info.Size(), statErr)
	}
	if fake.requests != 0 {
		t.Errorf("refused sync sent %d requests", fake.requests)
	}
}
