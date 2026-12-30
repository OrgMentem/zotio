// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"zotio/internal/store"
)

// checkpointKey builds a valid Zotero key from n.
func checkpointKey(n int) string {
	digits := []byte(fmt.Sprintf("%04d", n))
	for i := range digits {
		digits[i] = 'A' + digits[i] - '0'
	}
	return "MMMM" + string(digits)
}

type checkpointObject struct {
	key     string
	version int
}

// checkpointPlane is a Web-like read plane with one paged listing. Every other
// listing is empty.
type checkpointPlane struct {
	mu      sync.Mutex
	path    string
	version int
	objects []checkpointObject
	// afterFirstPage runs once, after the next offset-0 page is rendered.
	afterFirstPage func()
	// beforeKeyed runs before each keyed read.
	beforeKeyed func()
	failKeyed   bool
	keyListings int
	keyedReads  int
	// desktop answers keyed reads like the desktop API: an item brings its
	// child, and collectionKey is ignored.
	desktop bool
	// bare sends neither Total-Results nor a version.
	bare bool
	// moveAt is the page offset after which afterFirstPage runs.
	moveAt int
}

func (p *checkpointPlane) add(n, version int) {
	p.objects = append(p.objects, checkpointObject{checkpointKey(n), version})
}

func (p *checkpointPlane) remove(n int) {
	p.objects = slices.DeleteFunc(p.objects, func(o checkpointObject) bool { return o.key == checkpointKey(n) })
}

// move drops one object of the first page and adds a new one, so the total is
// unchanged and the object at offset 100 slides into the page already read.
func (p *checkpointPlane) move() {
	p.afterFirstPage = func() {
		p.version++
		p.remove(5)
		p.add(9000, p.version)
	}
}

func (p *checkpointPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	q := r.URL.Query()
	if !p.bare {
		w.Header().Set("Last-Modified-Version", strconv.Itoa(p.version))
	}
	// The desktop's single-object route returns trashed children too, with no
	// flag of their own.
	if key, ok := strings.CutPrefix(r.URL.Path, "/api/users/0/items/"); p.desktop && ok && key != "trash" {
		for _, o := range p.objects {
			if o.key == key {
				_ = json.NewEncoder(w).Encode(map[string]any{"key": o.key, "version": o.version, "data": map[string]any{"key": o.key, "version": o.version, "itemType": "note"}})
				return
			}
		}
		http.NotFound(w, r)
		return
	}
	if r.URL.Path == "/users/0/deleted" {
		_, _ = fmt.Fprint(w, `{"collections":[],"searches":[],"items":[],"tags":[]}`)
		return
	}
	since, _ := strconv.Atoi(q.Get("since"))
	var match []checkpointObject
	keyedTrash := p.trash() && q.Get("itemKey") != "" && r.URL.Path == strings.TrimSuffix(p.path, "/trash")
	if r.URL.Path == p.path || keyedTrash {
		keys := q.Get("itemKey") + q.Get("collectionKey")
		if p.desktop {
			keys = q.Get("itemKey")
		}
		for _, o := range p.objects {
			if o.version > since && (keys == "" || strings.Contains(keys, o.key)) {
				match = append(match, o)
			}
		}
	}
	if q.Get("format") == "keys" {
		if r.URL.Path == p.path {
			p.keyListings++
		}
		if !p.bare {
			w.Header().Set("Total-Results", strconv.Itoa(len(match)))
		}
		for _, o := range match {
			_, _ = fmt.Fprintln(w, o.key)
		}
		return
	}
	if q.Get("itemKey")+q.Get("collectionKey") != "" {
		p.keyedReads++
		if p.desktop {
			if q.Get("itemKey") != "" {
				for i := range match {
					match = append(match, checkpointObject{checkpointKey(7000 + i), p.version})
				}
			}
			if limit, err := strconv.Atoi(q.Get("limit")); err == nil {
				match = match[:min(limit, len(match))]
			}
			w.Header().Set("Total-Results", strconv.Itoa(len(match)))
			p.writeRows(w, match)
			return
		}
		if p.beforeKeyed != nil {
			p.beforeKeyed()
			p.ServeKeyed(w, q.Get("itemKey")+q.Get("collectionKey"))
			return
		}
		if p.failKeyed {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}
	start, _ := strconv.Atoi(q.Get("start"))
	if !p.bare {
		w.Header().Set("Total-Results", strconv.Itoa(len(match)))
	}
	p.writeRows(w, match[min(start, len(match)):min(start+100, len(match))])
	if r.URL.Path == p.path && start == p.moveAt && p.afterFirstPage != nil {
		p.afterFirstPage()
		p.afterFirstPage = nil
	}
}

// ServeKeyed answers a keyed read from the current objects.
func (p *checkpointPlane) ServeKeyed(w http.ResponseWriter, keys string) {
	var match []checkpointObject
	for _, o := range p.objects {
		if strings.Contains(keys, o.key) {
			match = append(match, o)
		}
	}
	w.Header().Set("Total-Results", strconv.Itoa(len(match)))
	p.writeRows(w, match)
}

// trash reports a plane whose listing is the item trash. A trashed item is
// still read by key under /items, and the Web API flags it.
func (p *checkpointPlane) trash() bool { return strings.HasSuffix(p.path, "/trash") }

func (p *checkpointPlane) writeRows(w http.ResponseWriter, objects []checkpointObject) {
	rows := []any{}
	for _, o := range objects {
		data := map[string]any{"key": o.key, "version": o.version, "itemType": "book", "name": o.key, "title": o.key}
		if p.trash() && !p.desktop {
			data["deleted"] = 1
		}
		rows = append(rows, map[string]any{"key": o.key, "version": o.version, "data": data})
	}
	_ = json.NewEncoder(w).Encode(rows)
}

func startCheckpointPlane(t *testing.T, p *checkpointPlane) string {
	t.Helper()
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return srv.URL + "/users/0"
}

func checkpointState(t *testing.T, dbPath, resource string, keys ...string) (int, []string) {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var missing []string
	for _, key := range keys {
		if _, err := db.GetContext(context.Background(), resource, key); err != nil {
			missing = append(missing, key)
		}
	}
	return deletedFeedVersion(t, db, resource), missing
}

// A removal and an insertion during the walk keep Total-Results equal and skip
// an unchanged object. The checkpoint must not pass it unread.
func TestSyncMovedListingFetchesSkippedObjects(t *testing.T) {
	for _, tc := range []struct {
		name, resource, path string
		baseline             bool
		args                 []string
	}{
		{name: "full items", resource: "items", path: "/users/0/items", args: []string{"--full"}},
		{name: "first items", resource: "items", path: "/users/0/items"},
		{name: "incremental items", resource: "items", path: "/users/0/items", baseline: true},
		{name: "first trash", resource: "items-trash", path: "/users/0/items/trash"},
		{name: "first collections", resource: "collections", path: "/users/0/collections"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plane := &checkpointPlane{path: tc.path, version: 10}
			base := startCheckpointPlane(t, plane)
			dbPath := filepath.Join(t.TempDir(), "data.db")
			args := append([]string{"--resources", tc.resource}, tc.args...)
			version := 10
			if tc.baseline {
				plane.add(8000, 10)
				if _, err := runDeletedFeedSync(t, base, dbPath, args...); err != nil {
					t.Fatalf("baseline sync: %v", err)
				}
				version = 20
				plane.version = version
			}
			for i := range 150 {
				plane.add(i, version)
			}
			plane.move()
			if _, err := runDeletedFeedSync(t, base, dbPath, args...); err != nil {
				t.Fatalf("sync over a moving listing: %v", err)
			}
			got, missing := checkpointState(t, dbPath, tc.resource, checkpointKey(100), checkpointKey(9000))
			if len(missing) > 0 || got != version {
				t.Fatalf("missing = %v, checkpoint = %d; want none and %d", missing, got, version)
			}

			// A version-stable walk of the same listing needs no key listing,
			// except to sweep collections, whose pages have no stable order.
			wantListings := 0
			if tc.resource == "collections" {
				wantListings = 1
			}
			plane.keyListings, plane.keyedReads = 0, 0
			if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", tc.resource, "--full"); err != nil {
				t.Fatalf("stable sync: %v", err)
			}
			if plane.keyListings != wantListings || plane.keyedReads != 0 {
				t.Errorf("stable pass sent %d key listings and %d keyed reads, want %d and none", plane.keyListings, plane.keyedReads, wantListings)
			}
		})
	}
}

// Without the unread objects the checkpoint stays, and the next run retries.
func TestSyncMovedListingHoldsCheckpointWhenKeyedReadFails(t *testing.T) {
	plane := &checkpointPlane{path: "/users/0/items", version: 10}
	base := startCheckpointPlane(t, plane)
	dbPath := filepath.Join(t.TempDir(), "data.db")
	plane.add(8000, 10)
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items"); err != nil {
		t.Fatalf("baseline sync: %v", err)
	}
	plane.version = 20
	for i := range 150 {
		plane.add(i, 20)
	}
	plane.move()
	plane.failKeyed = true
	events, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items")
	if err == nil || ExitCode(err) != 13 {
		t.Fatalf("sync err = %v, want exit 13", err)
	}
	for _, event := range events {
		if event["event"] == "sync_complete" && event["resource"] == "items" {
			t.Error("reported items complete despite the missing object")
		}
	}
	summary := deletedFeedSummary(t, events)
	if summary["resources"] != float64(2) || summary["success"] != float64(1) || summary["incomplete"] != float64(1) {
		t.Errorf("summary = %v, want only the trash pass to count as successful", summary)
	}
	if got, _ := checkpointState(t, dbPath, "items"); got != 10 {
		t.Fatalf("checkpoint = %d, want 10", got)
	}
	plane.failKeyed = false
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	got, missing := checkpointState(t, dbPath, "items", checkpointKey(100))
	if len(missing) > 0 || got != 21 {
		t.Fatalf("after retry missing = %v, checkpoint = %d; want none and 21", missing, got)
	}
}

// A threshold above the checkpoint leaves a window unread, so the checkpoint
// stays and the next plain sync reads it.
func TestSyncSinceVersionAboveCheckpointKeepsIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "plain"},
		{name: "full", args: []string{"--full"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plane := &checkpointPlane{path: "/users/0/items", version: 100}
			base := startCheckpointPlane(t, plane)
			dbPath := filepath.Join(t.TempDir(), "data.db")
			run := func(args ...string) {
				t.Helper()
				if _, err := runDeletedFeedSync(t, base, dbPath, append([]string{"--resources", "items"}, args...)...); err != nil {
					t.Fatalf("sync %v: %v", args, err)
				}
			}
			plane.add(1, 100)
			run()
			plane.add(200, 200)
			plane.add(300, 300)
			plane.version = 300
			run(append([]string{"--since-version", "250"}, tc.args...)...)
			if got, missing := checkpointState(t, dbPath, "items", checkpointKey(300)); got != 100 || len(missing) > 0 {
				t.Fatalf("after --since-version 250: checkpoint = %d, missing = %v; want 100 and none", got, missing)
			}
			run()
			if got, missing := checkpointState(t, dbPath, "items", checkpointKey(200)); got != 300 || len(missing) > 0 {
				t.Fatalf("after plain sync: checkpoint = %d, missing = %v; want 300 and none", got, missing)
			}
			// A threshold at or below the checkpoint skips nothing.
			plane.add(400, 400)
			plane.version = 400
			run(append([]string{"--since-version", "300"}, tc.args...)...)
			if got, _ := checkpointState(t, dbPath, "items"); got != 400 {
				t.Fatalf("after --since-version 300: checkpoint = %d, want 400", got)
			}
		})
	}
}

// A listed object removed before its keyed read is gone, not unread.
func TestSyncMovedListingAcceptsKeyRemovedBeforeKeyedRead(t *testing.T) {
	plane := &checkpointPlane{path: "/users/0/items", version: 10}
	base := startCheckpointPlane(t, plane)
	dbPath := filepath.Join(t.TempDir(), "data.db")
	for i := range 150 {
		plane.add(i, 10)
	}
	plane.move()
	plane.beforeKeyed = func() { plane.remove(100) }
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items"); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got, _ := checkpointState(t, dbPath, "items"); got != 10 || plane.keyedReads == 0 {
		t.Fatalf("checkpoint = %d after %d keyed reads, want 10 after at least one", got, plane.keyedReads)
	}
}

// The desktop API answers a keyed read with more than the requested rows.
func TestSyncMovedListingOnDesktopPlane(t *testing.T) {
	for _, tc := range []struct{ resource, route string }{
		{"items", "items"}, {"collections", "collections"}, {"items-trash", "items/trash"},
	} {
		resource := tc.resource
		t.Run(resource, func(t *testing.T) {
			plane := &checkpointPlane{path: "/api/users/0/" + tc.route, version: 10, desktop: true}
			routeLocalAPIToHandler(t, plane)
			for i := range 150 {
				plane.add(i, 10)
			}
			plane.move()
			dbPath := filepath.Join(t.TempDir(), "data.db")
			if _, err := runDeletedFeedSync(t, "http://localhost:23119/api/users/0", dbPath, "--resources", resource); err != nil {
				t.Fatalf("sync: %v", err)
			}
			got, missing := checkpointState(t, dbPath, resource, checkpointKey(100), checkpointKey(9000))
			if got != 10 || len(missing) > 0 || plane.keyedReads == 0 {
				t.Fatalf("checkpoint = %d, missing = %v, keyed reads = %d; want 10, none and some", got, missing, plane.keyedReads)
			}
		})
	}
}

// A plane that reports neither header cannot be verified, and must not exit 13
// on every run.
func TestSyncPagedListingWithoutEvidenceCompletes(t *testing.T) {
	plane := &checkpointPlane{path: "/users/0/items", version: 10, bare: true}
	base := startCheckpointPlane(t, plane)
	for i := range 150 {
		plane.add(i, 10)
	}
	dbPath := filepath.Join(t.TempDir(), "data.db")
	events, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items")
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if !slices.ContainsFunc(events, func(ev map[string]any) bool { return ev["reason"] == "listing_unverifiable" }) {
		t.Errorf("events = %v, want a listing_unverifiable warning", events)
	}
}

func requireSyncedVersions(t *testing.T, raw json.RawMessage, want int) {
	t.Helper()
	var item struct {
		Version int `json:"version"`
		Data    struct {
			Version int `json:"version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatal(err)
	}
	if item.Version != want || item.Data.Version != want {
		t.Fatalf("want version and data.version %d, got %s", want, raw)
	}
}

func TestSyncVersionReloadResumesOnlyWithTheOriginalOrder(t *testing.T) {
	for _, alias := range []bool{false, true} {
		t.Run(fmt.Sprintf("reset_with_alias=%t", alias), func(t *testing.T) {
			plane := &checkpointPlane{path: "/users/0/items", version: 10}
			for i := range 101 {
				plane.add(i, 10)
			}
			// The fallback order puts key 0 on the second page. The server
			// accepts dateAdded again on resume, where it would miss key 0.
			fallback := &checkpointPlane{path: plane.path, version: plane.version, objects: slices.Clone(plane.objects)}
			slices.Reverse(fallback.objects)
			var rejectSort atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == plane.path && req.URL.Query().Get("sort") == "dateAdded" {
					if rejectSort.Load() {
						http.Error(w, "sort not supported", http.StatusBadRequest)
						return
					}
					plane.ServeHTTP(w, req)
					return
				}
				fallback.ServeHTTP(w, req)
			}))
			defer srv.Close()
			base := srv.URL + "/users/0"
			path := filepath.Join(t.TempDir(), "data.db")
			run := func(code int, args ...string) {
				t.Helper()
				_, err := runDeletedFeedSync(t, base, path, args...)
				if (err == nil) != (code == 0) || err != nil && ExitCode(err) != code {
					t.Fatalf("%v: %v, want exit %d", args, err, code)
				}
			}
			run(0, "--resources", "items")
			run(13, "--resources", "items", "--full", "--max-pages", "1")
			rejectSort.Store(true)
			run(13, "--resources", "items", "--max-pages", "1")
			rejectSort.Store(false)
			if alias {
				run(0, "--resources", "items-top", "--full")
				run(13, "--resources", "items", "--max-pages", "1")
			}
			run(0, "--resources", "items", "--max-pages", "1")
			db := erasedTestOpen(t, path)
			for i := range 101 {
				raw, err := db.Get("items", checkpointKey(i))
				if err != nil {
					t.Fatal(err)
				}
				requireSyncedVersions(t, raw, 10)
			}
		})
	}
}

// A resumed pass that moves would fetch its whole earlier prefix by key; a new
// walk costs less, and the next run does one.
func TestSyncMovedResumedPassRestarts(t *testing.T) {
	plane := &checkpointPlane{path: "/users/0/items", version: 10}
	base := startCheckpointPlane(t, plane)
	dbPath := filepath.Join(t.TempDir(), "data.db")
	plane.add(8000, 10)
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items"); err != nil {
		t.Fatalf("baseline sync: %v", err)
	}
	plane.version = 20
	for i := range 450 {
		plane.add(i, 20)
	}
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items", "--max-pages", "3"); ExitCode(err) != 13 {
		t.Fatalf("capped sync err = %v, want exit 13", err)
	}
	plane.moveAt = 300
	plane.move()
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items"); ExitCode(err) != 13 || plane.keyedReads != 0 {
		t.Fatalf("moved resume err = %v after %d keyed reads, want exit 13 and none", err, plane.keyedReads)
	}
	if _, err := runDeletedFeedSync(t, base, dbPath, "--resources", "items"); err != nil {
		t.Fatalf("new walk: %v", err)
	}
	if got, missing := checkpointState(t, dbPath, "items", checkpointKey(400)); got != 21 || len(missing) > 0 {
		t.Fatalf("checkpoint = %d, missing = %v; want 21 and none", got, missing)
	}
}
