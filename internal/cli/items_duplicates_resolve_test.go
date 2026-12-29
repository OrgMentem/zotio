// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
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
	"testing"

	"zotio/internal/mutation"
	"zotio/internal/store"
)

type duplicateResolveTrashRequest struct {
	objectVersion  int
	libraryVersion int
}

type duplicateResolveTestServer struct {
	mu              sync.Mutex
	libraryPath     string
	server          *httptest.Server
	versions        map[string]int
	items           map[string]map[string]any
	patchBodies     map[string]map[string]any
	objectVersions  map[string]int
	patchCounts     map[string]int
	patchOrder      []string
	libraryVersion  int
	trashRequests   []duplicateResolveTrashRequest
	writeRequests   []duplicateResolveTrashRequest
	versionStep     int
	shortPageLimit  int
	hideChildren    map[string]bool
	httpErrors      map[string]int
	dropResponses   map[string]bool
	beforeWrite     func(string)
	afterWrite      func(string)
	trashHTTPStatus int
	beforeTrash     func()
	noteAccess      bool
	keyRequests     int
	patchErrors     map[string]int
	// keyedReads records the itemKey list of each keyed GET /items read;
	// keyedReadStatus, when set, fails those reads with that HTTP status.
	keyedReads      []string
	keyedReadStatus int
}

// duplicateResolveTruthy reads the trash flag of a fixture, which holds a Go
// int before it is encoded.
func duplicateResolveTruthy(value any) bool {
	if n, ok := value.(int); ok {
		return n != 0
	}
	trashed, _ := trashFlagState(value)
	return trashed
}

func newDuplicateResolveTestServer(t *testing.T, versions map[string]int, items map[string]map[string]any) *duplicateResolveTestServer {
	t.Helper()
	ts := &duplicateResolveTestServer{
		libraryPath:    "/users/42",
		versions:       versions,
		items:          items,
		patchBodies:    map[string]map[string]any{},
		objectVersions: map[string]int{},
		patchCounts:    map[string]int{},
		patchErrors:    map[string]int{},
		libraryVersion: 200,
		versionStep:    1,
		hideChildren:   map[string]bool{},
		httpErrors:     map[string]int{},
		dropResponses:  map[string]bool{},
		noteAccess:     true,
	}
	ts.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		if r.Method == http.MethodGet && r.URL.Path == "/keys/current" {
			ts.keyRequests++
			if r.Header.Get("Zotero-API-Key") == "" {
				http.Error(w, "missing API key", http.StatusUnauthorized)
				return
			}
			fmt.Fprintf(w, `{"userID":42,"access":{"user":{"library":true,"notes":%t,"write":true},"groups":{"all":{"library":true,"write":true}}}}`, ts.noteAccess)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == ts.libraryPath+"/items" {
			ts.write(t, w, r)
			return
		}
		wrap := func(k string) map[string]any {
			kind, id, _ := strings.Cut(strings.TrimPrefix(ts.libraryPath, "/"), "/")
			libraryID, _ := strconv.Atoi(id)
			return map[string]any{
				"key": k, "version": ts.versions[k], "data": ts.items[k],
				"library": map[string]any{"type": strings.TrimSuffix(kind, "s"), "id": libraryID},
			}
		}
		if r.Method == http.MethodGet && r.URL.Path == ts.libraryPath+"/items" && r.URL.Query().Has("itemKey") {
			ts.keyedReads = append(ts.keyedReads, r.URL.Query().Get("itemKey"))
			if ts.keyedReadStatus != 0 {
				http.Error(w, "simulated keyed read failure", ts.keyedReadStatus)
				return
			}
			keys := strings.Split(r.URL.Query().Get("itemKey"), ",")
			if len(keys) > 50 {
				http.Error(w, "too many keys", http.StatusBadRequest)
				return
			}
			page := make([]map[string]any, 0, len(keys))
			for _, k := range keys {
				data := ts.items[k]
				if data != nil && (r.URL.Query().Get("includeTrashed") == "1" || !duplicateResolveTruthy(data["deleted"])) {
					page = append(page, wrap(k))
				}
			}
			w.Header().Set("Last-Modified-Version", strconv.Itoa(ts.libraryVersion))
			w.Header().Set("Total-Results", strconv.Itoa(len(page)))
			_ = json.NewEncoder(w).Encode(page)
			return
		}
		path, ok := strings.CutPrefix(r.URL.Path, ts.libraryPath+"/items/")
		key, suffix, _ := strings.Cut(path, "/")
		dataObj := ts.items[key]
		if !ok || dataObj == nil {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet && suffix == "children" {
			if dataObj["itemType"] == "attachment" {
				mode, content := dataObj["linkMode"], dataObj["contentType"]
				if (mode != "imported_file" && mode != "imported_url" && mode != "linked_file") ||
					(content != "application/pdf" && content != "application/epub+zip" && content != "text/html" && content != "application/xhtml+xml") {
					http.Error(w, "attachment does not support children", http.StatusBadRequest)
					return
				}
			}
			w.Header().Set("Last-Modified-Version", strconv.Itoa(ts.libraryVersion))
			var keys []string
			for child, data := range ts.items {
				if ts.hideChildren[child] || !ts.noteAccess && data["itemType"] == "note" {
					continue
				}
				if data["parentItem"] == key && (r.URL.Query().Get("includeTrashed") == "1" || !duplicateResolveTruthy(data["deleted"])) {
					keys = append(keys, child)
				}
			}
			w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
			slices.Sort(keys)
			start, _ := strconv.Atoi(r.URL.Query().Get("start"))
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			if start < 0 || limit <= 0 {
				http.Error(w, "invalid page", http.StatusBadRequest)
				return
			}
			if ts.shortPageLimit > 0 {
				limit = min(limit, ts.shortPageLimit)
			}
			page := make([]map[string]any, 0)
			for _, child := range keys[min(start, len(keys)):min(start+limit, len(keys))] {
				page = append(page, wrap(child))
			}
			_ = json.NewEncoder(w).Encode(page)
			return
		}
		if suffix != "" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			if duplicateResolveTruthy(dataObj["deleted"]) && r.URL.Query().Get("includeTrashed") != "1" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Last-Modified-Version", strconv.Itoa(ts.versions[key]))
			_ = json.NewEncoder(w).Encode(wrap(key))
		default:
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(ts.server.Close)
	oldBase := zoteroWebAPIBase
	zoteroWebAPIBase = ts.server.URL
	t.Cleanup(func() { zoteroWebAPIBase = oldBase })
	oldAllowPrivate := allowPrivateOutboundForTests.Swap(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivate) })
	return ts
}

func (ts *duplicateResolveTestServer) write(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	var objects []map[string]any
	if err := json.NewDecoder(r.Body).Decode(&objects); err != nil || len(objects) != 1 {
		t.Errorf("invalid write request: %+v, %v", objects, err)
		http.Error(w, "invalid write request", http.StatusBadRequest)
		return
	}
	body := objects[0]
	key, _ := body["key"].(string)
	rawVersion, _ := body["version"].(float64)
	version := int(rawVersion)
	delete(body, "key")
	delete(body, "version")
	trash := duplicateResolveTruthy(body["deleted"])
	guard, _ := strconv.Atoi(r.Header.Get("If-Unmodified-Since-Version"))
	request := duplicateResolveTrashRequest{version, guard}
	ts.writeRequests = append(ts.writeRequests, request)
	if trash {
		ts.trashRequests = append(ts.trashRequests, request)
		if ts.beforeTrash != nil {
			ts.beforeTrash()
		}
	}
	ts.patchCounts[key]++
	ts.patchOrder = append(ts.patchOrder, key)
	ts.objectVersions[key] = version
	if ts.beforeWrite != nil {
		ts.beforeWrite(key)
	}
	if guard != ts.libraryVersion {
		http.Error(w, "library version changed", http.StatusPreconditionFailed)
		return
	}
	if trash && ts.trashHTTPStatus != 0 {
		http.Error(w, "simulated HTTP failure", ts.trashHTTPStatus)
		return
	}
	if status := ts.httpErrors[key]; status != 0 {
		http.Error(w, "simulated HTTP failure", status)
		return
	}
	if status := ts.patchErrors[key]; status != 0 {
		fmt.Fprintf(w, `{"failed":{"0":{"code":%d,"message":"simulated failure"}}}`, status)
		return
	}
	if version <= 0 || version != ts.versions[key] || ts.items[key] == nil {
		fmt.Fprint(w, `{"failed":{"0":{"code":412,"message":"item version changed"}}}`)
		return
	}
	ts.patchBodies[key] = body
	for field, value := range body {
		ts.items[key][field] = value
	}
	ts.versions[key]++
	ts.libraryVersion += ts.versionStep
	if ts.afterWrite != nil {
		ts.afterWrite(key)
	}
	if ts.dropResponses[key] {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("drop response for %s: %v", key, err)
			return
		}
		_ = conn.Close()
		return
	}
	w.Header().Set("Last-Modified-Version", strconv.Itoa(ts.libraryVersion))
	fmt.Fprintf(w, `{"success":{"0":%q}}`, key)
}

func seedDuplicateResolveStore(t *testing.T, items []json.RawMessage) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_BASE_URL", "http://localhost:23119/api/users/0")
	t.Setenv("ZOTERO_API_KEY", "")
	t.Setenv("ZOTERO_USER_ID", "42")
	seedDuplicateResolveStoreAt(t, helpersTestDefaultDBPath(t, "zotio"), items)
}

func seedDuplicateResolveStoreAt(t *testing.T, path string, items []json.RawMessage) {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	if err := db.SaveSyncState("items", "", len(items)); err != nil {
		t.Fatalf("mark items synced: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

func runItemsDuplicatesResolveTestCmd(t *testing.T, srv *duplicateResolveTestServer, flags *rootFlags, args ...string) mutation.Envelope {
	t.Helper()
	env, _ := runItemsDuplicatesResolveTestCmdWithStderr(t, srv, flags, args...)
	return env
}

func runItemsDuplicatesResolveTestCmdWithStderr(t *testing.T, srv *duplicateResolveTestServer, flags *rootFlags, args ...string) (mutation.Envelope, string) {
	t.Helper()
	t.Setenv("ZOTERO_BASE_URL", srv.server.URL+srv.libraryPath)
	t.Setenv("ZOTERO_API_KEY", "duplicate-resolve-test-key")
	cmd := newItemsDuplicatesCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err := cmd.Execute()
	// Wait for the last response handler before callers inspect the fixture.
	srv.mu.Lock()
	defer srv.mu.Unlock()
	var env mutation.Envelope
	if out.Len() > 0 {
		if err2 := json.Unmarshal(out.Bytes(), &env); err2 != nil {
			t.Fatalf("decode mutation envelope %q: %v (execute err %v; stderr=%s)", out.String(), err2, err, errOut.String())
		}
	}
	if err != nil && out.Len() == 0 {
		t.Fatalf("items duplicates %v: %v; stderr=%s", args, err, errOut.String())
	}
	if err != nil && env.Result == nil && env.Plan.Summary.Selected == 0 && len(env.Plan.Operations) == 0 {
		t.Fatalf("items duplicates %v: %v; stderr=%s; envelope=%+v", args, err, errOut.String(), env)
	}
	return env, errOut.String()
}

func TestItemsDuplicatesResolvePreviewWritesNothing(t *testing.T) {
	seedDuplicateResolveStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":10,"data":{"key":"K1","itemType":"journalArticle","title":"Same","DOI":"10.1234/example","collections":["C1"],"tags":[{"tag":"keep"}]}}`),
		json.RawMessage(`{"key":"K2","version":11,"data":{"key":"K2","itemType":"journalArticle","title":"Same","DOI":"10.1234/example","collections":["C2"],"tags":[{"tag":"dup"}]}}`),
	})
	srv := newDuplicateResolveTestServer(t, map[string]int{"K1": 10, "K2": 11}, map[string]map[string]any{
		"K1": {"key": "K1", "itemType": "journalArticle", "title": "Same", "DOI": "10.1234/example", "collections": []any{"C1"}, "tags": []any{map[string]any{"tag": "keep"}}},
		"K2": {"key": "K2", "itemType": "journalArticle", "title": "Same", "DOI": "10.1234/example", "collections": []any{"C2"}, "tags": []any{map[string]any{"tag": "dup"}}},
	})

	env := runItemsDuplicatesResolveTestCmd(t, srv, &rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}, "resolve", "--doi")
	if !env.OK || env.Mode != "preview" || env.Result != nil || env.Plan.Summary.Planned != 1 {
		t.Fatalf("env = %+v, want preview with one planned merge", env)
	}
	if len(env.Plan.Operations) != 1 || env.Plan.Operations[0].Kind != "duplicate_merge" || env.Plan.Operations[0].Key != "K2" {
		t.Fatalf("ops = %+v, want K2 duplicate_merge", env.Plan.Operations)
	}
	if !duplicateResolvePlanHasAdd(env.Plan.Operations[0].Changes, "collections", "C2") || !duplicateResolvePlanHasAdd(env.Plan.Operations[0].Changes, "deleted", float64(1)) {
		t.Errorf("changes = %+v, want collection merge and trash note", env.Plan.Operations[0].Changes)
	}
	if srv.patchCounts["K1"] != 0 || srv.patchCounts["K2"] != 0 {
		t.Fatalf("preview PATCH counts = master %d dup %d, want 0", srv.patchCounts["K1"], srv.patchCounts["K2"])
	}
}

func TestItemsDuplicatesResolveApplyMergesCollectionsAndTrashesDuplicate(t *testing.T) {
	seedDuplicateResolveStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":10,"data":{"key":"K1","itemType":"journalArticle","title":"Same","DOI":"10.1234/example","abstractNote":"present","collections":["C1"],"tags":[{"tag":"keep"}]}}`),
		json.RawMessage(`{"key":"K2","version":11,"data":{"key":"K2","itemType":"journalArticle","title":"Same","DOI":"10.1234/example","collections":["C2"],"tags":[{"tag":"dup"}]}}`),
	})
	srv := newDuplicateResolveTestServer(t, map[string]int{"K1": 10, "K2": 11}, map[string]map[string]any{
		"K1": {"key": "K1", "itemType": "journalArticle", "title": "Same", "DOI": "10.1234/example", "abstractNote": "present", "collections": []any{"C1"}, "tags": []any{map[string]any{"tag": "keep"}}},
		"K2": {"key": "K2", "itemType": "journalArticle", "title": "Same", "DOI": "10.1234/example", "collections": []any{"C2"}, "tags": []any{map[string]any{"tag": "dup"}}},
	})

	env := runItemsDuplicatesResolveTestCmd(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, "resolve", "--doi")
	if !env.OK || env.Mode != "apply" || env.Result == nil || env.Result.Summary.Applied != 1 || env.Result.Items[0].Status != "applied" {
		t.Fatalf("env = %+v, want one applied merge", env)
	}
	if srv.patchCounts["K1"] != 1 || srv.patchCounts["K2"] != 1 {
		t.Fatalf("PATCH counts = master %d dup %d, want 1 each", srv.patchCounts["K1"], srv.patchCounts["K2"])
	}
	if srv.objectVersions["K1"] != 10 || !slices.Equal(srv.trashRequests, []duplicateResolveTrashRequest{{objectVersion: 11, libraryVersion: 201}}) {
		t.Fatalf("master item version = %d, trash preconditions = %+v", srv.objectVersions["K1"], srv.trashRequests)
	}
	if !duplicateResolveBodyHasString(srv.patchBodies["K1"], "collections", "C1") || !duplicateResolveBodyHasString(srv.patchBodies["K1"], "collections", "C2") {
		t.Errorf("master PATCH collections = %+v, want C1+C2", srv.patchBodies["K1"])
	}
	if !duplicateResolveBodyHasTag(srv.patchBodies["K1"], "keep") || !duplicateResolveBodyHasTag(srv.patchBodies["K1"], "dup") {
		t.Errorf("master PATCH tags = %+v, want keep+dup", srv.patchBodies["K1"])
	}
	if srv.patchBodies["K2"]["deleted"] != float64(1) {
		t.Errorf("dup PATCH body = %+v, want deleted=1", srv.patchBodies["K2"])
	}
}

// Default duplicate resolution is DOI-only, with title matching opt-in warning coverage.
func TestItemsDuplicatesResolveDefaultsToDOIOnlyAndWarnsForTitle(t *testing.T) {
	for _, tt := range []struct {
		name     string
		args     []string
		wantKeys []string
		wantWarn bool
	}{
		{name: "default", args: []string{"resolve"}, wantKeys: []string{"K2"}},
		{name: "title", args: []string{"resolve", "--title"}, wantKeys: []string{"T2"}, wantWarn: true},
		{name: "doi and title", args: []string{"resolve", "--doi", "--title"}, wantKeys: []string{"K2", "T2"}, wantWarn: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			seedDuplicateResolveStore(t, []json.RawMessage{
				json.RawMessage(`{"key":"K1","version":10,"data":{"key":"K1","itemType":"journalArticle","title":"Shared DOI","DOI":"10.1234/example","collections":["C1"]}}`),
				json.RawMessage(`{"key":"K2","version":11,"data":{"key":"K2","itemType":"journalArticle","title":"Shared DOI.","DOI":"10.1234/example","collections":["C2"]}}`),
				json.RawMessage(`{"key":"T1","version":20,"data":{"key":"T1","itemType":"journalArticle","title":"Week 3","collections":["C3"]}}`),
				json.RawMessage(`{"key":"T2","version":21,"data":{"key":"T2","itemType":"journalArticle","title":"Week 3","collections":["C4"]}}`),
			})
			srv := newDuplicateResolveTestServer(t, map[string]int{}, map[string]map[string]any{})

			env, stderr := runItemsDuplicatesResolveTestCmdWithStderr(t, srv, &rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}, tt.args...)
			if !env.OK || env.Mode != "preview" {
				t.Fatalf("env = %+v, want preview", env)
			}
			if got := duplicateResolvePlanKeys(env.Plan.Operations); fmt.Sprint(got) != fmt.Sprint(tt.wantKeys) {
				t.Fatalf("plan keys = %v, want %v; ops=%+v", got, tt.wantKeys, env.Plan.Operations)
			}
			hasWarn := strings.Contains(stderr, duplicateResolveTitleWarning)
			if hasWarn != tt.wantWarn {
				t.Fatalf("stderr = %q, warning presence = %v, want %v", stderr, hasWarn, tt.wantWarn)
			}
		})
	}
}

func TestItemsDuplicatesResolveNoDuplicatesEmptyPlan(t *testing.T) {
	seedDuplicateResolveStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":1,"data":{"key":"K1","itemType":"journalArticle","title":"One","DOI":"10.1234/one"}}`),
		json.RawMessage(`{"key":"K2","version":2,"data":{"key":"K2","itemType":"journalArticle","title":"Two","DOI":"10.1234/two"}}`),
	})
	srv := newDuplicateResolveTestServer(t, map[string]int{}, map[string]map[string]any{})

	env := runItemsDuplicatesResolveTestCmd(t, srv, &rootFlags{asJSON: true, maxChanges: -1}, "resolve")
	if !env.OK || env.Mode != "preview" || env.Plan.Summary.Selected != 0 || env.Plan.Summary.Planned != 0 || len(env.Plan.Operations) != 0 {
		t.Fatalf("env = %+v, want empty preview plan", env)
	}
}

// A repeated DOI-field value is only a duplicate signal when it is a DOI. An
// import that writes the item type or a date into that column repeats the same
// text across unrelated works; resolve must not plan to trash any of them,
// while a real DOI shared in bare or URL form still merges (issue #61).
func TestItemsDuplicatesResolveIgnoresDOIFieldValuesThatAreNotDOIs(t *testing.T) {
	seedDuplicateResolveStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"A1","version":1,"data":{"key":"A1","itemType":"journalArticle","title":"Reading Atmospheres","DOI":"Article"}}`),
		json.RawMessage(`{"key":"A2","version":1,"data":{"key":"A2","itemType":"journalArticle","title":"space-dis-place","DOI":"Article"}}`),
		json.RawMessage(`{"key":"A3","version":1,"data":{"key":"A3","itemType":"journalArticle","title":"Philosophy and Revolution","DOI":"article"}}`),
		json.RawMessage(`{"key":"W1","version":1,"data":{"key":"W1","itemType":"webpage","title":"Page one","DOI":"10/10/2020"}}`),
		json.RawMessage(`{"key":"W2","version":1,"data":{"key":"W2","itemType":"webpage","title":"Page two","DOI":"10/10/2020"}}`),
		json.RawMessage(`{"key":"D1","version":1,"data":{"key":"D1","itemType":"journalArticle","title":"Same","DOI":"10.1093/isle/isr079"}}`),
		json.RawMessage(`{"key":"D2","version":1,"data":{"key":"D2","itemType":"journalArticle","title":"Same","DOI":"10.1093/ISLE/isr079"}}`),
		json.RawMessage(`{"key":"U1","version":1,"data":{"key":"U1","itemType":"journalArticle","title":"Sound","DOI":"https://doi.org/10.1162/lmj.2006.16.20"}}`),
		json.RawMessage(`{"key":"U2","version":1,"data":{"key":"U2","itemType":"journalArticle","title":"Sound","DOI":"https://doi.org/10.1162/lmj.2006.16.20"}}`),
	})
	srv := newDuplicateResolveTestServer(t, map[string]int{}, map[string]map[string]any{})

	env := runItemsDuplicatesResolveTestCmd(t, srv, &rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}, "resolve", "--doi")
	if !env.OK || env.Mode != "preview" {
		t.Fatalf("env = %+v, want preview", env)
	}
	if got := duplicateResolvePlanKeys(env.Plan.Operations); fmt.Sprint(got) != fmt.Sprint([]string{"D2", "U2"}) {
		t.Fatalf("plan keys = %v, want [D2 U2] (only the real DOI groups); ops=%+v", got, env.Plan.Operations)
	}
}

func TestDuplicateResolveRowKeysJSONPayload(t *testing.T) {
	t.Run("malformed", func(t *testing.T) {
		if _, err := duplicateResolveRowKeys(map[string]any{"keys": `["K1",`}); err == nil {
			t.Fatal("duplicateResolveRowKeys() error = nil, want malformed JSON error")
		}
	})

	t.Run("sorted", func(t *testing.T) {
		got, err := duplicateResolveRowKeys(map[string]any{"keys": `["K2","K1"]`})
		if err != nil {
			t.Fatalf("duplicateResolveRowKeys() error = %v", err)
		}
		if fmt.Sprint(got) != "[K1 K2]" {
			t.Fatalf("duplicateResolveRowKeys() = %v, want [K1 K2]", got)
		}
	})
}

func duplicateResolvePlanKeys(ops []mutation.Op) []string {
	keys := make([]string, 0, len(ops))
	for _, op := range ops {
		keys = append(keys, op.Key)
	}
	return keys
}

func duplicateResolvePlanHasAdd(changes []mutation.Change, field string, want any) bool {
	for _, change := range changes {
		if change.Field != field {
			continue
		}
		if fmt.Sprint(change.Add) == fmt.Sprint(want) {
			return true
		}
		values, ok := change.Add.([]any)
		if !ok {
			continue
		}
		for _, value := range values {
			if fmt.Sprint(value) == fmt.Sprint(want) {
				return true
			}
		}
	}
	return false
}

func duplicateResolveBodyHasString(body map[string]any, field string, want string) bool {
	values, ok := body[field].([]any)
	if !ok {
		return false
	}
	for _, value := range values {
		if got, ok := value.(string); ok && got == want {
			return true
		}
	}
	return false
}

func duplicateResolveBodyHasTag(body map[string]any, want string) bool {
	values, ok := body["tags"].([]any)
	if !ok {
		return false
	}
	for _, value := range values {
		tagObj, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if got, ok := tagObj["tag"].(string); ok && got == want {
			return true
		}
	}
	return false
}

// TestDuplicatesResolvePartialFailureIsJournaled verifies the journal keeps
// the confirmed kept-item update when the versioned trash request fails.
func TestDuplicatesResolvePartialFailureIsJournaled(t *testing.T) {
	seedDuplicateResolveStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":10,"data":{"key":"K1","itemType":"journalArticle","title":"Same","DOI":"10.1234/example","collections":["C1"],"tags":[{"tag":"keep"}]}}`),
		json.RawMessage(`{"key":"K2","version":11,"data":{"key":"K2","itemType":"journalArticle","title":"Same","DOI":"10.1234/example","collections":["C2"],"tags":[{"tag":"dup"}]}}`),
	})
	srv := newDuplicateResolveTestServer(t, map[string]int{"K1": 10, "K2": 11}, map[string]map[string]any{
		"K1": {"key": "K1", "itemType": "journalArticle", "title": "Same", "DOI": "10.1234/example", "collections": []any{"C1"}, "tags": []any{map[string]any{"tag": "keep"}}},
		"K2": {"key": "K2", "itemType": "journalArticle", "title": "Same", "DOI": "10.1234/example", "collections": []any{"C2"}, "tags": []any{map[string]any{"tag": "dup"}}},
	})
	// K1 is the merge target (most complete/DOI-bearing candidate stays master
	// deterministically here since both share a DOI and K1 sorts first); its
	// PATCH is left to succeed. The Web API rejects K2's trash request.
	srv.trashHTTPStatus = http.StatusBadRequest

	// journal_test.go:272-300 pattern: wire the real recorder and an isolated
	// HOME so this run actually appends to (and we can read back) a journal.
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })

	// rootFlags{} defaults MaxChanges to 0, which EffectiveMaxChanges/CheckGates
	// treats as a cap of zero (not "use the default"); -1 opts into the
	// package default cap instead.
	env, _, runErr := dupExecResolve(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, "resolve", "--doi")

	if runErr == nil || ExitCode(runErr) != 13 {
		t.Fatalf("err = %v, want exit 13 for a half-applied merge", runErr)
	}
	if env.OK || env.Mode != "apply" || env.Result == nil {
		t.Fatalf("env = %+v, want an apply run that is not ok", env)
	}
	if env.Result.Summary.Failed != 1 || env.Result.Summary.Applied != 0 {
		t.Fatalf("summary = %+v, want Failed=1 Applied=0", env.Result.Summary)
	}
	if len(env.Result.Items) != 1 || env.Result.Items[0].Status != "failed" {
		t.Fatalf("items = %+v, want one failure", env.Result.Items)
	}

	// The reason must say the target write landed, which sub-write failed,
	// and that this run did not trash the duplicate.
	reason, ok := env.Result.Items[0].Reason.(map[string]any)
	if !ok || reason["committed"] != true || reason["merge_target"] != "K1" || reason["duplicate"] != "K2" {
		t.Fatalf("result reason = %#v, want committed evidence naming K1 and K2", env.Result.Items[0].Reason)
	}
	message, _ := reason["message"].(string)
	for _, want := range []string{"K1", "K2", "trash", "did not trash"} {
		if !strings.Contains(message, want) {
			t.Errorf("result message = %q, want it to mention %q", message, want)
		}
	}
	if len(env.Warnings) != 1 || env.Warnings[0] != message {
		t.Fatalf("warnings = %+v, want the half-applied message surfaced as a warning", env.Warnings)
	}

	// The target update landed, but the trash request failed.
	if srv.patchCounts["K1"] != 1 || srv.patchCounts["K2"] != 1 {
		t.Fatalf("PATCH counts = master %d dup %d, want 1 each", srv.patchCounts["K1"], srv.patchCounts["K2"])
	}
	if !duplicateResolveBodyHasString(srv.patchBodies["K1"], "collections", "C2") || !duplicateResolveBodyHasTag(srv.patchBodies["K1"], "dup") {
		t.Errorf("master PATCH body = %+v, want the merged collections/tags to have landed", srv.patchBodies["K1"])
	}
	if _, dupPatched := srv.patchBodies["K2"]; dupPatched {
		t.Errorf("dup PATCH body recorded for K2, want the failed trash PATCH to have no successful body")
	}

	// A committed write must never be absent from the journal, and the
	// journal itself (not just this run's own output) must mark the merge as
	// half-applied rather than a clean duplicate_merge.
	entries, err := mutation.ListEntries(helpersTestJournalDir(t))
	if err != nil {
		t.Fatalf("list journal entries: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("journal entries = %d, want exactly 1", len(entries))
	}
	entry := entries[0]
	if entry.OK || entry.Summary.Failed != 1 {
		t.Fatalf("journal entry ok=%v summary=%+v, want a failed run with Failed=1", entry.OK, entry.Summary)
	}
	if len(entry.Ops) != 1 || entry.Ops[0].Status != "failed" || entry.Ops[0].Key != "K2" {
		t.Fatalf("journal ops = %+v, want one failed op for K2", entry.Ops)
	}
	if entry.Ops[0].Kind != duplicateResolveMergePartialKind {
		t.Fatalf("journal op kind = %q, want %q so `journal show` marks the half-applied state", entry.Ops[0].Kind, duplicateResolveMergePartialKind)
	}
	if journaled, ok := entry.Ops[0].Reason.(map[string]any); !ok || journaled["committed"] != true || journaled["merge_target"] != "K1" {
		t.Fatalf("journal reason = %#v, want the committed merge-target evidence", entry.Ops[0].Reason)
	}
}

func TestDuplicateResolveApplyFailsClosedOnZeroVersion(t *testing.T) {
	// One leg has version 0. applyDuplicateResolve should fail that leg's PATCH
	// without dispatching it, and the mutation framework should surface the
	// failure with zero PATCHes sent for the zero-version key.
	seedDuplicateResolveStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":0,"data":{"key":"K1","itemType":"journalArticle","title":"Same","DOI":"10.1234/example","collections":["C1"],"tags":[{"tag":"keep"}]}}`),
		json.RawMessage(`{"key":"K2","version":11,"data":{"key":"K2","itemType":"journalArticle","title":"Same","DOI":"10.1234/example","collections":["C2"],"tags":[{"tag":"dup"}]}}`),
	})
	srv := newDuplicateResolveTestServer(t, map[string]int{"K1": 0, "K2": 11}, map[string]map[string]any{
		"K1": {"key": "K1", "itemType": "journalArticle", "title": "Same", "DOI": "10.1234/example", "collections": []any{"C1"}, "tags": []any{map[string]any{"tag": "keep"}}},
		"K2": {"key": "K2", "itemType": "journalArticle", "title": "Same", "DOI": "10.1234/example", "collections": []any{"C2"}, "tags": []any{map[string]any{"tag": "dup"}}},
	})
	env := runItemsDuplicatesResolveTestCmd(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, "resolve", "--doi")
	if env.Result == nil || len(env.Result.Items) != 1 {
		t.Fatalf("env = %+v, want one result", env)
	}
	if env.Result.Items[0].Status != "failed" {
		t.Fatalf("status = %q, want failed (zero version must fail closed)", env.Result.Items[0].Status)
	}
	if srv.patchCounts["K1"] != 0 {
		t.Fatalf("PATCH count for K1 = %d, want 0 (no request when version is 0)", srv.patchCounts["K1"])
	}
}

func TestDuplicateResolveVersionNoPanicOnNonMapData(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("duplicateResolveVersion panicked on non-map data: %v", r)
		}
	}()
	cases := []map[string]any{
		{"data": "not a map"},
		{"data": []any{"a"}},
		{"data": nil},
		{"data": float64(42)},
		{},
		{"version": float64(5), "data": "not a map"},
	}
	for i, obj := range cases {
		got := duplicateResolveVersion(obj)
		want := 0
		// Case with top-level version 5 should return 5 even when data is malformed.
		if i == 5 {
			want = 5
		}
		if got != want {
			t.Fatalf("case %d: got %d, want %d (obj=%v)", i, got, want, obj)
		}
	}
	// Explicit: malformed data with no top-level version must be 0, not panic.
	if got := duplicateResolveVersion(map[string]any{"data": "bad"}); got != 0 {
		t.Fatalf("bad data, no version: got %d, want 0", got)
	}
}

func TestDuplicateResolveVersionNormalPath(t *testing.T) {
	tests := []struct {
		name string
		obj  map[string]any
		want int
	}{
		{"top-level float64", map[string]any{"version": float64(7), "data": map[string]any{"version": float64(3)}}, 7},
		{"fallback to data version", map[string]any{"data": map[string]any{"version": float64(9)}}, 9},
		{"top-level int", map[string]any{"version": 12, "data": map[string]any{}}, 12},
		{"data int fallback", map[string]any{"data": map[string]any{"version": 15}}, 15},
		{"json.Number top-level", map[string]any{"version": json.Number("21"), "data": map[string]any{"version": float64(1)}}, 21},
		{"json.Number fallback", map[string]any{"data": map[string]any{"version": json.Number("33")}}, 33},
		{"zero when absent", map[string]any{"data": map[string]any{}}, 0},
		{"zero when empty", map[string]any{}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := duplicateResolveVersion(tc.obj); got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}

// An unanswered trash request has its own class (exit 5), but the landed update
// of the kept item still makes the run partial.
func TestDuplicatesResolvePartialServerErrorExits13(t *testing.T) {
	seedDuplicateResolveStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":10,"data":{"key":"K1","itemType":"journalArticle","title":"Same","DOI":"10.1234/example","collections":["C1"]}}`),
		json.RawMessage(`{"key":"K2","version":11,"data":{"key":"K2","itemType":"journalArticle","title":"Same","DOI":"10.1234/example","collections":["C2"]}}`),
	})
	srv := newDuplicateResolveTestServer(t, map[string]int{"K1": 10, "K2": 11}, map[string]map[string]any{
		"K1": {"key": "K1", "itemType": "journalArticle", "title": "Same", "DOI": "10.1234/example", "collections": []any{"C1"}},
		"K2": {"key": "K2", "itemType": "journalArticle", "title": "Same", "DOI": "10.1234/example", "collections": []any{"C2"}},
	})
	srv.trashHTTPStatus = http.StatusInternalServerError
	_, _, err := dupExecResolve(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, "resolve", "--doi")
	if ExitCode(err) != 13 || srv.patchCounts["K1"] != 1 {
		t.Fatalf("exit = %d (%v) after %d kept-item updates, want 13 after 1", ExitCode(err), err, srv.patchCounts["K1"])
	}
}
