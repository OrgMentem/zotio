// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"zotio/internal/cliutil"
	"zotio/internal/mutation"
	"zotio/internal/store"
)

// zotero10Fake answers like the Zotero 10.0.10 local API, including its
// deviations from the Web API: a keyed list leaves out trashed items and adds
// the children of the named ones, the trash lists everything under a trashed
// item, /children lists no annotations, and numChildren counts only the live
// children of a regular item.
type zotero10Fake struct {
	mu        sync.Mutex
	serverID  string // empty: Zotero 9, which sends no server ID
	key       string
	authorize string // body that answers the permission dialog
	status    int    // status of that answer
	items     map[string]map[string]any
	versions  map[string]int
	writes    []string
	leaked    bool
	// dropWrites applies a PATCH and then answers nothing, as a desktop that
	// quits does. dropped is set once it has.
	dropWrites, dropped bool
	// unlisted names an item that no list holds.
	unlisted string
	// connector lists the requests to the desktop connector, ping excluded.
	connector []string
}

const localTestServerID = "SrvIDtest001"

func startZotero10Fake(t *testing.T) *zotero10Fake {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, name := range []string{"ZOTIO_DEMO", "ZOTERO_BASE_URL", "ZOTERO_GROUP", "ZOTERO_USER_ID"} {
		t.Setenv(name, "")
	}
	// A configured cloud key must neither be needed nor reach the desktop.
	t.Setenv("ZOTERO_API_KEY", "cloud-key")
	f := &zotero10Fake{serverID: localTestServerID, key: "local-key", status: http.StatusOK, versions: map[string]int{"LIVE2222": 10, "TRSH2222": 11, "CHLD2222": 12}, items: map[string]map[string]any{
		"LIVE2222": {"key": "LIVE2222", "itemType": "book", "title": "Live"},
		"TRSH2222": {"key": "TRSH2222", "itemType": "book", "title": "Trashed", "deleted": true},
		"CHLD2222": {"key": "CHLD2222", "itemType": "note", "note": "n", "parentItem": "LIVE2222"},
	}}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	transport := http.DefaultTransport
	http.DefaultTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Port() != "23119" {
			t.Errorf("request left this machine: %s %s", r.Method, r.URL)
			return nil, fmt.Errorf("blocked")
		}
		r = r.Clone(r.Context())
		r.URL.Host = strings.TrimPrefix(srv.URL, "http://")
		return transport.RoundTrip(r)
	})
	t.Cleanup(func() { http.DefaultTransport = transport })
	recorder, outcome, through, permanent := mutationJournalRecorder, mutationOutcomeRecorder, mirrorWriteThrough, mirrorPermanentDelete
	InstallRuntimeHooks()
	t.Cleanup(func() {
		mutationJournalRecorder, mutationOutcomeRecorder, mirrorWriteThrough, mirrorPermanentDelete = recorder, outcome, through, permanent
		setActiveGroupID("")
	})
	return f
}

func (f *zotero10Fake) grant(t *testing.T) {
	t.Helper()
	if err := cliutil.SaveLocalWriteKey(localTestServerID, "local-key"); err != nil {
		t.Fatal(err)
	}
}

// hidden reports whether key or one of its parents is in the trash.
func (f *zotero10Fake) hidden(key string) bool {
	for item := f.items[key]; item != nil; {
		if item["deleted"] != nil {
			return true
		}
		parent, _ := item["parentItem"].(string)
		item = f.items[parent]
	}
	return false
}

func (f *zotero10Fake) render(key string) map[string]any {
	children := 0
	if kind := f.items[key]["itemType"]; kind != "note" && kind != "attachment" && kind != "annotation" {
		for _, child := range f.items {
			if child["parentItem"] == key && child["deleted"] == nil {
				children++
			}
		}
	}
	return map[string]any{"key": key, "version": f.versions[key], "data": f.items[key], "meta": map[string]any{"numChildren": children}}
}

// list answers a list request with the items that match, in key order.
func (f *zotero10Fake) list(w http.ResponseWriter, r *http.Request, match func(key string) bool) {
	rows := []map[string]any{}
	for _, key := range slices.Sorted(maps.Keys(f.items)) {
		if key != f.unlisted && match(key) {
			rows = append(rows, f.render(key))
		}
	}
	w.Header().Set("Total-Results", strconv.Itoa(len(rows)))
	start, _ := strconv.Atoi(r.URL.Query().Get("start"))
	rows = rows[min(start, len(rows)):]
	if limit, _ := strconv.Atoi(r.URL.Query().Get("limit")); limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	_ = json.NewEncoder(w).Encode(rows)
}

func (f *zotero10Fake) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dropped {
		panic(http.ErrAbortHandler)
	}
	if f.serverID != "" {
		w.Header().Set("Zotero-Server-ID", f.serverID)
	}
	sent := r.Header.Get("Zotero-Server-ID")
	f.leaked = f.leaked || r.Header.Get("Zotero-API-Key") == "cloud-key"
	path := strings.TrimPrefix(r.URL.Path, "/api")
	refuse := func(status int, message string) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, message)
	}
	switch {
	case path == "/":
		return
	case path == "/connector/ping":
		return
	case path == "/web/items/new": // zotero.org, for a test that points there
		_, _ = io.WriteString(w, `{"itemType":"book","title":"","creators":[{"creatorType":"author","firstName":"","lastName":""}],"tags":[]}`)
		return
	case strings.HasPrefix(path, "/connector/"):
		f.connector = append(f.connector, strings.TrimPrefix(path, "/connector/"))
		if path == "/connector/getSelectedCollection" {
			_, _ = io.WriteString(w, selectedCollectionJSON([]fakeConnectorTarget{{id: "L1", name: "My Library"}, {id: "C12", name: "Filed", level: 1}}))
			return
		}
		if path != "/connector/updateSession" {
			w.WriteHeader(http.StatusCreated)
		}
		return
	case path == "/itemTypeFields":
		if r.URL.Query().Get("itemType") != "book" {
			refuse(http.StatusBadRequest, "Invalid or missing 'itemType' value")
			return
		}
		_, _ = io.WriteString(w, `[{"field":"title"},{"field":"ISBN"},{"field":"extra"}]`)
		return
	case path == "/itemTypeCreatorTypes":
		_, _ = io.WriteString(w, `[{"creatorType":"author"}]`)
		return
	case path == "/creatorFields":
		_, _ = io.WriteString(w, `[{"field":"firstName"},{"field":"lastName"}]`)
		return
	case sent != "" && sent != f.serverID:
		refuse(http.StatusPreconditionFailed, "Zotero-Server-ID does not match this server")
		return
	case r.Method != http.MethodGet && sent == "":
		refuse(http.StatusPreconditionRequired, "Zotero-Server-ID not provided")
		return
	case path == "/local/authorize":
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, f.authorize)
		return
	case r.Method != http.MethodGet && r.Header.Get("Zotero-API-Key") != f.key:
		refuse(http.StatusUnauthorized, "Invalid or expired API key")
		return
	}
	_, path, _ = strings.Cut(strings.TrimPrefix(path, "/"), "/0")
	key := strings.TrimPrefix(path, "/items/")
	w.Header().Set("Last-Modified-Version", strconv.Itoa(f.versions[key]))
	switch parent, isChildren := strings.CutSuffix(key, "/children"); {
	case path == "/items" && r.Method == http.MethodGet:
		named := strings.Split(r.URL.Query().Get("itemKey"), ",")
		f.list(w, r, func(k string) bool {
			under, _ := f.items[k]["parentItem"].(string)
			return !f.hidden(k) && (slices.Contains(named, k) || slices.Contains(named, under))
		})
	case path == "/items/trash":
		f.list(w, r, f.hidden)
	case isChildren:
		f.list(w, r, func(k string) bool {
			child := f.items[k]
			return child["parentItem"] == parent && child["itemType"] != "annotation" &&
				(r.URL.Query().Get("includeTrashed") == "1" || child["deleted"] == nil)
		})
	case path == "/items" && r.Method == http.MethodPost:
		var objects []map[string]any
		_ = json.NewDecoder(r.Body).Decode(&objects)
		if len(objects) == 0 || objects[0]["key"] == nil {
			if len(objects) > 0 {
				if creators, _ := objects[0]["creators"].([]any); len(creators) > 0 && creators[0].(map[string]any)["lastName"] == "" {
					_, _ = io.WriteString(w, `{"successful":{},"success":{},"unchanged":{},"failed":{"0":{"code":400,"message":"Creator names cannot be empty"}}}`)
					return
				}
			}
			f.writes = append(f.writes, "POST /items")
			_, _ = io.WriteString(w, `{"successful":{"0":{"key":"NEWW2222"}},"success":{"0":"NEWW2222"},"unchanged":{},"failed":{}}`)
			return
		}
		// A batch update: every object carries the key and version it read.
		success := map[string]string{}
		for i, object := range objects {
			updated, _ := object["key"].(string)
			for field, value := range object {
				if field != "key" && field != "version" {
					f.items[updated][field] = value
				}
			}
			f.writes = append(f.writes, "PATCH "+updated)
			success[strconv.Itoa(i)] = updated
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": success, "unchanged": map[string]any{}, "failed": map[string]any{}})
	case f.items[key] == nil:
		refuse(http.StatusNotFound, "Not found")
	case r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(f.render(key))
	case r.Method == http.MethodDelete:
		var erase func(string)
		erase = func(gone string) {
			delete(f.items, gone)
			for k, item := range f.items {
				if item["parentItem"] == gone {
					erase(k)
				}
			}
		}
		erase(key)
		f.writes = append(f.writes, "DELETE "+key)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPatch:
		if r.Header.Get("If-Unmodified-Since-Version") != strconv.Itoa(f.versions[key]) {
			refuse(http.StatusPreconditionFailed, "item has been modified since specified version")
			return
		}
		var patch map[string]any
		_ = json.NewDecoder(r.Body).Decode(&patch)
		for field, value := range patch {
			f.items[key][field] = value
		}
		f.versions[key] += 10
		f.writes = append(f.writes, "PATCH "+key)
		if f.dropWrites {
			f.dropped = true
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		refuse(http.StatusNotImplemented, "unexpected")
	}
}

func runLocalWrite(t *testing.T, args ...string) (map[string]any, string, error) {
	t.Helper()
	root := RootCmd()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(append(args, "--json"))
	err := root.Execute()
	var decoded map[string]any
	_ = json.Unmarshal(out.Bytes(), &decoded)
	return decoded, out.String() + errOut.String(), err
}

func TestLocalWriteEditsThroughDesktopAndUndoStaysOnThatPlane(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)

	out, text, err := runLocalWrite(t, "items", "tags", "add", "LIVE2222", "TRSH2222", "--tag", "x", "--via", "local", "--yes")
	if err != nil {
		t.Fatalf("tags add: %v\n%s", err, text)
	}
	if got := strings.Join(f.writes, ","); got != "PATCH LIVE2222,PATCH TRSH2222" {
		t.Fatalf("writes = %s", got)
	}
	if f.leaked {
		t.Fatal("the zotero.org key was sent to the desktop")
	}
	run := out["journal"].(map[string]any)["run_id"].(string)
	entry, _, err := readJournalEntryForUndo(run)
	if err != nil {
		t.Fatal(err)
	}
	if want := "local:" + localTestServerID + "/users/0"; entry.LibraryIdentity != want {
		t.Fatalf("library identity = %q, want %q", entry.LibraryIdentity, want)
	}

	if _, _, err := runLocalWrite(t, "journal", "undo", run); ExitCode(err) != 2 || !strings.Contains(err.Error(), "--via local") {
		t.Fatalf("undo on the Web route = %v, want a usage error that names --via local", err)
	}
	if _, text, err := runLocalWrite(t, "journal", "undo", run, "--via", "local", "--yes"); err != nil {
		t.Fatalf("undo: %v\n%s", err, text)
	}
	if tags, _ := f.items["LIVE2222"]["tags"].([]any); len(tags) != 0 {
		t.Fatalf("tags after undo = %v", tags)
	}
}

func TestLocalUndoRefusesRunOfAnotherPlane(t *testing.T) {
	for _, tc := range []struct {
		identity string
		local    bool
		wantErr  bool
	}{
		{"users/42", true, true}, {"users/42", false, false},
		{"local:A/users/0", false, true}, {"local:A/users/0", true, false},
		{"", true, false}, {"", false, false},
	} {
		err := checkUndoRoute(&rootFlags{localWrites: tc.local}, "r", tc.identity)
		if (err != nil) != tc.wantErr {
			t.Errorf("identity %q, local %v: err = %v", tc.identity, tc.local, err)
		}
	}
}

func TestLocalWriteCreateReportsRoute(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)
	_, text, err := runLocalWrite(t, "items", "create", "--items", `{"itemType":"book","title":"N"}`, "--via", "local", "--yes")
	if err != nil || !strings.Contains(text, `"via": "local"`) || !strings.Contains(text, "NEWW2222") {
		t.Fatalf("create: %v\n%s", err, text)
	}
}

func TestLocalWriteRefusals(t *testing.T) {
	edit := []string{"items", "update", "LIVE2222", "--title", "New", "--via", "local", "--yes"}
	for name, tc := range map[string]struct {
		setup func(*testing.T, *zotero10Fake)
		args  []string
		exit  int
		want  string
	}{
		"no key":       {args: edit, exit: 9, want: "zotio auth local"},
		"rejected key": {setup: func(_ *testing.T, f *zotero10Fake) { f.key = "revoked" }, args: edit, exit: 4, want: "zotio auth local"},
		"zotero 9":     {setup: func(_ *testing.T, f *zotero10Fake) { f.serverID = "" }, args: edit, exit: 9, want: "Zotero 10"},
		"demo":         {setup: func(t *testing.T, _ *zotero10Fake) { t.Setenv("ZOTIO_DEMO", "1") }, args: edit, exit: 9, want: "demo mode"},
		"web base": {setup: func(t *testing.T, _ *zotero10Fake) {
			t.Setenv("ZOTERO_BASE_URL", "https://api.zotero.org/users/42")
		}, args: edit, exit: 2, want: "base URL on this machine"},
		"unsupported command": {args: []string{"attachments", "add", "LIVE2222", "x.pdf", "--via", "local", "--yes"}, exit: 2, want: "does not support --via local"},
		"connector target":    {args: append(edit[:len(edit):len(edit)], "--connector-target", "C1"), exit: 2, want: "--connector-target"},
	} {
		t.Run(name, func(t *testing.T) {
			f := startZotero10Fake(t)
			if name != "no key" {
				f.grant(t)
			}
			if tc.setup != nil {
				tc.setup(t, f)
			}
			_, text, err := runLocalWrite(t, tc.args...)
			if ExitCode(err) != tc.exit || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("exit = %d, err = %v, want %d with %q\n%s", ExitCode(err), err, tc.exit, tc.want, text)
			}
			if len(f.writes) != 0 {
				t.Fatalf("writes = %v, want none", f.writes)
			}
		})
	}
}

// Another Zotero profile can open while a command runs. Its answer is an HTTP
// 412, which must not read as a version conflict.
func TestLocalWriteStopsWhenAnotherDatabaseAnswers(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)
	flags := &rootFlags{via: "local", localWrites: true, yes: true, configPath: filepath.Join(t.TempDir(), "config.toml")}
	c, err := flags.newWriteClient()
	if err != nil {
		t.Fatal(err)
	}
	f.serverID = "OtherProfile"
	status, _, err := patchWithVersionGuard(c, "/items/LIVE2222", map[string]any{"title": "x"}, 10)
	if status != "failed" || ExitCode(classifyAPIError(err, flags)) != 9 || !strings.Contains(err.Error(), "different Zotero database") {
		t.Fatalf("status = %s, err = %v", status, err)
	}
}

// A marker exists to outlast a lagging read plane. After a local write there is
// no lag, and a marker would overrule a later edit made in Zotero.
func TestLocalWriteLeavesNoPendingMarkerButUpdatesAnOldOne(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)
	path, err := defaultDBPath("zotio")
	if err != nil {
		t.Fatal(err)
	}
	db := openTestStoreAt(t, path)
	for _, key := range []string{"LIVE2222", "TRSH2222"} {
		row := json.RawMessage(`{"key":"` + key + `","version":1,"data":{"key":"` + key + `","itemType":"book","title":"Old"}}`)
		if _, err := db.UpsertKeyed("items", []string{key}, []json.RawMessage{row}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RecordPendingWrite("items", "TRSH2222", []byte(`[{"field":"title","add":"From the Web"}]`)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	for _, key := range []string{"LIVE2222", "TRSH2222"} {
		if _, text, err := runLocalWrite(t, "items", "update", key, "--title", "Local", "--via", "local", "--yes"); err != nil {
			t.Fatalf("update %s: %v\n%s", key, err, text)
		}
	}
	db = openTestStoreAt(t, path)
	defer db.Close()
	pending, err := db.PendingWrites("items")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pending["LIVE2222"]; ok {
		t.Error("a local write left a pending marker")
	}
	if got := string(pending["TRSH2222"].Changes); !strings.Contains(got, "Local") {
		t.Errorf("the older marker still replays %s", got)
	}
	row, err := db.Get("items", "LIVE2222")
	if err != nil || !strings.Contains(string(row), "Local") {
		t.Errorf("mirror row = %s, %v", row, err)
	}
}

// trashedBookWithPDF puts an old attachment and its annotation under a book that
// was just trashed. Only the book is in the trash.
func trashedBookWithPDF(f *zotero10Fake) {
	now := time.Now().UTC().Format(time.RFC3339)
	f.items = map[string]map[string]any{
		"TRSH2222": {"key": "TRSH2222", "itemType": "book", "title": "Trashed", "deleted": true, "dateModified": now},
		"ATTA2222": {"key": "ATTA2222", "itemType": "attachment", "linkMode": "imported_file", "contentType": "application/pdf", "parentItem": "TRSH2222", "dateModified": "2020-01-01T00:00:00Z"},
		"ANNO2222": {"key": "ANNO2222", "itemType": "annotation", "parentItem": "ATTA2222", "dateModified": "2020-01-01T00:00:00Z"},
	}
	f.versions = map[string]int{"TRSH2222": 11, "ATTA2222": 12, "ANNO2222": 13}
}

func decodeEnvelope(t *testing.T, out map[string]any) mutation.Envelope {
	t.Helper()
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var env mutation.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	return env
}

func TestLocalTrashEmptyLeavesChildrenThatAreNotInTheTrash(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)
	trashedBookWithPDF(f)

	apply := []string{"items", "trash", "empty", "--via", "local", "--yes", "--allow-destructive"}
	if _, text, err := runLocalWrite(t, append(apply, "--older-than", "30d")...); err != nil || len(f.writes) != 0 {
		t.Fatalf("an age filter that keeps the book: writes = %v, err = %v\n%s", f.writes, err, text)
	}
	keys := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(keys, []byte("ATTA2222\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, text, err := runLocalWrite(t, append(apply, "--keys-from", keys)...); ExitCode(err) != 2 || len(f.writes) != 0 {
		t.Fatalf("a child outside the trash: writes = %v, err = %v\n%s", f.writes, err, text)
	}
	if _, text, err := runLocalWrite(t, append(apply, "--max-changes", "1")...); err != nil || strings.Join(f.writes, ",") != "DELETE TRSH2222" {
		t.Fatalf("writes = %v, err = %v\n%s", f.writes, err, text)
	}
}

// The desktop lists live children beside trashed items, so an entry with an
// unknown flag may be live and must not be erased.
func TestLocalTrashEmptyRefusesAnUnreadableTrashFlag(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)
	trashedBookWithPDF(f)
	f.items["TRSH2222"]["deleted"] = "maybe"
	_, text, err := runLocalWrite(t, "items", "trash", "empty", "--via", "local", "--yes", "--allow-destructive")
	if ExitCode(err) != 9 || len(f.writes) != 0 {
		t.Fatalf("writes = %v, err = %v; want exit 9 without a delete\n%s", f.writes, err, text)
	}
}

func TestLocalTrashEmptyWarnsThatAnnotationsAreNotCounted(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)
	trashedBookWithPDF(f)

	out, text, err := runLocalWrite(t, "items", "trash", "empty", "--via", "local", "--allow-destructive")
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, text)
	}
	if env := decodeEnvelope(t, out); !slices.Contains(env.Warnings, uncountedAnnotationsWarning) {
		t.Fatalf("warnings = %q\n%s", env.Warnings, text)
	}
}

// numChildren of the desktop leaves out a trashed note, which the delete
// destroys all the same.
func TestLocalPermanentDeleteCountsTrashedChildren(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)
	f.items["CHLD2222"]["deleted"] = true

	out, text, err := runLocalWrite(t, "items", "delete", "LIVE2222", "--permanent", "--via", "local", "--allow-destructive")
	if err != nil {
		t.Fatalf("preview: %v\n%s", err, text)
	}
	if got := planRemoves(decodeEnvelope(t, out).Plan.Operations[0])["children"]; got != float64(1) {
		t.Fatalf("children = %v, want 1\n%s", got, text)
	}
}

// undoRun is a journaled run of the local route that created keys, in order.
func undoRun(t *testing.T, f *zotero10Fake, keys ...string) {
	t.Helper()
	dir, err := journalDirFor("")
	if err != nil {
		t.Fatal(err)
	}
	entry := mutation.JournalEntry{
		RunID: "created", Library: "user", LibraryIdentity: localIdentityPrefix + localTestServerID + "/users/0", Timestamp: time.Now(),
	}
	f.versions = map[string]int{}
	for _, key := range slices.Sorted(maps.Keys(f.items)) {
		f.versions[key] = 10
	}
	for _, key := range keys {
		entry.Ops = append(entry.Ops, mutation.JournalOp{ID: key, Key: key, Kind: "item_create", Status: "applied",
			Changes: []mutation.Change{{Field: "item", Add: "created"}}})
	}
	if err := mutation.WriteEntry(dir, entry); err != nil {
		t.Fatal(err)
	}
}

// bookWithPDF holds a run's book, its PDF, and a second book on each side.
func bookWithPDF() map[string]map[string]any {
	return map[string]map[string]any{
		"RRRR2222": {"key": "RRRR2222", "itemType": "book"},
		"BOOK2222": {"key": "BOOK2222", "itemType": "book"},
		"ATTA2222": {"key": "ATTA2222", "itemType": "attachment", "linkMode": "imported_file", "contentType": "application/pdf", "parentItem": "BOOK2222"},
		"QQQQ2222": {"key": "QQQQ2222", "itemType": "book"},
	}
}

// Trashing the book hides its PDF from the desktop's keyed list, which must not
// stop the rest of the undo.
func TestLocalUndoTrashesACreatedBookAndItsPDF(t *testing.T) {
	for name, tc := range map[string]struct {
		parentTrashed bool
		args          []string
	}{
		"parent first":            {},
		"parent first, batch":     {args: []string{"--batch"}},
		"parent already trashed":  {parentTrashed: true},
		"trashed parent, batched": {parentTrashed: true, args: []string{"--batch"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := startZotero10Fake(t)
			f.grant(t)
			f.items = bookWithPDF()
			if tc.parentTrashed {
				f.items["BOOK2222"]["deleted"] = true
			}
			undoRun(t, f, "RRRR2222", "BOOK2222", "ATTA2222", "QQQQ2222")

			_, text, err := runLocalWrite(t, append([]string{"journal", "undo", "created", "--via", "local", "--yes"}, tc.args...)...)
			if err != nil {
				t.Fatalf("undo: %v\n%s", err, text)
			}
			for key, item := range f.items {
				if item["deleted"] == nil {
					t.Errorf("%s stayed live\n%s", key, text)
				}
			}
		})
	}
}

// Whatever the order and the route of the writes, what the user added must not
// go to the trash, on its own or with a parent.
func TestLocalUndoNeverTrashesWhatTheUserAdded(t *testing.T) {
	added := map[string]map[string]any{
		"highlight": {"key": "USER2222", "itemType": "annotation", "parentItem": "ATTA2222"},
		"note":      {"key": "USER2222", "itemType": "note", "parentItem": "BOOK2222"},
	}
	for what, item := range added {
		for _, order := range [][]string{{"BOOK2222", "ATTA2222"}, {"ATTA2222", "BOOK2222"}} {
			for _, args := range [][]string{{"--continue-on-error"}, {"--batch"}} {
				for _, parentTrashed := range []bool{false, true} {
					name := fmt.Sprintf("%s %s %s parentTrashed=%t", what, order[0], args[0], parentTrashed)
					t.Run(name, func(t *testing.T) {
						f := startZotero10Fake(t)
						f.grant(t)
						f.items = bookWithPDF()
						f.items["USER2222"] = maps.Clone(item)
						if parentTrashed {
							f.items["BOOK2222"]["deleted"] = true
						}
						undoRun(t, f, order...)

						_, text, _ := runLocalWrite(t, append([]string{"journal", "undo", "created", "--via", "local", "--yes"}, args...)...)
						if f.items["USER2222"]["deleted"] != nil {
							t.Fatalf("the user's %s was trashed\n%s", what, text)
						}
						// A user who had trashed the book hid the note; only
						// the run's own PDF is left to trash.
						if parentTrashed && what == "note" {
							return
						}
						if !parentTrashed && f.hidden("USER2222") {
							t.Fatalf("the user's %s went to the trash with its parent; writes = %v\n%s", what, f.writes, text)
						}
						if what == "highlight" && (f.items["ATTA2222"]["deleted"] != nil || !strings.Contains(text, "foreign_children")) {
							t.Fatalf("writes = %v, want the PDF kept for its highlight\n%s", f.writes, text)
						}
					})
				}
			}
		}
	}
}

// An attachment that no list names proves nothing about its annotations.
func TestLocalUndoKeepsAnAttachmentItCannotList(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)
	f.items = bookWithPDF()
	f.unlisted = "ATTA2222"
	undoRun(t, f, "ATTA2222")

	_, text, _ := runLocalWrite(t, "journal", "undo", "created", "--via", "local", "--yes")
	if !strings.Contains(text, "children_incomplete") || len(f.writes) != 0 {
		t.Fatalf("writes = %v, want children_incomplete\n%s", f.writes, text)
	}
}

// Steps do not receive the runner's --profile, so a stored via=local would be
// lost and their edits would go to zotero.org.
func TestWorkflowRunRefusesATypedProfileThatStoresViaLocal(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)
	if err := saveProfileStore(&profileStore{Profiles: map[string]Profile{"lab": {Name: "lab", Values: map[string]string{"via": "local"}}}}); err != nil {
		t.Fatal(err)
	}
	spec := filepath.Join(t.TempDir(), "w.json")
	if err := os.WriteFile(spec, []byte(`{"steps":[{"args":["items","update","LIVE2222","--title","New"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	_, text, err := runLocalWrite(t, "workflow", "run", spec, "--profile", "lab", "--yes")
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "ZOTERO_PROFILE=lab") || len(f.writes) != 0 {
		t.Fatalf("writes = %v, err = %v\n%s", f.writes, err, text)
	}
	for _, args := range [][]string{{"watch"}, {"tail"}} {
		cmd, _, err := RootCmd().Find(args)
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.ParseFlags([]string{"--profile", "lab", "--workflow", spec}); err != nil {
			t.Fatal(err)
		}
		flags := &rootFlags{via: localWriteVia, profileName: "lab"}
		if err := flags.selectLocalWriteRoute(cmd); ExitCode(err) != 2 {
			t.Errorf("%s --workflow: err = %v, want a usage error", args[0], err)
		}
	}
	t.Setenv("ZOTERO_PROFILE", "lab")
	if _, text, err := runLocalWrite(t, "workflow", "run", spec, "--yes"); err != nil || strings.Join(f.writes, ",") != "PATCH LIVE2222" {
		t.Fatalf("writes = %v, err = %v\n%s", f.writes, err, text)
	}
}

// The desktop erased the item, so no sync can bring it back, and a marker would
// only hide it if a later sync conflict restores it. What the mirror held below
// it is only owed a read, which is no evidence of a deletion.
func TestLocalPermanentDeleteLeavesNoDeletionMarker(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)
	path, err := defaultDBPath("zotio")
	if err != nil {
		t.Fatal(err)
	}
	db := openTestStoreAt(t, path)
	for key, row := range map[string]string{
		"LIVE2222": `{"key":"LIVE2222","version":10,"data":{"key":"LIVE2222","itemType":"book"}}`,
		"CHLD2222": `{"key":"CHLD2222","version":12,"data":{"key":"CHLD2222","itemType":"note","parentItem":"LIVE2222"}}`,
	} {
		if _, err := db.UpsertKeyed("items", []string{key}, []json.RawMessage{json.RawMessage(row)}); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()

	if _, text, err := runLocalWrite(t, "items", "delete", "LIVE2222", "--permanent", "--via", "local", "--yes", "--allow-destructive"); err != nil {
		t.Fatalf("delete: %v\n%s", err, text)
	}
	db = openTestStoreAt(t, path)
	defer db.Close()
	pending, err := db.PendingWrites("items")
	if _, marked := pending["LIVE2222"]; err != nil || marked {
		t.Fatalf("pending = %v, %v, want no marker for the deleted key", pending, err)
	}
	for _, key := range []string{"LIVE2222", "CHLD2222"} {
		if deleted, err := db.PendingDeletion("items", key); err != nil || deleted {
			t.Errorf("%s reads as a pending deletion: %v, %v", key, deleted, err)
		}
		if row, err := db.Get("items", key); err == nil {
			t.Errorf("%s is still mirrored: %s", key, row)
		}
	}
}

func TestLocalWriteWithALostAnswerSaysCheckTheLibrary(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)
	f.dropWrites = true

	_, text, err := runLocalWrite(t, "items", "tags", "add", "LIVE2222", "--tag", "x", "--via", "local", "--yes")
	if ExitCode(err) != 5 || !strings.Contains(err.Error(), "Check the library before re-running") {
		t.Fatalf("exit = %d, err = %v\n%s", ExitCode(err), err, text)
	}
}

// A profile can store via=local. Only a command that writes to the library may
// be stopped by it.
func TestLocalRouteIgnoresCommandsThatDoNotWriteTheLibrary(t *testing.T) {
	for _, args := range [][]string{{"vault", "sync"}, {"vault", "pull"}, {"workflow", "run"}} {
		cmd, _, err := RootCmd().Find(args)
		if err != nil {
			t.Fatal(err)
		}
		flags := &rootFlags{via: localWriteVia}
		if err := flags.selectLocalWriteRoute(cmd); err != nil || flags.localWrites {
			t.Errorf("%s: localWrites = %t, err = %v", strings.Join(args, " "), flags.localWrites, err)
		}
	}
}

func TestDoctorWithoutACloudKeyNamesTheLocalRoute(t *testing.T) {
	startZotero10Fake(t)
	t.Setenv("ZOTERO_API_KEY", "")
	t.Setenv("ZOTIO_NO_UPDATE_CHECK", "1")

	out, text, _ := runLocalWrite(t, "doctor")
	if writes, _ := out["writes"].(string); !strings.Contains(writes, "--via local") {
		t.Fatalf("writes = %q\n%s", writes, text)
	}
}

func TestAuthLocal(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		answer string
		args   []string
		exit   int
		stored bool
	}{
		"always allow": {200, `{"key":"granted","remember":true}`, nil, 0, true},
		"allow once":   {200, `{"key":"once","remember":false}`, nil, 4, false},
		"deny":         {403, `{"denied":true}`, nil, 4, false},
		"rate limited": {429, ``, nil, 7, false},
		"no input":     {200, `{"key":"granted","remember":true}`, []string{"--no-input"}, 2, false},
		"dry run":      {200, `{"key":"granted","remember":true}`, []string{"--dry-run"}, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := startZotero10Fake(t)
			f.status, f.authorize = tc.status, tc.answer
			_, text, err := runLocalWrite(t, append([]string{"auth", "local"}, tc.args...)...)
			if (err == nil) != (tc.exit == 0) || (err != nil && ExitCode(err) != tc.exit) {
				t.Fatalf("exit = %d, err = %v, want %d", ExitCode(err), err, tc.exit)
			}
			if strings.Contains(text, "granted") || strings.Contains(text, `"once"`) {
				t.Fatalf("output shows the key: %s", text)
			}
			keys, err := cliutil.LoadLocalWriteKeys()
			if err != nil || (keys[localTestServerID] == "granted") != tc.stored {
				t.Fatalf("stored keys = %v, %v", keys, err)
			}
			if !tc.stored {
				return
			}
			path, _ := cliutil.LocalWriteKeysPath()
			if out, _, err := runLocalWrite(t, "auth", "logout"); err != nil || out["local_write_keys_path"] != path {
				t.Fatalf("logout preview = %v, %v", out, err)
			}
			if _, _, err := runLocalWrite(t, "auth", "logout", "--yes"); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("logout kept the local keys: %v", err)
			}
		})
	}
}

func openTestStoreAt(t *testing.T, path string) *store.Store {
	t.Helper()
	db, err := store.OpenWithContext(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	return db
}
