// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"zotio/internal/mutation"
	"zotio/internal/store"
)

// These tests run generated orders of library changes, local writes and syncs
// against a small reference library, orderLibrary. After every sync that
// reports success the mirror must be exactly what the reference predicts; after
// a sync that was stopped it may lag, but it must not invent a row, lose an
// edit or bring back a purged item, and the next sync must repair it.
//
// The seeds are fixed, so an order always replays. A failure prints its order.

// orderRounds is the number of generated syncs per order.
const orderRounds = 6

// orderPlaneKind is one read plane sync distinguishes.
type orderPlaneKind struct {
	name string
	// desktop is the local API: no deletion feed, and a restored backup lowers
	// its library version. zotero is the version it reports, "" for none.
	desktop bool
	zotero  string
}

// orderObject is one item of the reference library.
type orderObject struct {
	title   string
	trashed bool
	version int
}

func (o orderObject) list() string {
	if o.trashed {
		return "items-trash"
	}
	return "items"
}

// orderEdit is a local title edit the plane has not confirmed. behind holds the
// titles a plane that lags the edit can still show.
type orderEdit struct {
	title  string
	behind map[string]bool
}

// settledBy reports whether a plane showing title has caught up with the edit,
// or was changed by somebody else after it.
func (e orderEdit) settledBy(title string) bool {
	return title == e.title || !e.behind[title]
}

// orderRow is one mirrored row. body is its JSON without versions; version is 0
// for a row that a local write left without one.
type orderRow struct {
	version int
	body    string
}

const orderItem = "AAAA2345"

// orderMirror is what the mirror stores about items. Rows and deletion markers
// are keyed by "resource/KEY", edits by item key.
type orderMirror struct {
	rows     map[string]orderRow
	index    map[string]bool   // rows of the search index
	edits    map[string]string // stored change list per edited item
	purged   map[string]bool
	versions map[string]int
	restored int // the restored-library record; 0 when nothing is owed
}

// orderLibrary is the reference: the items the plane serves, and the local
// edits still waiting for it.
type orderLibrary struct {
	version int
	step    int
	objects map[string]orderObject
	erased  map[string]int
	backup  map[string]orderObject
	edits   map[string]orderEdit
}

const orderBackupVersion = 10

func newOrderLibrary() *orderLibrary {
	backup := map[string]orderObject{
		"AAAA2345": {title: "one", version: 4},
		"BBBB2345": {title: "two", version: 6},
		"CCCC2345": {title: "one", version: 8, trashed: true},
	}
	// Since the backup, one item was edited, one moved to the trash, one came
	// back from it and one was added.
	return &orderLibrary{
		version: 500, step: 100, backup: backup,
		objects: map[string]orderObject{
			"AAAA2345": {title: "three", version: 200},
			"BBBB2345": {title: "two", version: 300, trashed: true},
			"CCCC2345": {title: "one", version: 400},
			"DDDD2345": {title: "one", version: 500},
		},
		erased: map[string]int{},
		edits:  map[string]orderEdit{},
	}
}

func (l *orderLibrary) bump() int {
	l.version += l.step
	return l.version
}

func (l *orderLibrary) put(key string, change func(o *orderObject)) {
	o := l.objects[key]
	change(&o)
	o.version = l.bump()
	l.objects[key] = o
}

func (l *orderLibrary) erase(key string) {
	delete(l.objects, key)
	l.erased[key] = l.bump()
}

// restore puts the backup back. A desktop then serves its old versions. The Web
// API never goes backwards: it writes every difference as a new change.
func (l *orderLibrary) restore(desktop bool) {
	if desktop {
		l.objects = maps.Clone(l.backup)
		l.version = orderBackupVersion
		// Smaller steps keep the library below every version it had before.
		// One that passes them unseen needs sync --full (ADR 0013).
		l.step /= 10
		return
	}
	version := l.bump()
	for key := range l.objects {
		if _, ok := l.backup[key]; !ok {
			delete(l.objects, key)
			l.erased[key] = version
		}
	}
	for key, old := range l.backup {
		if now, ok := l.objects[key]; !ok || now.title != old.title || now.trashed != old.trashed {
			old.version = version
			l.objects[key] = old
		}
	}
}

func (o orderObject) raw(key string) deletedFeedObject {
	fields := fmt.Sprintf(`"itemType":"book","title":%q`, o.title)
	if o.trashed {
		fields += `,"deleted":1`
	}
	return deletedFeedItem(key, o.version, fields)
}

// serve publishes the library on the fake plane.
func (l *orderLibrary) serve(f *deletedFeedFake) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.version = l.version
	lists := map[string][]deletedFeedObject{"items": nil, "items/trash": nil, "searches": nil}
	for _, key := range slices.Sorted(maps.Keys(l.objects)) {
		o := l.objects[key]
		path := map[bool]string{false: "items", true: "items/trash"}[o.trashed]
		lists[path] = append(lists[path], o.raw(key))
	}
	f.lists = lists
	f.deleted = map[string]map[string]int{"items": maps.Clone(l.erased)}
}

func newOrderRow(t *testing.T, raw string) orderRow {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		t.Fatalf("mirrored row %s: %v", raw, err)
	}
	version, _ := obj["version"].(float64)
	delete(obj, "version")
	if data, ok := obj["data"].(map[string]any); ok {
		delete(data, "version")
	}
	body, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	return orderRow{version: int(version), body: string(body)}
}

func readOrderMirror(t *testing.T, db *store.Store) orderMirror {
	t.Helper()
	m := orderMirror{rows: map[string]orderRow{}, index: map[string]bool{}, edits: map[string]string{}, purged: map[string]bool{}, versions: map[string]int{}}
	scan := func(query string, each func(resource, key, text string)) {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var resource, key, text string
			if err := rows.Scan(&resource, &key, &text); err != nil {
				t.Fatal(err)
			}
			each(resource, key, text)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	scan(`SELECT resource_type, id, data FROM resources WHERE resource_type IN ('items', 'items-trash')`, func(resource, key, raw string) {
		m.rows[resource+"/"+key] = newOrderRow(t, raw)
	})
	scan(`SELECT resource_type, id, '' FROM resources_fts WHERE resource_type IN ('items', 'items-trash')`, func(resource, key, _ string) {
		m.index[resource+"/"+key] = true
	})
	for _, resource := range []string{"items", "items-trash"} {
		pending, err := db.PendingWrites(resource)
		if err != nil {
			t.Fatal(err)
		}
		for key, mark := range pending {
			switch {
			case mark.Deleted:
				m.purged[resource+"/"+key] = true
			case resource == "items":
				m.edits[key] = string(mark.Changes)
			default:
				t.Fatalf("edit marker of %s/%s: local edits are recorded under items", resource, key)
			}
		}
		m.versions[resource] = deletedFeedVersion(t, db, resource)
	}
	m.restored = deletedFeedVersion(t, db, store.ItemsRestoredResource)
	return m
}

func (m orderMirror) hidden(key string) bool {
	return m.purged["items/"+key] || m.purged["items-trash/"+key]
}

// orderStop interrupts one sync. The zero value lets it run.
type orderStop struct {
	failList string // the listing that fails for the whole run
	at       int    // the request that is stopped, counted from 1
	cancel   bool   // stop the whole run there, instead of failing one request
}

// orderPlane serves the fake library and stops the request it is told to.
type orderPlane struct {
	fake   *deletedFeedFake
	zotero string

	mu       sync.Mutex
	failList string
	seen     int
	at       int
	cancel   context.CancelFunc
	hit      bool
}

func (p *orderPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.seen++
	stop, cancel := p.seen == p.at, p.cancel
	if p.failList != "" && strings.HasSuffix(r.URL.Path, "/"+p.failList) {
		stop = true
	}
	p.hit = p.hit || stop
	p.mu.Unlock()
	if stop && cancel != nil {
		cancel()
		panic(http.ErrAbortHandler)
	}
	if stop {
		// The client does not repeat a request answered with 501.
		http.Error(w, "stopped", http.StatusNotImplemented)
		return
	}
	if p.zotero != "" {
		w.Header().Set("X-Zotero-Version", p.zotero)
	}
	p.fake.ServeHTTP(w, r)
}

type orderResult struct {
	events  []map[string]any
	changes syncChangeSummary
	stopped bool
	err     error
}

// orderRun is one generated order.
type orderRun struct {
	t     *testing.T
	kind  orderPlaneKind
	rng   *rand.Rand
	lib   *orderLibrary
	plane *orderPlane
	base  string
	path  string
	db    *store.Store
	log   []string
	// fullStopped is set from a stopped --full run to the next whole one. Until
	// then an edit of an erased item can wait although its row is gone, because
	// only a run that has both listings settles it (ADR 0013).
	fullStopped bool
	// reloadOwed is set from a stopped --full run to the next complete one,
	// which reads unchanged rows again to give them back their versions.
	reloadOwed bool
	// restoreStopped is set while a stopped run owes the repair of a restored
	// library. Unlike a stopped --full, the next ordinary sync must finish that.
	restoreStopped bool
	// stoppedAt holds the library versions of the runs stopped since the last
	// complete one. The next pass keeps the version its unfinished predecessor
	// started at, and the one after it reads the rest.
	stoppedAt map[int]bool
	writes    int
	covered   map[string]int
}

func (r *orderRun) note(format string, args ...any) {
	r.log = append(r.log, fmt.Sprintf(format, args...))
}

func (r *orderRun) failf(format string, args ...any) {
	r.t.Helper()
	r.t.Fatalf("%s\norder:\n  %s", fmt.Sprintf(format, args...), strings.Join(r.log, "\n  "))
}

func (r *orderRun) sync(stop orderStop, args ...string) orderResult {
	r.t.Helper()
	r.lib.serve(r.plane.fake)
	ctx, cancel := context.WithCancel(r.t.Context())
	defer cancel()
	r.plane.mu.Lock()
	r.plane.failList = stop.failList
	r.plane.seen, r.plane.at, r.plane.hit, r.plane.cancel = 0, stop.at, false, nil
	if stop.cancel {
		r.plane.cancel = cancel
	}
	r.plane.mu.Unlock()

	var res orderResult
	var out bytes.Buffer
	cmd := newSyncCmdWithSummary(&rootFlags{configPath: testConfigFile(r.t, r.base), timeout: 30 * time.Second}, &res.changes)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(append([]string{"--db", r.path, "--resources", "items"}, args...))
	res.err = cmd.ExecuteContext(ctx)
	for line := range strings.Lines(out.String()) {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			r.failf("sync event %q: %v", line, err)
		}
		res.events = append(res.events, ev)
	}
	r.plane.mu.Lock()
	res.stopped = r.plane.hit
	r.plane.mu.Unlock()
	return res
}

// reportedDeletions lists the items whose dropped edit the run reported.
func (res orderResult) reportedDeletions() []string {
	keys := []string{}
	for _, ev := range res.events {
		if ev["reason"] == "deleted_upstream" {
			keys = append(keys, fmt.Sprint(ev["resource"], "/", ev["key"]))
		}
	}
	slices.Sort(keys)
	return keys
}

// editedRow is o as the mirror holds it with a waiting local title.
func (r *orderRun) editedRow(key string, o orderObject, title string) orderRow {
	o.title = title
	return newOrderRow(r.t, o.raw(key).raw)
}

// regressed reports whether the next sync finds a restored desktop library.
func (r *orderRun) regressed(before orderMirror) bool {
	return r.kind.desktop && (before.restored > 0 || r.lib.version < max(before.versions["items"], before.versions["items-trash"]))
}

// erasureShown reports whether an ordinary sync can prove that key is erased:
// from the deletion feed, which covers what followed the lower checkpoint, or
// on the desktop from a trash row that the trash no longer lists.
func (r *orderRun) erasureShown(before orderMirror, key string) bool {
	if r.kind.desktop {
		return before.rows["items-trash/"+key].body != ""
	}
	return r.lib.erased[key] > min(before.versions["items"], before.versions["items-trash"])
}

// refetched reports whether a sync reads the live item key again. Rows it does
// not read keep what the last local write left of them, without a version.
func (r *orderRun) refetched(before orderMirror, key string, whole bool) bool {
	return whole || r.kind.zotero == "9.0" || r.lib.objects[key].version > before.versions["items"] ||
		r.kind.desktop && before.rows["items-trash/"+key].body != ""
}

// checkComplete compares the mirror with the reference after a sync that
// reported success. before is the mirror that the sync started from.
func (r *orderRun) checkComplete(before orderMirror, res orderResult, full bool) {
	r.t.Helper()
	after := readOrderMirror(r.t, r.db)
	// Both listings are read whole on request, and after a desktop library
	// went back to an older version.
	regressed := r.regressed(before)
	whole := full || regressed
	if r.restoreStopped && !full {
		r.covered["restored library recovered by an ordinary sync"]++
		if !regressed {
			r.failf("a stopped sync of a restored library left no record of it")
		}
	}
	if r.fullStopped && !whole {
		r.covered["ordinary sync after a stopped full one"]++
	}
	defer func() {
		r.restoreStopped, r.reloadOwed, r.fullStopped = false, false, r.fullStopped && !whole
	}()

	keys := map[string]bool{}
	for _, name := range slices.Concat(slices.Collect(maps.Keys(before.rows)), slices.Collect(maps.Keys(before.purged))) {
		_, key, _ := strings.Cut(name, "/")
		keys[key] = true
	}
	for key := range r.lib.objects {
		keys[key] = true
	}
	for key := range r.lib.edits {
		keys[key] = true
	}

	rows := map[string]orderRow{}
	purged := map[string]bool{}
	reported := []string{}
	for key := range keys {
		o, exists := r.lib.objects[key]
		edit, waiting := r.lib.edits[key]
		// Only a whole sync can see that neither listing has a purged item. Both
		// of its markers hold until then, and both go with that sync.
		if before.hidden(key) && (exists || !whole) {
			purged["items/"+key], purged["items-trash/"+key] = true, true
		}
		switch {
		case exists && before.hidden(key):
			// zotio deleted it for good; the plane has not caught up.
			r.covered["purged item still listed"]++
		case exists:
			row := newOrderRow(r.t, o.raw(key).raw)
			if waiting && edit.settledBy(o.title) {
				delete(r.lib.edits, key)
				r.covered["edit settled"]++
			} else if waiting && o.trashed {
				// The trash shows the plane's copy; the edit waits.
				r.covered["edit of a trashed item kept"]++
			} else if waiting {
				row = r.editedRow(key, o, edit.title)
				held, ok := before.rows["items/"+key]
				if ok && held.version == 0 && !r.refetched(before, key, whole) &&
					// A failed version probe makes a desktop pass read it all, and
					// a stopped --full makes the next pass do so.
					(!res.stopped && !r.reloadOwed || after.rows["items/"+key].version == 0) {
					row.version = 0
				}
				r.covered["edit replayed"]++
			}
			rows[o.list()+"/"+key] = row
		case whole || r.erasureShown(before, key):
			if waiting {
				delete(r.lib.edits, key)
				reported = append(reported, "items/"+key)
				r.covered["edit of a deleted item reported"]++
			}
		default:
			// The desktop never says that a live item was erased, so it stays
			// until a whole sync.
			row, held := before.rows["items/"+key]
			if held && r.kind.desktop {
				rows["items/"+key] = row
				r.covered["erased live item kept"]++
			}
			if waiting && !held {
				r.covered["edit without a row waits for a full sync"]++
				if !r.fullStopped {
					r.failf("the edit of erased %s waits, but no full sync was stopped", key)
				}
			}
		}
	}
	slices.Sort(reported)

	if !maps.Equal(after.rows, rows) {
		r.failf("mirror = %v\nwant     %v", after.rows, rows)
	}
	for name := range rows {
		if !after.index[name] {
			r.failf("%s is not in the search index", name)
		}
	}
	if len(after.index) != len(rows) {
		r.failf("search index = %v, want the rows %v", after.index, rows)
	}
	if !maps.Equal(after.purged, purged) {
		r.failf("deletion markers = %v, want %v", after.purged, purged)
	}
	for key := range r.lib.edits {
		if after.edits[key] == "" || after.edits[key] != before.edits[key] {
			r.failf("waiting edit of %s = %q, want %q", key, after.edits[key], before.edits[key])
		}
	}
	if len(after.edits) != len(r.lib.edits) {
		r.failf("waiting edits = %v, want those of %v", after.edits, r.lib.edits)
	}
	if got := res.reportedDeletions(); !slices.Equal(got, reported) {
		r.failf("reported deletions = %v, want %v", got, reported)
	}
	summary := deletedFeedSummary(r.t, res.events)
	if got := summary["pending_writes"]; got != float64(len(r.lib.edits)+len(purged)) {
		r.failf("pending_writes = %v, want %d edits and %d deletions", got, len(r.lib.edits), len(purged))
	}
	if got := summary["deleted_upstream"].([]any); len(got) != len(reported) {
		r.failf("deleted_upstream = %v, want %v", got, reported)
	}
	for resource, version := range after.versions {
		if version != r.lib.version && (whole || version < before.versions[resource] || !r.stoppedAt[version]) {
			r.failf("%s checkpoint = %d, want %d", resource, version, r.lib.version)
		}
	}
	clear(r.stoppedAt)
	if after.restored != 0 {
		r.failf("restored-library record = %d after a complete sync, want 0", after.restored)
	}
	if regressed {
		r.covered["older library noticed"]++
	}
}

// checkStopped checks what a sync that did not finish must leave intact.
func (r *orderRun) checkStopped(before orderMirror, res orderResult, stop orderStop, full bool) {
	r.t.Helper()
	after := readOrderMirror(r.t, r.db)
	for name, row := range after.rows {
		list, key, _ := strings.Cut(name, "/")
		if before.hidden(key) {
			r.failf("%s came back although zotio deleted it", name)
		}
		o, exists := r.lib.objects[key]
		known := row.body == before.rows[name].body
		if exists && o.list() == list {
			known = known || row.body == newOrderRow(r.t, o.raw(key).raw).body
			if edit, ok := r.lib.edits[key]; ok {
				known = known || row.body == r.editedRow(key, o, edit.title).body
			}
		}
		if !known {
			r.failf("%s = %s is neither the previous row nor the plane's", name, row.body)
		}
	}
	reported := []string{}
	for key, edit := range r.lib.edits {
		o, exists := r.lib.objects[key]
		if after.edits[key] != "" {
			if after.edits[key] != before.edits[key] {
				r.failf("waiting edit of %s = %s, want %s", key, after.edits[key], before.edits[key])
			}
			// The edit must stay visible, not only recorded. A local copy in the
			// trash hides the live row until its removal is confirmed.
			edited := r.editedRow(key, orderObject{}, edit.title).body
			if exists && !o.trashed && before.rows["items/"+key].body == edited && before.rows["items-trash/"+key].body == "" &&
				after.rows["items/"+key].body != edited {
				r.failf("the stopped sync hid the edit of live %s: %v", key, after.rows)
			}
			continue
		}
		if exists && !edit.settledBy(o.title) {
			r.failf("the stopped sync lost the edit of %s; the plane still shows %q", key, o.title)
		}
		if !exists {
			// A whole run decides from both listings. It returns an error if it
			// lacks one of them.
			whole := full || r.regressed(before)
			if (!whole || res.err != nil) && (full || !r.erasureShown(before, key)) {
				r.failf("the stopped sync dropped the edit of %s without proof that it was erased", key)
			}
			reported = append(reported, "items/"+key)
			r.covered["edit of a deleted item reported by a stopped sync"]++
		}
		delete(r.lib.edits, key)
	}
	slices.Sort(reported)
	if got := res.reportedDeletions(); !slices.Equal(got, reported) {
		r.failf("reported deletions = %v, want %v", got, reported)
	}
	settled := (full || r.regressed(before)) && res.err == nil // it read both listings
	for name := range before.purged {
		_, key, _ := strings.Cut(name, "/")
		if _, exists := r.lib.objects[key]; !after.purged[name] && (exists || !settled) {
			r.failf("the stopped sync dropped deletion marker %s without proof that the plane dropped the item", name)
		}
	}
	if stop.failList != "" {
		resource := map[string]string{"items": "items", "items/trash": "items-trash"}[stop.failList]
		if after.versions[resource] != before.versions[resource] {
			r.failf("%s checkpoint moved from %d to %d although its listing failed", resource, before.versions[resource], after.versions[resource])
		}
	}
	if before.restored > 0 && after.restored == 0 && res.err != nil {
		r.failf("the stopped sync forgot that the library was restored")
	}
}

// syncAndCheck runs one sync and holds it to its own report: only a run that
// claims to be complete must have a complete mirror.
func (r *orderRun) syncAndCheck(stop orderStop, full bool) {
	r.t.Helper()
	args := []string{}
	if full {
		args = append(args, "--full")
	}
	// A stopped request must be the same one on every run of the seed.
	if stop != (orderStop{}) || r.rng.IntN(2) == 0 {
		args = append(args, "--concurrency", "1")
	}
	before := readOrderMirror(r.t, r.db)
	r.note("sync %v %+v at version %d", args, stop, r.lib.version)
	res := r.sync(stop, args...)
	r.note("  = error %v, complete %t, stopped %t", res.err, res.changes.Complete, res.stopped)
	switch {
	case stop.failList != "":
		if code := ExitCode(res.err); code != 13 {
			r.failf("sync with a failing %s listing: exit %d (%v), want 13", stop.failList, code, res.err)
		}
		r.covered["listing failed"]++
	case !res.stopped:
		if res.err != nil || !res.changes.Complete {
			r.failf("uninterrupted sync: %v (complete %t)", res.err, res.changes.Complete)
		}
	case stop.cancel:
		if !errors.Is(res.err, context.Canceled) {
			r.failf("cancelled sync: %v, want a cancellation", res.err)
		}
		r.covered["sync cancelled"]++
	default:
		r.covered["request failed"]++
	}
	if res.err == nil && res.changes.Complete {
		r.checkComplete(before, res, full)
		return
	}
	r.checkStopped(before, res, stop, full)
	r.stoppedAt[r.lib.version] = true
	r.fullStopped = r.fullStopped || full
	r.reloadOwed = r.reloadOwed || full
	r.restoreStopped = deletedFeedVersion(r.t, r.db, store.ItemsRestoredResource) > 0
}

// event applies one random change, drawing again until one is possible.
func (r *orderRun) event() {
	r.t.Helper()
	for {
		mirror := readOrderMirror(r.t, r.db)
		keys := slices.Sorted(maps.Keys(r.lib.objects))
		restorable := !r.kind.desktop || r.lib.step >= 10 // versions are left below the earlier ones
		choice := r.rng.IntN(12)
		if len(keys) == 0 {
			if !restorable {
				return
			}
			choice = 11
		}
		key := ""
		if len(keys) > 0 {
			key = keys[r.rng.IntN(len(keys))]
		}
		live := mirror.rows["items/"+key].body != ""
		edit, waiting := r.lib.edits[key]
		switch choice {
		case 0:
			title := []string{"one", "two", "three"}[r.rng.IntN(3)]
			r.lib.put(key, func(o *orderObject) { o.title = title })
			r.note("plane: %s gets title %q", key, title)
		case 1, 2:
			r.lib.put(key, func(o *orderObject) { o.trashed = !o.trashed })
			r.note("plane: %s moves to %s", key, r.lib.objects[key].list())
		case 3, 4:
			r.lib.erase(key)
			r.note("plane: %s is erased", key)
		case 5:
			if !waiting {
				continue
			}
			r.lib.put(key, func(o *orderObject) { o.title = edit.title })
			r.note("plane: %s receives the local title", key)
		case 6, 7, 8:
			if !live {
				continue
			}
			r.editLocally(key)
		case 9:
			if !live {
				continue
			}
			mirrorTrashedItem(r.db, localQueryStore{r.db}, key)
			r.note("local: %s goes to the trash", key)
			if !r.kind.desktop && !r.lib.objects[key].trashed {
				// The Web API is the plane that applied the move.
				r.lib.put(key, func(o *orderObject) { o.trashed = true })
			}
		case 10:
			if !live && mirror.rows["items-trash/"+key].body == "" {
				continue
			}
			r.purgeLocally(key)
		case 11:
			if !restorable {
				continue
			}
			r.lib.restore(r.kind.desktop)
			r.note("plane: the backup is restored at version %d", r.lib.version)
		}
		return
	}
}

// purgeLocally records a permanent delete that zotero.org confirmed.
func (r *orderRun) purgeLocally(key string) {
	r.t.Helper()
	if err := r.db.ReapMirroredItem(key); err != nil {
		r.t.Fatal(err)
	}
	delete(r.lib.edits, key)
	r.note("local: %s is deleted for good", key)
	if !r.kind.desktop {
		// The Web API is the plane that applied the delete.
		r.lib.erase(key)
		delete(r.lib.backup, key)
	}
}

// editLocally writes a title through the mirror as a mutation command does.
// The edit then waits for the plane, on the Web API too.
func (r *orderRun) editLocally(key string) {
	r.t.Helper()
	raw, err := r.db.Get("items", key)
	if err != nil {
		r.t.Fatal(err)
	}
	var row struct {
		Data struct {
			Title string `json:"title"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		r.t.Fatal(err)
	}
	r.writes++
	title := fmt.Sprintf("local %d", r.writes)
	changes := []mutation.Change{{Field: "title", Add: title}}
	item, ok, err := replayItemChanges(localQueryStore{r.db}, key, changes)
	if err != nil || !ok {
		r.failf("replaying a title on %s: %t, %v", key, ok, err)
	}
	dropStaleItemVersion(item)
	written, err := json.Marshal(item)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := recordMirroredWrite(r.db, key, written, changes, false); err != nil {
		r.t.Fatal(err)
	}
	behind := maps.Clone(r.lib.edits[key].behind)
	if behind == nil {
		behind = map[string]bool{}
	}
	behind[row.Data.Title] = true
	r.lib.edits[key] = orderEdit{title: title, behind: behind}
	r.note("local: %s gets title %q", key, title)
}

func (r *orderRun) randomStop() orderStop {
	switch r.rng.IntN(6) {
	case 0:
		return orderStop{failList: []string{"items", "items/trash"}[r.rng.IntN(2)]}
	case 1:
		return orderStop{at: 1 + r.rng.IntN(9)}
	case 2:
		return orderStop{at: 1 + r.rng.IntN(9), cancel: true}
	}
	return orderStop{}
}

// newOrderRun mirrors the reference library with one complete sync.
func newOrderRun(t *testing.T, kind orderPlaneKind, seed uint64, covered map[string]int) *orderRun {
	t.Helper()
	syncTestWithHumanFriendly(t, false)
	r := &orderRun{t: t, kind: kind, rng: rand.New(rand.NewPCG(seed, 0)), lib: newOrderLibrary(), stoppedAt: map[int]bool{}, covered: covered}
	if kind.desktop {
		r.plane = &orderPlane{fake: newDeletedFeedFake("/api/users/0"), zotero: kind.zotero}
		r.base = restoredSyncBase
		routeLocalAPIToHandler(t, r.plane)
	} else {
		r.plane = &orderPlane{fake: newDeletedFeedFake("/users/42")}
		srv := httptest.NewServer(r.plane)
		t.Cleanup(srv.Close)
		r.base = srv.URL + "/users/42"
	}
	r.path = filepath.Join(t.TempDir(), "sync.db")
	r.db = erasedTestOpen(t, r.path)
	r.syncAndCheck(orderStop{}, false)
	return r
}

func runEventOrder(t *testing.T, kind orderPlaneKind, seed uint64, covered map[string]int) {
	r := newOrderRun(t, kind, seed, covered)
	for range orderRounds {
		for range 1 + r.rng.IntN(3) {
			r.event()
		}
		r.syncAndCheck(r.randomStop(), r.rng.IntN(4) == 0)
	}
	// Whatever was stopped, the next ordinary sync finishes the work, a whole
	// one agrees with the plane, and one more finds nothing to do.
	for _, full := range []bool{false, true, false} {
		r.syncAndCheck(orderStop{}, full)
	}
	before := readOrderMirror(t, r.db)
	res := r.sync(orderStop{})
	if res.err != nil || res.changes != (syncChangeSummary{Complete: true}) {
		r.failf("sync of an unchanged library = %+v, %v; want no change", res.changes, res.err)
	}
	r.checkComplete(before, res, false)
}

var (
	orderWeb       = orderPlaneKind{name: "web"}
	orderDesktop10 = orderPlaneKind{name: "desktop 10", desktop: true, zotero: "10.0"}
	orderDesktop9  = orderPlaneKind{name: "desktop 9", desktop: true, zotero: "9.0"}
)

// The desktop can still move an item that zotio deleted for good. Each listing
// then lacks it at some time, but only both together show that it is gone.
func TestSyncKeepsAPurgedItemOutWhileItMoves(t *testing.T) {
	for _, kind := range []orderPlaneKind{orderDesktop10, orderDesktop9} {
		for _, full := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s full=%t", kind.name, full), func(t *testing.T) {
				r := newOrderRun(t, kind, 0, map[string]int{})
				r.purgeLocally(orderItem)
				r.syncAndCheck(orderStop{}, full)
				for _, trashed := range []bool{true, false} {
					r.lib.put(orderItem, func(o *orderObject) { o.trashed = trashed })
					r.note("plane: %s moves to %s", orderItem, r.lib.objects[orderItem].list())
					r.syncAndCheck(orderStop{}, full)
				}
				r.lib.erase(orderItem)
				r.note("plane: %s is erased", orderItem)
				r.syncAndCheck(orderStop{}, true)
			})
		}
	}
}

// A --full run clears the row versions before it reads. If it stops, the next
// ordinary sync must leave every row with its version again.
func TestSyncAfterAStoppedFullSyncHasEveryVersion(t *testing.T) {
	for _, kind := range []orderPlaneKind{orderWeb, orderDesktop10, orderDesktop9} {
		for _, list := range []string{"items", "items/trash"} {
			t.Run(kind.name+" "+list, func(t *testing.T) {
				r := newOrderRun(t, kind, 0, map[string]int{})
				r.editLocally(orderItem)
				r.syncAndCheck(orderStop{failList: list}, true)
				r.syncAndCheck(orderStop{}, false)
				raw, err := r.db.Get("items", orderItem)
				if err != nil {
					t.Fatal(err)
				}
				requireSyncedVersions(t, raw, r.lib.objects[orderItem].version)
			})
		}
	}
}

// Two runs stop early and look alike, but owe different work. A restored
// library needs no help: the next ordinary sync reads both states whole.
func TestSyncAfterAStoppedRestoreNeedsNoFullSync(t *testing.T) {
	for _, kind := range []orderPlaneKind{orderDesktop10, orderDesktop9} {
		for _, list := range []string{"items", "items/trash"} {
			t.Run(kind.name+" "+list, func(t *testing.T) {
				r := newOrderRun(t, kind, 0, map[string]int{})
				r.lib.restore(true)
				r.note("plane: the backup is restored at version %d", r.lib.version)
				r.syncAndCheck(orderStop{failList: list}, false)
				if !r.restoreStopped {
					r.failf("the stopped sync left no record of the restored library")
				}
				r.syncAndCheck(orderStop{}, false)
			})
		}
	}
}

// After a stopped --full, the desktop cannot tell an ordinary sync that an
// edited item was erased. The edit then waits for the next --full.
func TestSyncEditOfAnErasedItemWaitsAfterAStoppedFullSync(t *testing.T) {
	covered := map[string]int{}
	r := newOrderRun(t, orderDesktop10, 0, covered)
	r.editLocally(orderItem)
	r.lib.erase(orderItem)
	r.note("plane: %s is erased", orderItem)
	r.syncAndCheck(orderStop{failList: "items/trash"}, true)
	r.syncAndCheck(orderStop{}, false)
	if covered["edit without a row waits for a full sync"] != 1 {
		r.failf("the edit did not wait: %v", covered)
	}
	r.syncAndCheck(orderStop{}, true)
	if covered["edit of a deleted item reported"] != 1 {
		r.failf("the edit was not reported: %v", covered)
	}
}

func TestSyncConvergesForGeneratedEventOrders(t *testing.T) {
	// These few were picked from 300 seeds. Together they reach every outcome
	// below, on both kinds of plane.
	seeds := []uint64{3, 10, 27, 39, 56, 180, 284}
	outcomes := []string{
		"edit replayed", "edit settled", "edit of a trashed item kept", "edit of a deleted item reported",
		"listing failed", "request failed", "sync cancelled", "ordinary sync after a stopped full one",
	}
	onDesktop := []string{"erased live item kept", "purged item still listed", "older library noticed"}
	for _, kind := range []orderPlaneKind{orderWeb, orderDesktop10, orderDesktop9} {
		t.Run(kind.name, func(t *testing.T) {
			covered := map[string]int{}
			ran := 0
			for _, seed := range seeds {
				t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
					ran++
					runEventOrder(t, kind, seed, covered)
				})
			}
			if ran != len(seeds) || t.Failed() {
				return // A run selected by seed or stopped by a failure covers less.
			}
			want := outcomes
			if kind.desktop {
				want = slices.Concat(outcomes, onDesktop)
			}
			for _, outcome := range want {
				if covered[outcome] == 0 {
					t.Errorf("no generated order reached %q; choose other seeds", outcome)
				}
			}
		})
	}
}
