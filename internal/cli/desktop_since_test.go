// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"zotio/internal/store"
)

const oldDesktopBase = "http://localhost:23119/api/users/0"

type desktopObject struct {
	version, clientVersion int
	title                  string
	added, modified        int
	trashed                bool
}

// sinceDesktop is a synthetic desktop. zoteroVersion 9 filters and reports the
// uploaded version; 10 uses the client version that every local save raises.
type sinceDesktop struct {
	mu            sync.Mutex
	zoteroVersion string // sent as X-Zotero-Version unless empty
	client        bool   // filter by client version, as Zotero 10
	noVersion     bool   // omit Last-Modified-Version
	library       int
	clientLibrary int
	clock         int
	objects       map[string]map[string]*desktopObject // listing -> key
	requests      []string
}

func newSinceDesktop(t *testing.T, zoteroVersion string, client bool) *sinceDesktop {
	t.Helper()
	d := &sinceDesktop{zoteroVersion: zoteroVersion, client: client, library: 50, clientLibrary: 50,
		objects: map[string]map[string]*desktopObject{"items": {}, "collections": {}, "searches": {}}}
	withDefaultTransport(t, authConfigRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "localhost:23119" {
			return nil, fmt.Errorf("unexpected request to %s", r.URL.Host)
		}
		w := httptest.NewRecorder()
		d.ServeHTTP(w, r)
		return w.Result(), nil
	}))
	return d
}

// save edits or creates an object locally: Zotero 9 leaves the uploaded
// version alone, and a new object has none.
func (d *sinceDesktop) save(listing, key, title string) *desktopObject {
	d.clock++
	d.clientLibrary++
	o := d.objects[listing][key]
	if o == nil {
		o = &desktopObject{added: d.clock}
		d.objects[listing][key] = o
	}
	o.title, o.modified, o.clientVersion = title, d.clock, d.clientLibrary
	return o
}

// upload gives every object the library version, as a Zotero sync does.
func (d *sinceDesktop) upload(version int) {
	d.library = version
	for _, objects := range d.objects {
		for _, o := range objects {
			o.version = version
		}
	}
}

func (d *sinceDesktop) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/api/users/0/")
	q := r.URL.Query()
	d.requests = append(d.requests, path+"?"+r.URL.RawQuery)
	if d.zoteroVersion != "" {
		w.Header().Set("X-Zotero-Version", d.zoteroVersion)
	}
	listing, sub, _ := strings.Cut(path, "/")
	objects, ok := d.objects[listing]
	if !ok || sub != "" && sub != "trash" {
		http.Error(w, "No endpoint found", http.StatusNotFound)
		return
	}
	version := func(o *desktopObject) int {
		if d.client {
			return o.clientVersion
		}
		return o.version
	}
	since, _ := strconv.Atoi(q.Get("since"))
	var keys []string
	for key, o := range objects {
		if wanted := q.Get("itemKey"); wanted != "" && !slices.Contains(strings.Split(wanted, ","), key) {
			continue
		}
		if q.Get("includeTrashed") != "1" && o.trashed != (sub == "trash") {
			continue
		}
		if since == 0 || version(o) > since {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b string) int {
		if q.Get("sort") == "dateAdded" && q.Get("direction") == "asc" {
			return objects[a].added - objects[b].added
		}
		return objects[b].modified - objects[a].modified
	})
	w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
	if !d.noVersion {
		library := d.library
		if d.client {
			library = d.clientLibrary
		}
		w.Header().Set("Last-Modified-Version", strconv.Itoa(library))
	}
	start, _ := strconv.Atoi(q.Get("start"))
	keys = keys[min(start, len(keys)):]
	if limit, err := strconv.Atoi(q.Get("limit")); err == nil {
		keys = keys[:min(limit, len(keys))]
	}
	switch q.Get("format") {
	case "keys":
		_, _ = fmt.Fprint(w, strings.Join(keys, "\n"))
	case "versions":
		versions := map[string]int{}
		for _, key := range keys {
			versions[key] = version(objects[key])
		}
		_ = json.NewEncoder(w).Encode(versions)
	default:
		rows := []any{}
		for _, key := range keys {
			o := objects[key]
			data := map[string]any{"key": key, "version": version(o), "title": o.title}
			if listing == "items" {
				data["itemType"] = "book"
			}
			if o.trashed {
				data["deleted"] = 1
			}
			rows = append(rows, map[string]any{"key": key, "version": version(o), "data": data})
		}
		_ = json.NewEncoder(w).Encode(rows)
	}
}

// sent returns the recorded listing requests of path and clears the record.
func (d *sinceDesktop) sent() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.requests
	d.requests = nil
	return out
}

func filteredRequests(requests []string) (n int) {
	for _, r := range requests {
		if strings.Contains(r, "since=") {
			n++
		}
	}
	return n
}

const sinceResources = "items,collections,searches"

func syncSinceDesktop(t *testing.T, dbPath string, args ...string) syncChangeSummary {
	t.Helper()
	_, summary, err := runDeletedFeedSyncSummary(t, oldDesktopBase, dbPath, append([]string{"--resources", sinceResources}, args...)...)
	if err != nil {
		t.Fatalf("sync %v: %v", args, err)
	}
	return summary
}

// mirrorTitle returns the stored title, or "" when the row is absent.
func mirrorTitle(t *testing.T, dbPath, resource, key string) string {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	raw, err := db.GetContext(context.Background(), resource, key)
	if err != nil {
		return ""
	}
	var obj struct {
		Data struct{ Title string }
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	return obj.Data.Title
}

func TestSyncReadsLocalChangesFromOldDesktop(t *testing.T) {
	for _, tc := range []struct {
		name, version string
		noVersion     bool
	}{
		{name: "zotero 7", version: "7.0.32"},
		{name: "zotero 7 without a library version", version: "7.0.32", noVersion: true},
		{name: "zotero 9", version: "9.0.5"},
		{name: "unnamed version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newSinceDesktop(t, tc.version, false)
			d.noVersion = tc.noVersion
			for i := range 230 { // three pages
				d.save("items", checkpointKey(i), "old")
			}
			d.save("collections", "CCCCCCC2", "old")
			d.save("searches", "SSSSSSS2", "old")
			d.objects["items"][checkpointKey(3)].trashed = true
			d.upload(50)
			dbPath := filepath.Join(t.TempDir(), "data.db")
			syncSinceDesktop(t, dbPath)

			d.save("items", checkpointKey(0), "edited")
			d.save("items", checkpointKey(500), "new")
			d.save("items", checkpointKey(1), "trashed").trashed = true
			d.save("items", checkpointKey(3), "restored").trashed = false
			d.save("collections", "CCCCCCC2", "edited")
			d.save("collections", "CCCCCCC3", "new")
			d.save("searches", "SSSSSSS2", "edited")
			d.sent()
			changes := syncSinceDesktop(t, dbPath)
			if n := filteredRequests(d.sent()); n != 0 {
				t.Errorf("sent %d filtered requests, want none", n)
			}
			for _, want := range []struct{ resource, key, title string }{
				{"items", checkpointKey(0), "edited"},
				{"items", checkpointKey(500), "new"},
				{"items", checkpointKey(1), ""},
				{"items-trash", checkpointKey(1), "trashed"},
				{"items", checkpointKey(3), "restored"},
				{"items-trash", checkpointKey(3), ""},
				{"items", checkpointKey(200), "old"},
				{"collections", "CCCCCCC2", "edited"},
				{"collections", "CCCCCCC3", "new"},
				{"searches", "SSSSSSS2", "edited"},
			} {
				if got := mirrorTitle(t, dbPath, want.resource, want.key); got != want.title {
					t.Errorf("%s/%s = %q, want %q", want.resource, want.key, got, want.title)
				}
			}
			if changes.Upserted == 0 || !changes.Complete {
				t.Errorf("change summary = %+v, want changes and complete", changes)
			}

			// Reading everything again is not a change, so watch
			// --workflow-on-change stays quiet.
			if quiet := syncSinceDesktop(t, dbPath); quiet != (syncChangeSummary{Complete: true}) {
				t.Errorf("quiet sync reported %+v, want no change", quiet)
			}

			// A restored library lists lower versions, which must still win.
			d.save("items", checkpointKey(0), "from backup")
			d.upload(20)
			syncSinceDesktop(t, dbPath)
			if got := mirrorTitle(t, dbPath, "items", checkpointKey(0)); got != "from backup" {
				t.Errorf("after a restore the title is %q, want the desktop's", got)
			}
		})
	}
}

func TestSyncKeepsSinceFilterOnNewDesktop(t *testing.T) {
	d := newSinceDesktop(t, "10.0.3", true)
	d.save("items", "ITEMAAA2", "old")
	d.save("items", "ITEMAAA3", "old")
	dbPath := filepath.Join(t.TempDir(), "data.db")
	syncSinceDesktop(t, dbPath)
	d.save("items", "ITEMAAA2", "edited")
	d.sent()
	syncSinceDesktop(t, dbPath)
	requests := d.sent()
	if !slices.ContainsFunc(requests, func(r string) bool {
		return strings.HasPrefix(r, "items?") && strings.Contains(r, "since=52")
	}) {
		t.Errorf("requests = %v, want a filtered items listing", requests)
	}
	if got := mirrorTitle(t, dbPath, "items", "ITEMAAA2"); got != "edited" {
		t.Errorf("title = %q, want edited", got)
	}
}

// The two explicit narrowings keep their filter on an old desktop.
func TestSyncExplicitNarrowingKeepsFilterOnOldDesktop(t *testing.T) {
	for _, args := range [][]string{{"--since-version", "40"}, {"--latest-only"}} {
		d := newSinceDesktop(t, "9.0.5", false)
		d.save("items", "ITEMAAA2", "old")
		d.upload(50)
		dbPath := filepath.Join(t.TempDir(), "data.db")
		syncSinceDesktop(t, dbPath)
		d.sent()
		syncSinceDesktop(t, dbPath, args...)
		if n := filteredRequests(d.sent()); n == 0 {
			t.Errorf("%v sent no filtered request", args)
		}
	}
}

// A page-capped pass resumes and reaches the end over several runs.
func TestSyncCappedPassResumesOnOldDesktop(t *testing.T) {
	d := newSinceDesktop(t, "9.0.5", false)
	for i := range 230 {
		d.save("items", checkpointKey(i), "old")
	}
	d.upload(50)
	dbPath := filepath.Join(t.TempDir(), "data.db")
	syncSinceDesktop(t, dbPath)
	d.save("items", checkpointKey(229), "edited")
	var err error
	for run := 1; run <= 3; run++ {
		_, _, err = runDeletedFeedSyncSummary(t, oldDesktopBase, dbPath, "--resources", "items", "--max-pages", "1")
		if want := run < 3; (ExitCode(err) == 13) != want {
			t.Fatalf("run %d: err = %v, want incomplete=%v", run, err, want)
		}
	}
	if got := mirrorTitle(t, dbPath, "items", checkpointKey(229)); err != nil || got != "edited" {
		t.Errorf("title = %q, err = %v; want edited", got, err)
	}
}

// The default page cap must not stop a large library on every run.
func TestSyncDefaultPageCapSparesOldDesktop(t *testing.T) {
	d := newSinceDesktop(t, "9.0.5", false)
	for i := range 10_000 {
		d.save("searches", checkpointKey(i), "old")
	}
	d.save("searches", "NNNNAAAA", "new")
	d.upload(50)
	dbPath := filepath.Join(t.TempDir(), "data.db")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.SaveLibraryVersion("searches", oldDesktopBase, 50), db.Close()); err != nil {
		t.Fatal(err)
	}
	if _, err := runDeletedFeedSync(t, oldDesktopBase, dbPath, "--resources", "searches", "--max-pages", "2"); ExitCode(err) != 13 {
		t.Errorf("explicit cap: err = %v, want exit 13", err)
	}
	if _, err := runDeletedFeedSync(t, oldDesktopBase, dbPath, "--resources", "searches"); err != nil {
		t.Errorf("default cap: %v", err)
	}
}

func TestDesktopSinceSeesLocalChanges(t *testing.T) {
	for version, want := range map[string]bool{
		"": false, "x": false, "7.0.32": false, "9.0.5": false,
		"10.0.3": true, "10.0-beta.7+abc": true, "11.1": true,
	} {
		if got := desktopSinceSeesLocalChanges(version); got != want {
			t.Errorf("%q = %v, want %v", version, got, want)
		}
	}
}

func TestTailReportsLocalChangesFromOldDesktop(t *testing.T) {
	d := newSinceDesktop(t, "9.0.5", false)
	for i := range 150 {
		d.save("items", checkpointKey(i), "old")
	}
	d.upload(50)
	db := tailTestStore(t)
	c := tailWindowClient(oldDesktopBase)
	fail := false
	poll := func() ([]string, error) {
		t.Helper()
		var buf bytes.Buffer
		sink := DeliverSink{Scheme: "stdout"}
		if fail {
			sink = DeliverSink{Scheme: "file", Target: t.TempDir()} // a directory
		}
		_, err := emitChangesWithHook(context.Background(), c, db, "items", "/items", sink, &buf, nil)
		var keys []string
		for _, ev := range ndjsonEvents(t, buf.String()) {
			keys = append(keys, fmt.Sprint(ev["event"], " ", ev["key"]))
		}
		slices.Sort(keys)
		return keys, err
	}
	expect := func(step string, want ...string) {
		t.Helper()
		got, err := poll()
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: events = %v, want %v", step, got, want)
		}
	}
	if got, err := poll(); err != nil || len(got) != 150 {
		t.Fatalf("baseline = %d events, err %v; want 150", len(got), err)
	}
	expect("quiet")
	d.save("items", checkpointKey(0), "edited")
	d.save("items", checkpointKey(500), "new")
	fail = true
	if _, err := poll(); err == nil {
		t.Fatal("delivery to a directory succeeded")
	}
	fail = false
	want := []string{"upsert " + checkpointKey(0), "upsert " + checkpointKey(500)}
	expect("redelivery after a failed sink", want...)
	expect("quiet after the change")

	// A cursor stored before this record existed falls back to versions and
	// does not repeat the library.
	path, err := tailLocalSeenPath(context.Background(), db, "items", oldDesktopBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	expect("first poll without a record", "upsert "+checkpointKey(500))
	d.save("items", checkpointKey(7), "edited")
	expect("next poll", "upsert "+checkpointKey(7))

	// A restored library starts again from the current records, once.
	d.upload(20)
	if got, err := poll(); err != nil || len(got) != 151 {
		t.Fatalf("after a restore = %d events, err %v; want all 151", len(got), err)
	}
	expect("quiet after the restore")

	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := poll(); err == nil || !strings.Contains(err.Error(), "delete it") {
		t.Errorf("damaged record: err = %v, want a remedy", err)
	}
}

func TestTailKeepsSinceFilterOnNewDesktop(t *testing.T) {
	d := newSinceDesktop(t, "10.0.3", true)
	d.save("items", "ITEMAAA2", "old")
	db := tailTestStore(t)
	c := tailWindowClient(oldDesktopBase)
	for range 2 {
		d.sent()
		if _, err := emitChangesWithHook(context.Background(), c, db, "items", "/items", DeliverSink{Scheme: "stdout"}, &bytes.Buffer{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if filteredRequests(d.sent()) == 0 {
		t.Error("the second poll sent no since filter")
	}
}
