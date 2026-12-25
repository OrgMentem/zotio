// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"zotio/internal/cliutil"
	"zotio/internal/store"
)

// zotero10Fake answers like the Zotero 10.0.10 local API, including its two
// deviations from the Web API: a keyed list leaves out trashed items and adds
// the children of the named ones.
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

func (f *zotero10Fake) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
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
	render := func(key string) map[string]any {
		return map[string]any{"key": key, "version": f.versions[key], "data": f.items[key]}
	}
	key := strings.TrimPrefix(path, "/items/")
	w.Header().Set("Last-Modified-Version", strconv.Itoa(f.versions[key]))
	switch {
	case path == "/items" && r.Method == http.MethodGet:
		var rows []map[string]any
		for _, named := range strings.Split(r.URL.Query().Get("itemKey"), ",") {
			for _, k := range []string{"CHLD2222", "LIVE2222", "TRSH2222"} {
				if item := f.items[k]; item != nil && item["deleted"] == nil && (k == named || item["parentItem"] == named) {
					rows = append(rows, render(k))
				}
			}
		}
		w.Header().Set("Total-Results", strconv.Itoa(len(rows)))
		if limit, _ := strconv.Atoi(r.URL.Query().Get("limit")); limit > 0 && len(rows) > limit {
			rows = rows[:limit]
		}
		_ = json.NewEncoder(w).Encode(rows)
	case path == "/items" && r.Method == http.MethodPost:
		f.writes = append(f.writes, "POST /items")
		_, _ = io.WriteString(w, `{"successful":{"0":{"key":"NEWW2222"}},"success":{"0":"NEWW2222"},"unchanged":{},"failed":{}}`)
	case f.items[key] == nil:
		refuse(http.StatusNotFound, "Not found")
	case r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(render(key))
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
