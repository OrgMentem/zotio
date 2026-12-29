// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// fixture-backed parity tests proving --data-source local
// reproduces the live endpoint's scoped key sets and ordering.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"zotio/internal/store"
)

// local query planner seed items in arbitrary insertion order; the local planner must sort and
// filter them independently to match the live (pre-sorted) fixtures.
var localQueryPlannerItems = []json.RawMessage{
	json.RawMessage(`{"key":"A","version":1,"data":{"key":"A","itemType":"journalArticle","title":"Beta","date":"2020","collections":["COL1"],"tags":[{"tag":"ml"}],"creators":[{"lastName":"Zhang"}]}}`),
	json.RawMessage(`{"key":"B","version":1,"data":{"key":"B","itemType":"journalArticle","title":"Alpha","date":"2022","collections":["COL1","COL2"],"tags":[{"tag":"nlp"}]}}`),
	json.RawMessage(`{"key":"C","version":1,"data":{"key":"C","itemType":"book","title":"Gamma","date":"2019","collections":["COL2"],"tags":[{"tag":"ml"}]}}`),
}

func seedLocalQueryPlannerDB(t *testing.T) {
	t.Helper()
	seedLocalQueryPlannerRows(t)
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	if err := db.SaveSyncState("items", "", len(localQueryPlannerItems)); err != nil {
		t.Fatalf("mark items synced: %v", err)
	}
}

// seedLocalQueryPlannerRows stores the planner items without a completed sync.
func seedLocalQueryPlannerRows(t *testing.T) {
	t.Helper()
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0") // unused in local mode
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", localQueryPlannerItems); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

var childrenParityItems = []json.RawMessage{
	json.RawMessage(`{"key":"P1","version":1,"data":{"key":"P1","itemType":"book","title":"Parent One","dateModified":"2026-01-01T00:00:00Z"}}`),
	json.RawMessage(`{"key":"P2","version":1,"data":{"key":"P2","itemType":"book","title":"Parent Two","dateModified":"2026-01-02T00:00:00Z"}}`),
	json.RawMessage(`{"key":"C1","version":1,"data":{"key":"C1","itemType":"attachment","title":"Alpha Attachment","parentItem":"P1","dateModified":"2026-01-03T00:00:00Z"}}`),
	json.RawMessage(`{"key":"C2","version":1,"data":{"key":"C2","itemType":"note","title":"Beta Note","parentItem":"P1","dateModified":"2026-01-04T00:00:00Z"}}`),
	json.RawMessage(`{"key":"C3","version":1,"data":{"key":"C3","itemType":"note","title":"Other Parent Note","parentItem":"P2","dateModified":"2026-01-05T00:00:00Z"}}`),
	json.RawMessage(`{"key":"T1","version":1,"data":{"key":"T1","itemType":"journalArticle","title":"Top Level","dateModified":"2026-01-06T00:00:00Z"}}`),
}

func childrenParitySeedLocalDB(t *testing.T) *rootFlags {
	t.Helper()
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0") // unused in local mode
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", childrenParityItems); err != nil {
		t.Fatalf("seed child items: %v", err)
	}
	if err := db.SaveSyncState("items", "", len(childrenParityItems)); err != nil {
		t.Fatalf("mark items synced: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return &rootFlags{dataSource: "local", noCache: true, timeout: time.Second}
}

// seedLocalParityDB seeds one resource of a throwaway mirror from raw rows.
func seedLocalParityDB(t *testing.T, resource string, rows ...string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0") // unused in local mode
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	raw := make([]json.RawMessage, len(rows))
	for i, row := range rows {
		raw[i] = json.RawMessage(row)
	}
	if _, _, err := db.UpsertBatch(resource, raw); err != nil {
		t.Fatalf("seed %s: %v", resource, err)
	}
	if err := db.SaveSyncState(resource, "", len(raw)); err != nil {
		t.Fatalf("mark %s synced: %v", resource, err)
	}
}

func assertLocalItemKeys(t *testing.T, path string, params map[string]string, want string) {
	t.Helper()
	data, _, err := resolveLocal(context.Background(), "items", false, path, params, "user_requested")
	if err != nil {
		t.Errorf("%s %v: %v", path, params, err)
		return
	}
	if got := strings.Join(itemKeysFromRawList(t, data), ","); got != want {
		t.Errorf("%s %v = %q, want %q", path, params, got, want)
	}
}

func itemKeysFromRawList(t *testing.T, data json.RawMessage) []string {
	t.Helper()
	var got []struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode item list %q: %v", string(data), err)
	}
	keys := make([]string, 0, len(got))
	for _, item := range got {
		keys = append(keys, item.Key)
	}
	return keys
}

func runItemsListKeys(t *testing.T, flags *rootFlags, args []string) []string {
	t.Helper()
	cmd := newItemsListCmd(flags)
	cmd.SetArgs(args)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("items list %v: %v", args, err)
	}
	var env struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	keys := make([]string, 0, len(env.Results))
	for _, r := range env.Results {
		keys = append(keys, r["key"].(string))
	}
	return keys
}

func equalKeys(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] { //nolint:gosec // G602: loop bounded by the len(a)==len(b) guard above; b[i] is always in range.
			return false
		}
	}
	return true
}

// TestItemsListLocalParity_ItemTypeSort asserts the live and local key order
// match for an itemType-filtered, title-sorted query.
func TestItemsListLocalParity_ItemTypeSort(t *testing.T) {
	// Live fixture returns the API's already-filtered+sorted truth: [B, A].
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[` + string(localQueryPlannerItems[1]) + `,` + string(localQueryPlannerItems[0]) + `]`))
	}))
	defer srv.Close()

	args := []string{"--item-type", "journalArticle", "--sort", "title", "--direction", "asc"}

	t.Setenv("ZOTERO_BASE_URL", srv.URL)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	liveFlags := &rootFlags{asJSON: true, dataSource: "live", noCache: true, timeout: time.Second}
	liveKeys := runItemsListKeys(t, liveFlags, args)
	if want := []string{"B", "A"}; !equalKeys(liveKeys, want) {
		t.Fatalf("live keys = %v, want %v", liveKeys, want)
	}

	seedLocalQueryPlannerDB(t)
	localFlags := &rootFlags{asJSON: true, dataSource: "local", noCache: true, timeout: time.Second}
	localKeys := runItemsListKeys(t, localFlags, args)

	if !equalKeys(localKeys, liveKeys) {
		t.Fatalf("local keys = %v, want parity with live %v", localKeys, liveKeys)
	}
}

// TestItemsListLocalParity_Tag asserts tag-scoped local results match the live
// truth (tag=ml, title asc -> [A, C]).
func TestItemsListLocalParity_Tag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[` + string(localQueryPlannerItems[0]) + `,` + string(localQueryPlannerItems[2]) + `]`))
	}))
	defer srv.Close()

	args := []string{"--tag", "ml", "--sort", "title", "--direction", "asc"}

	t.Setenv("ZOTERO_BASE_URL", srv.URL)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	liveFlags := &rootFlags{asJSON: true, dataSource: "live", noCache: true, timeout: time.Second}
	liveKeys := runItemsListKeys(t, liveFlags, args)
	if want := []string{"A", "C"}; !equalKeys(liveKeys, want) {
		t.Fatalf("live keys = %v, want %v", liveKeys, want)
	}

	seedLocalQueryPlannerDB(t)
	localFlags := &rootFlags{asJSON: true, dataSource: "local", noCache: true, timeout: time.Second}
	localKeys := runItemsListKeys(t, localFlags, args)
	if !equalKeys(localKeys, liveKeys) {
		t.Fatalf("local tag keys = %v, want parity with live %v", localKeys, liveKeys)
	}
}

// TestItemsListLocalNoMatchEmptyArray confirms an unmatched local scope returns
// an empty array, not an error (matching a live empty list).
func TestItemsListLocalNoMatchEmptyArray(t *testing.T) {
	seedLocalQueryPlannerDB(t)
	flags := &rootFlags{asJSON: true, dataSource: "local", noCache: true, timeout: time.Second}
	keys := runItemsListKeys(t, flags, []string{"--tag", "doesnotexist"})
	if len(keys) != 0 {
		t.Fatalf("expected no keys, got %v", keys)
	}
}

func TestResolveReadLocalItemsChildrenScopesToParent(t *testing.T) {
	flags := childrenParitySeedLocalDB(t)
	params := map[string]string{"sort": "title", "direction": "asc"}

	data, prov, err := resolveRead(context.Background(), nil, flags, "items", false, "/items/P1/children", params, nil)
	if err != nil {
		t.Fatalf("resolveRead children: %v", err)
	}
	if prov.Source != "local" || prov.ResourceType != "items" || !prov.Scoped {
		t.Fatalf("provenance = %+v, want scoped local items", prov)
	}
	if keys := itemKeysFromRawList(t, data); !equalKeys(keys, []string{"C1", "C2"}) {
		t.Fatalf("children keys = %v, want [C1 C2]", keys)
	}
}

func TestResolveReadLocalItemsChildrenItemTypeAndEmptyParent(t *testing.T) {
	flags := childrenParitySeedLocalDB(t)

	data, _, err := resolveRead(context.Background(), nil, flags, "items", false, "/items/P1/children", map[string]string{"itemType": "note"}, nil)
	if err != nil {
		t.Fatalf("resolveRead note children: %v", err)
	}
	if keys := itemKeysFromRawList(t, data); !equalKeys(keys, []string{"C2"}) {
		t.Fatalf("note children keys = %v, want [C2]", keys)
	}

	data, _, err = resolveRead(context.Background(), nil, flags, "items", false, "/items/NOPE/children", nil, nil)
	if err != nil {
		t.Fatalf("resolveRead unknown-parent children: %v", err)
	}
	if string(data) != "[]" {
		t.Fatalf("unknown-parent children raw JSON = %q, want []", string(data))
	}
}

func TestResolveReadLocalItemsSingleGetStillUsesID(t *testing.T) {
	flags := childrenParitySeedLocalDB(t)

	data, prov, err := resolveRead(context.Background(), nil, flags, "items", false, "/items/C1", nil, nil)
	if err != nil {
		t.Fatalf("resolveRead item get: %v", err)
	}
	if prov.Source != "local" || prov.ResourceType != "items" || prov.Scoped {
		t.Fatalf("provenance = %+v, want unscoped local items get", prov)
	}

	var got struct {
		Key  string `json:"key"`
		Data struct {
			ParentItem string `json:"parentItem"`
			ItemType   string `json:"itemType"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode item get %q: %v", string(data), err)
	}
	if got.Key != "C1" || got.Data.ParentItem != "P1" || got.Data.ItemType != "attachment" {
		t.Fatalf("item get = %#v, want C1 attachment under P1", got)
	}
}

// local base-resource reads must list all stored rows
// even when generated list commands pass isList=false.
var localBaseResourceCollections = []json.RawMessage{
	json.RawMessage(`{"key":"COL1","version":1,"data":{"key":"COL1","name":"First"}}`),
	json.RawMessage(`{"key":"COL2","version":1,"data":{"key":"COL2","name":"Second"}}`),
}

func seedLocalBaseResourceCollections(t *testing.T) *rootFlags {
	t.Helper()
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("collections", localBaseResourceCollections); err != nil {
		t.Fatalf("seed collections: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return &rootFlags{dataSource: "local", noCache: true, timeout: time.Second}
}

func TestResolveReadLocalBaseResourcePathListsCollections(t *testing.T) {
	flags := seedLocalBaseResourceCollections(t)

	data, prov, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections", nil, nil)
	if err != nil {
		t.Fatalf("resolveRead list: %v", err)
	}
	if prov.Source != "local" || prov.ResourceType != "collections" {
		t.Fatalf("provenance = %+v, want local collections", prov)
	}

	var got []struct {
		Key  string `json:"key"`
		Data struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode list %q: %v", string(data), err)
	}
	if len(got) != 2 {
		t.Fatalf("list count = %d, want 2: %v", len(got), got)
	}
	namesByKey := map[string]string{}
	for _, item := range got {
		namesByKey[item.Key] = item.Data.Name
	}
	if namesByKey["COL1"] != "First" || namesByKey["COL2"] != "Second" {
		t.Fatalf("list rows = %#v, want both seeded collections", namesByKey)
	}
}

func TestResolveReadLocalCollectionSingleItemStillUsesID(t *testing.T) {
	flags := seedLocalBaseResourceCollections(t)

	data, prov, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections/COL1", nil, nil)
	if err != nil {
		t.Fatalf("resolveRead get: %v", err)
	}
	if prov.Source != "local" || prov.ResourceType != "collections" {
		t.Fatalf("provenance = %+v, want local collections", prov)
	}

	var got struct {
		Key  string `json:"key"`
		Data struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode single %q: %v", string(data), err)
	}
	if got.Key != "COL1" || got.Data.Name != "First" {
		t.Fatalf("single item = %#v, want COL1 First", got)
	}
}
func TestResolveReadLocalTagGetUnescapesPathSegment(t *testing.T) {
	flags := seedLocalBaseResourceCollections(t)
	const tagName = "needs/review"

	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("tags", []json.RawMessage{
		json.RawMessage(`{"tag":"needs/review","meta":{"type":0}}`),
		json.RawMessage(`{"tag":"needs/review","meta":{"type":1}}`),
	}); err != nil {
		_ = db.Close()
		t.Fatalf("seed tag: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	path := replacePathParam("/tags/{tagName}", "tagName", tagName)
	data, _, err := resolveRead(context.Background(), nil, flags, "tags", false, path, nil, nil)
	if err != nil {
		t.Fatalf("resolveRead tag get: %v", err)
	}

	var got []struct {
		Tag string `json:"tag"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode tag %q: %v", string(data), err)
	}
	if len(got) != 2 || got[0].Tag != tagName || got[1].Tag != tagName {
		t.Fatalf("tags = %#v, want two typed %q rows", got, tagName)
	}
}

func TestResolveReadLocalGetRejectsMalformedEscapedPathSegment(t *testing.T) {
	flags := seedLocalBaseResourceCollections(t)

	_, _, err := resolveRead(context.Background(), nil, flags, "tags", false, "/tags/bad%2", nil, nil)
	if err == nil {
		t.Fatal("resolveRead malformed tag path returned nil error")
	}
	if !strings.Contains(err.Error(), `unescaping local tag name "bad%2"`) {
		t.Fatalf("malformed tag path error = %q, want wrapped tag-name error", err)
	}
}

func TestResolveReadLocalCollectionsTopReportsUnsupportedScope(t *testing.T) {
	flags := seedLocalBaseResourceCollections(t)

	data, _, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections/top", nil, nil)
	if err == nil {
		t.Fatalf("resolveRead collections top data = %q, want unsupported-scope error", string(data))
	}
	if ExitCode(err) != 9 || !strings.Contains(err.Error(), "top-level collections") {
		t.Fatalf("collections top error = %q, want explicit unsupported-local-scope error", err)
	}
}

var localPaginationCollections = []json.RawMessage{
	json.RawMessage(`{"key":"C1","version":1,"data":{"key":"C1","name":"First"}}`),
	json.RawMessage(`{"key":"C2","version":1,"data":{"key":"C2","name":"Second"}}`),
	json.RawMessage(`{"key":"C3","version":1,"data":{"key":"C3","name":"Third"}}`),
	json.RawMessage(`{"key":"C4","version":1,"data":{"key":"C4","name":"Fourth"}}`),
}

func seedLocalPaginationCollections(t *testing.T, rows []json.RawMessage) *rootFlags {
	t.Helper()
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0") // unused in local mode
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if len(rows) > 0 {
		if _, _, err := db.UpsertBatch("collections", rows); err != nil {
			t.Fatalf("seed collections: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return &rootFlags{dataSource: "local", noCache: true, timeout: time.Second}
}

func collectionKeysFromRawList(t *testing.T, data json.RawMessage) []string {
	t.Helper()
	var got []struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode collection list %q: %v", string(data), err)
	}
	keys := make([]string, 0, len(got))
	for _, row := range got {
		keys = append(keys, row.Key)
	}
	return keys
}

func rawMessageKeys(t *testing.T, rows []json.RawMessage) []string {
	t.Helper()
	keys := make([]string, 0, len(rows))
	for _, row := range rows {
		var got struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(row, &got); err != nil {
			t.Fatalf("decode row %q: %v", string(row), err)
		}
		keys = append(keys, got.Key)
	}
	return keys
}

func assertStringSlicesEqual(t *testing.T, got, want []string) {
	t.Helper()
	if !equalKeys(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
}

func TestResolveReadLocalCollectionsAppliesStartPagination(t *testing.T) {
	flags := seedLocalPaginationCollections(t, localPaginationCollections)

	allData, _, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections", nil, nil)
	if err != nil {
		t.Fatalf("resolveRead all collections: %v", err)
	}
	allKeys := collectionKeysFromRawList(t, allData)
	if len(allKeys) != 4 {
		t.Fatalf("unpaginated collection count = %d, want 4: %v", len(allKeys), allKeys)
	}

	data, prov, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections", map[string]string{"start": "2"}, nil)
	if err != nil {
		t.Fatalf("resolveRead start=2: %v", err)
	}
	if prov.Source != "local" || prov.ResourceType != "collections" {
		t.Fatalf("provenance = %+v, want local collections", prov)
	}

	keys := collectionKeysFromRawList(t, data)
	assertStringSlicesEqual(t, keys, allKeys[2:])
	for _, got := range keys {
		for _, skipped := range allKeys[:2] {
			if got == skipped {
				t.Fatalf("start=2 returned skipped first-page key %q: all=%v got=%v", got, allKeys, keys)
			}
		}
	}
}

func TestResolveReadLocalCollectionsStartPastEndReturnsEmptyArray(t *testing.T) {
	flags := seedLocalPaginationCollections(t, localPaginationCollections)

	data, _, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections", map[string]string{"start": "99"}, nil)
	if err != nil {
		t.Fatalf("resolveRead start past end: %v", err)
	}
	if string(data) != "[]" {
		t.Fatalf("start past end data = %q, want []", string(data))
	}
}

func TestResolveReadLocalCollectionsAppliesPagination(t *testing.T) {
	flags := seedLocalPaginationCollections(t, localPaginationCollections)

	allData, _, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections", nil, nil)
	if err != nil {
		t.Fatalf("resolveRead all collections: %v", err)
	}
	allKeys := collectionKeysFromRawList(t, allData)
	if len(allKeys) != 4 {
		t.Fatalf("unpaginated collection count = %d, want 4: %v", len(allKeys), allKeys)
	}

	tests := []struct {
		name   string
		params map[string]string
		want   []string
	}{
		{name: "limit", params: map[string]string{"limit": "2"}, want: allKeys[:2]},
		{name: "start before limit", params: map[string]string{"start": "1", "limit": "2"}, want: allKeys[1:3]},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, _, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections", tc.params, nil)
			if err != nil {
				t.Fatalf("resolveRead %v: %v", tc.params, err)
			}
			keys := collectionKeysFromRawList(t, data)
			assertStringSlicesEqual(t, keys, tc.want)
		})
	}
}

func TestResolveReadLocalCollectionsEmptyStoreStillErrors(t *testing.T) {
	flags := seedLocalPaginationCollections(t, nil)

	data, _, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections", nil, nil)
	if err == nil {
		t.Fatalf("resolveRead empty collections data = %q, want error", string(data))
	}
	if got, want := err.Error(), `no local data for "collections". Run 'zotio sync' first`; got != want {
		t.Fatalf("empty collections error = %q, want %q", got, want)
	}
}

func TestHasUnreproducibleParamsScopesGenericLocalWarnings(t *testing.T) {
	tests := []struct {
		name   string
		params map[string]string
		want   bool
	}{
		{
			name:   "pagination is reproducible",
			params: map[string]string{"limit": "2", "start": "1"},
			want:   false,
		},
		{
			name:   "format is unreproducible",
			params: map[string]string{"format": "bib"},
			want:   true,
		},
		{
			name:   "real filter is unreproducible",
			params: map[string]string{"tag": "ml"},
			want:   true,
		},
		{
			name:   "empty filter value is ignored",
			params: map[string]string{"tag": ""},
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasUnreproducibleParams(tt.params); got != tt.want {
				t.Fatalf("hasUnreproducibleParams(%v) = %v, want %v", tt.params, got, tt.want)
			}
		})
	}
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	oldStderr := os.Stderr
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		t.Fatalf("open stderr pipe: %v", err)
	}
	os.Stderr = stderrW
	t.Cleanup(func() {
		os.Stderr = oldStderr
		_ = stderrR.Close()
		_ = stderrW.Close()
	})

	fn()
	if err := stderrW.Close(); err != nil {
		t.Fatalf("close stderr pipe: %v", err)
	}
	os.Stderr = oldStderr
	stderr, err := io.ReadAll(stderrR)
	if err != nil {
		t.Fatalf("read stderr pipe: %v", err)
	}
	return string(stderr)
}

func TestResolveReadLocalItemsRejectsUnreproducibleScopes(t *testing.T) {
	seedLocalQueryPlannerDB(t)
	flags := &rootFlags{asJSON: true, dataSource: "local", noCache: true, timeout: time.Second}
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	cases := []struct {
		name   string
		params map[string]string
	}{
		{name: "since", params: map[string]string{"since": "42"}},
		{name: "format", params: map[string]string{"format": "bib"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, handled, err := resolveLocalItemList(context.Background(), db, "/items", tc.params)
			if err == nil || ExitCode(err) != 9 || !handled || data != nil {
				t.Fatalf("resolveLocalItemList = (%q, %v, %v), want handled precondition", data, handled, err)
			}
			gotData, _, gotErr := resolveRead(context.Background(), nil, flags, "items", false, "/items", tc.params, nil)
			if gotErr == nil || ExitCode(gotErr) != 9 || gotData != nil {
				t.Fatalf("resolveRead = (%q, %v), want precondition without data", gotData, gotErr)
			}
		})
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

// itemType and tag take the API search syntax, tags match ignoring case and
// accents, and a filter also reaches the children of the listed items.
func TestResolveReadLocalItemsSearchSyntax(t *testing.T) {
	seedLocalParityDB(t, "items",
		`{"key":"BOOK","data":{"key":"BOOK","itemType":"book","title":"b","dateModified":"2026-01-05T00:00:00Z","tags":[{"tag":"Read"}]}}`,
		`{"key":"ART","data":{"key":"ART","itemType":"journalArticle","title":"a","dateModified":"2026-01-04T00:00:00Z","tags":[{"tag":"todo"},{"tag":"-dash"}]}}`,
		`{"key":"ATT","data":{"key":"ATT","itemType":"attachment","parentItem":"BOOK","title":"f","dateModified":"2026-01-03T00:00:00Z","tags":[{"tag":"Éco"}]}}`,
		`{"key":"ANN","data":{"key":"ANN","itemType":"annotation","parentItem":"ATT","dateModified":"2026-01-02T00:00:00Z"}}`,
	)
	for _, tc := range []struct {
		path   string
		params map[string]string
		want   string
	}{
		{"/items", map[string]string{"itemType": "-attachment"}, "BOOK,ART"},
		{"/items", map[string]string{"itemType": "-nosuchtype"}, "BOOK,ART,ATT"},
		{"/items", map[string]string{"itemType": "nosuchtype"}, ""},
		{"/items", map[string]string{"itemType": "book", "tag": "eco"}, "ATT"},
		{"/items", map[string]string{"itemType": "BOOK || journalArticle"}, "BOOK,ART"},
		{"/items", map[string]string{"tag": "read"}, "BOOK"},
		{"/items", map[string]string{"tag": "-Read"}, "ART,ATT"},
		{"/items", map[string]string{"tag": "Read || todo"}, "BOOK,ART"},
		{"/items", map[string]string{"tag": `\-dash`}, "ART"},
		{"/items", map[string]string{"tag": "eco"}, "ATT"},
		{"/items/top", map[string]string{"tag": "eco"}, "ATT"},
		{"/items/top", map[string]string{"itemType": "annotation"}, "ANN"},
		{"/items/top", map[string]string{"itemType": "book", "tag": "todo"}, ""},
		{"/items/BOOK/children", map[string]string{"itemType": "annotation"}, "ANN"},
		{"/items/BOOK/children", map[string]string{"itemType": "-note"}, "ATT"},
	} {
		assertLocalItemKeys(t, tc.path, tc.params, tc.want)
	}
}

// --query is the desktop's titleCreatorYear quick search: substrings of title,
// publication, year and creator of top-level items, every word required.
func TestResolveReadLocalItemsQuickSearch(t *testing.T) {
	seedLocalParityDB(t, "items",
		`{"key":"AAAA2222","meta":{"parsedDate":"2021-03"},"data":{"key":"AAAA2222","itemType":"journalArticle","title":"Neuroscience of Écoute","publicationTitle":"Brain","date":"March 2021","dateModified":"2026-01-03T00:00:00Z","creators":[{"name":"Zeta Institute"}]}}`,
		`{"key":"BBBB2222","data":{"key":"BBBB2222","itemType":"book","title":"Other","abstractNote":"quokka","date":"2019","dateModified":"2026-01-02T00:00:00Z","creators":[{"firstName":"Ann","lastName":"Adams"}]}}`,
		`{"key":"CCCC2222","data":{"key":"CCCC2222","itemType":"attachment","parentItem":"AAAA2222","title":"PDF","dateModified":"2026-01-01T00:00:00Z"}}`,
	)
	for _, tc := range []struct{ query, want string }{
		{"neuro", "AAAA2222"},
		{"ecoute brain", "AAAA2222"},
		{`"of écoute"`, "AAAA2222"},
		{`"écoute of"`, ""},
		{"ann adams 2019", "BBBB2222"},
		{"zeta 2021", "AAAA2222"},
		{"ot_er", "BBBB2222"},
		{"quokka", ""},
		{"PDF", ""},
		{"CCCC2222", "CCCC2222"},
		{"CCCC2222 neuro", "CCCC2222"},
	} {
		assertLocalItemKeys(t, "/items", map[string]string{"q": tc.query}, tc.want)
	}
	assertLocalItemKeys(t, "/items/top", map[string]string{"q": "CCCC2222 neuro"}, "")

	flags := &rootFlags{dataSource: "local", noCache: true, timeout: time.Second}
	_, _, err := resolveRead(context.Background(), nil, flags, "items", false, "/items", map[string]string{"q": "quokka", "qmode": "everything"}, nil)
	if ExitCode(err) != 9 {
		t.Errorf("qmode=everything err = %v (exit %d), want exit 9", err, ExitCode(err))
	}
}

// Live collection item and tag lists include the members' child attachments and
// notes (not annotations); /top does not.
func TestResolveReadLocalCollectionIncludesChildren(t *testing.T) {
	seedLocalParityDB(t, "items",
		`{"key":"MEMBER","data":{"key":"MEMBER","itemType":"book","collections":["COLL"],"dateModified":"2026-01-04T00:00:00Z","tags":[{"tag":"own"}]}}`,
		`{"key":"PDF","data":{"key":"PDF","itemType":"attachment","parentItem":"MEMBER","dateModified":"2026-01-03T00:00:00Z","tags":[{"tag":"childtag"}]}}`,
		`{"key":"ANN","data":{"key":"ANN","itemType":"annotation","parentItem":"PDF","dateModified":"2026-01-02T00:00:00Z","tags":[{"tag":"anntag"}]}}`,
		`{"key":"GONE","data":{"key":"GONE","itemType":"note","parentItem":"MEMBER","deleted":1,"dateModified":"2026-01-01T00:00:00Z","tags":[{"tag":"gonetag"}]}}`,
	)
	assertLocalItemKeys(t, "/collections/COLL/items", nil, "MEMBER,PDF")
	assertLocalItemKeys(t, "/collections/COLL/items/top", nil, "MEMBER")

	dbPath := helpersTestDefaultDBPath(t, "zotio")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	var tags []json.RawMessage
	for _, name := range []string{"own", "childtag", "anntag", "gonetag"} {
		tags = append(tags, json.RawMessage(`{"tag":"`+name+`","meta":{"type":0,"numItems":1}}`))
	}
	_, _, seedErr := db.UpsertBatch("tags", tags)
	db.Close()
	if seedErr != nil {
		t.Fatalf("seed tags: %v", seedErr)
	}
	data, _, err := resolveLocal(context.Background(), "collections", false, "/collections/COLL/tags", nil, "user_requested")
	if err != nil {
		t.Fatalf("collection tags: %v", err)
	}
	var got []struct {
		Tag string `json:"tag"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode tags: %v", err)
	}
	if len(got) != 2 || got[0].Tag != "childtag" || got[1].Tag != "own" {
		t.Errorf("collection tags = %v, want [childtag own]", got)
	}
}

// Live answers an item read for a trashed item, so the mirror does too, and
// `items children` gets past its parent check.
func TestResolveReadLocalTrashedItemGet(t *testing.T) {
	seedLocalParityDB(t, "items-trash",
		`{"key":"TRASHED1","data":{"key":"TRASHED1","itemType":"book","title":"gone","deleted":1}}`)
	flags := &rootFlags{dataSource: "local", noCache: true, timeout: time.Second}
	data, _, err := resolveRead(context.Background(), nil, flags, "items", false, "/items/TRASHED1", nil, nil)
	if err != nil || !strings.Contains(string(data), `"TRASHED1"`) {
		t.Fatalf("get trashed item = %s, %v", data, err)
	}
	if _, err := requireParentItem(context.Background(), nil, flags, "TRASHED1"); err != nil {
		t.Errorf("requireParentItem = %v, want the trashed parent accepted", err)
	}
}

// A sort the mirror cannot reproduce is refused like --since-version, never
// answered in another order.
func TestResolveReadLocalItemsUnreproducibleSortRequiresLive(t *testing.T) {
	seedLocalQueryPlannerDB(t)
	flags := &rootFlags{dataSource: "local", noCache: true, timeout: time.Second}
	for _, field := range []string{"addedBy", "numItems"} {
		_, _, err := resolveRead(context.Background(), nil, flags, "items", false, "/items", map[string]string{"sort": field}, nil)
		if ExitCode(err) != 9 {
			t.Errorf("sort=%s err = %v (exit %d), want exit 9", field, err, ExitCode(err))
		}
	}
	// A field Zotero does not sort by either is a usage error, not a reason to
	// go live.
	for _, field := range []string{"type", "titel"} {
		_, _, err := resolveRead(context.Background(), nil, flags, "items", false, "/items", map[string]string{"sort": field}, nil)
		if ExitCode(err) != 2 {
			t.Errorf("sort=%s err = %v (exit %d), want exit 2", field, err, ExitCode(err))
		}
	}
}

func TestResolveReadLocalItemFormatRequiresLive(t *testing.T) {
	seedLocalQueryPlannerDB(t)
	flags := &rootFlags{dataSource: "local", noCache: true, timeout: time.Second}
	data, _, err := resolveRead(context.Background(), nil, flags, "items", false, "/items/MISSING1", map[string]string{"format": "bibtex"}, nil)
	if err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "--format bibtex") {
		t.Fatalf("resolveRead = (%q, %v), want the --format precondition", data, err)
	}
}

func TestResolveReadLocalCollectionItemsFormatRequiresLive(t *testing.T) {
	seedLocalQueryPlannerDB(t)
	flags := &rootFlags{asJSON: true, dataSource: "local", noCache: true, timeout: time.Second}
	data, _, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections/COL1/items", map[string]string{"format": "bib"}, nil)
	if err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "--format") || data != nil {
		t.Fatalf("resolveRead = (%q, %v), want --format precondition without data", data, err)
	}
}

func TestResolveReadLocalItemsReproducibleScopeRemainsScoped(t *testing.T) {
	seedLocalQueryPlannerDB(t)
	flags := &rootFlags{asJSON: true, dataSource: "local", noCache: true, timeout: time.Second}

	data, prov, err := resolveRead(context.Background(), nil, flags, "items", false, "/items", map[string]string{"tag": "ml"}, nil)
	if err != nil {
		t.Fatalf("resolveRead: %v", err)
	}
	if prov.Source != "local" || prov.ResourceType != "items" || !prov.Scoped {
		t.Fatalf("provenance = %+v, want scoped local items", prov)
	}
	if keys := itemKeysFromRawList(t, data); !equalKeys(keys, []string{"A", "C"}) {
		t.Fatalf("scoped keys = %v, want [A C]", keys)
	}
}

func TestPaginateLocalRowsAppliesOffsetBeforeLimit(t *testing.T) {
	rows := []json.RawMessage{
		json.RawMessage(`{"key":"A"}`),
		json.RawMessage(`{"key":"B"}`),
		json.RawMessage(`{"key":"C"}`),
		json.RawMessage(`{"key":"D"}`),
	}
	tests := []struct {
		name   string
		params map[string]string
		want   []string
	}{
		{
			name:   "start skips leading rows",
			params: map[string]string{"start": "2"},
			want:   []string{"C", "D"},
		},
		{
			name:   "limit keeps first page",
			params: map[string]string{"limit": "2"},
			want:   []string{"A", "B"},
		},
		{
			name:   "start applies before limit",
			params: map[string]string{"start": "1", "limit": "2"},
			want:   []string{"B", "C"},
		},
		{
			name:   "start past end is empty",
			params: map[string]string{"start": "99"},
			want:   []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rawMessageKeys(t, paginateLocalRows(rows, tt.params))
			assertStringSlicesEqual(t, got, tt.want)
		})
	}
}

var localTrashFixture = []json.RawMessage{
	json.RawMessage(`{"key":"TRASH1","version":3,"data":{"key":"TRASH1","itemType":"book","title":"Discarded Book","dateModified":"2026-07-01T10:00:00Z"}}`),
	json.RawMessage(`{"key":"TRASH2","version":4,"data":{"key":"TRASH2","itemType":"journalArticle","title":"Discarded Article","dateModified":"2026-07-03T10:00:00Z"}}`),
	json.RawMessage(`{"key":"TRASH3","version":5,"itemType":"note","title":"Discarded Note","dateModified":"2026-07-02T10:00:00Z"}`),
}

var (
	localItemsSyncedAt = time.Date(2026, time.July, 9, 12, 30, 0, 0, time.UTC)
	localTrashSyncedAt = time.Date(2026, time.July, 10, 15, 45, 0, 0, time.UTC)
)

func seedLocalTrashDB(t *testing.T, trash []json.RawMessage, trashSynced bool) (*rootFlags, time.Time) {
	t.Helper()
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0")
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	trashSyncedAt := localTrashSyncedAt
	// This live-items row is a regression sentinel: the old route interpreted
	// /items/trash as Get("items", "trash") and returned this payload.
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"trash","version":99,"data":{"key":"trash","itemType":"book","title":"Wrong live-items row"}}`),
	}); err != nil {
		t.Fatalf("seed items sentinel: %v", err)
	}
	if len(trash) > 0 {
		if _, _, err := db.UpsertBatch("items-trash", trash); err != nil {
			t.Fatalf("seed items-trash: %v", err)
		}
	}
	if _, err := db.DB().Exec(
		`INSERT OR REPLACE INTO sync_state(resource_type, last_cursor, last_synced_at, total_count) VALUES (?, ?, ?, ?)`,
		"items", "", localItemsSyncedAt, 1,
	); err != nil {
		t.Fatalf("seed items sync state: %v", err)
	}
	if trashSynced {
		if _, err := db.DB().Exec(
			`INSERT OR REPLACE INTO sync_state(resource_type, last_cursor, last_synced_at, total_count) VALUES (?, ?, ?, ?)`,
			"items-trash", "", trashSyncedAt, len(trash),
		); err != nil {
			t.Fatalf("seed items-trash sync state: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return &rootFlags{asJSON: true, dataSource: "local", noCache: true, timeout: time.Second}, trashSyncedAt
}

type localTrashEnvelope struct {
	Results []json.RawMessage `json:"results"`
	Meta    struct {
		Source       string `json:"source"`
		ResourceType string `json:"resource_type"`
		SyncedAt     string `json:"synced_at"`
	} `json:"meta"`
}

func runLocalTrash(t *testing.T, flags *rootFlags, args ...string) (localTrashEnvelope, error) {
	t.Helper()
	cmd := newItemsTrashCmd(flags)
	cmd.SetArgs(args)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err != nil {
		return localTrashEnvelope{}, err
	}
	var env localTrashEnvelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode trash output %q: %v", out.String(), err)
	}
	return env, nil
}

func TestItemsTrashLocalListsTrashResourceWithProvenance(t *testing.T) {
	flags, wantSyncedAt := seedLocalTrashDB(t, localTrashFixture, true)

	env, err := runLocalTrash(t, flags)
	if err != nil {
		t.Fatalf("items trash: %v", err)
	}
	keys := rawMessageKeys(t, env.Results)
	if !equalKeys(keys, []string{"TRASH2", "TRASH3", "TRASH1"}) {
		t.Fatalf("trash keys = %v, want [TRASH2 TRASH3 TRASH1]", keys)
	}
	if env.Meta.Source != "local" || env.Meta.ResourceType != "items-trash" {
		t.Fatalf("provenance = %+v, want local items-trash", env.Meta)
	}
	syncedAt, err := time.Parse(time.RFC3339, env.Meta.SyncedAt)
	if err != nil {
		t.Fatalf("parse synced_at %q: %v", env.Meta.SyncedAt, err)
	}
	if !syncedAt.Equal(wantSyncedAt) {
		t.Fatalf("synced_at = %v, want items-trash timestamp %v", syncedAt, wantSyncedAt)
	}
}

func TestItemsTrashLocalAppliesStartBeforeLimit(t *testing.T) {
	flags, _ := seedLocalTrashDB(t, localTrashFixture, true)

	page, err := runLocalTrash(t, flags, "--start", "1", "--limit", "1")
	if err != nil {
		t.Fatalf("items trash page: %v", err)
	}
	if got := rawMessageKeys(t, page.Results); !equalKeys(got, []string{"TRASH3"}) {
		t.Fatalf("paginated trash keys = %v, want [TRASH3]", got)
	}
}

func TestItemsTrashLocalPastEndWriteThroughCacheReturnsArrayWithProvenance(t *testing.T) {
	flags, _ := seedLocalTrashDB(t, localTrashFixture[:1], false)

	env, err := runLocalTrash(t, flags, "--start", "10")
	if err != nil {
		t.Fatalf("items trash past-end page: %v", err)
	}
	if env.Results == nil || len(env.Results) != 0 {
		t.Fatalf("past-end items-trash results = %q, want []", env.Results)
	}
	if env.Meta.Source != "local" || env.Meta.ResourceType != "items-trash" {
		t.Fatalf("past-end provenance = %+v, want local items-trash", env.Meta)
	}
}

func TestItemsTrashLocalEmptyStoreReturnsSyncRemediation(t *testing.T) {
	flags, _ := seedLocalTrashDB(t, nil, false)

	env, err := runLocalTrash(t, flags)
	if err == nil {
		t.Fatalf("items trash empty store results = %q, want error", env.Results)
	}
	if got, want := err.Error(), `no local data for "items-trash". Run 'zotio sync' first`; got != want {
		t.Fatalf("empty items-trash error = %q, want %q", got, want)
	}
}

func TestItemsTrashLocalSyncedEmptyReturnsArrayWithProvenance(t *testing.T) {
	flags, wantSyncedAt := seedLocalTrashDB(t, nil, true)

	env, err := runLocalTrash(t, flags)
	if err != nil {
		t.Fatalf("items trash synced empty: %v", err)
	}
	if env.Results == nil || len(env.Results) != 0 {
		t.Fatalf("synced-empty items-trash results = %q, want []", env.Results)
	}
	if env.Meta.Source != "local" || env.Meta.ResourceType != "items-trash" {
		t.Fatalf("synced-empty provenance = %+v, want local items-trash", env.Meta)
	}
	syncedAt, err := time.Parse(time.RFC3339, env.Meta.SyncedAt)
	if err != nil {
		t.Fatalf("parse synced_at %q: %v", env.Meta.SyncedAt, err)
	}
	if !syncedAt.Equal(wantSyncedAt) {
		t.Fatalf("synced_at = %v, want items-trash timestamp %v", syncedAt, wantSyncedAt)
	}
}

// TestResolveLocalItemListRejectsInvalidPagination asserts malformed and
// out-of-domain start/limit params surface validation errors.
func TestResolveLocalItemListRejectsInvalidPagination(t *testing.T) {
	seedLocalQueryPlannerDB(t)
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()

	cases := []struct {
		name   string
		params map[string]string
		want   string
	}{
		{"non-numeric start", map[string]string{"start": "abc"}, "invalid start"},
		{"non-numeric limit", map[string]string{"limit": "xyz"}, "invalid limit"},
		{"negative start", map[string]string{"start": "-1"}, `invalid start "-1": must be non-negative`},
		{"negative limit", map[string]string{"limit": "-1"}, `invalid --limit -1: must be 0 (no limit) or greater`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, handled, err := resolveLocalItemList(context.Background(), db, "/items", tc.params)
			if !handled {
				t.Fatalf("handled = false, want true for item-list path")
			}
			if err == nil {
				t.Fatalf("err = nil, want validation error (data=%q)", data)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, want it to contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestResolveReadLocalCollectionsSyncedEmptyReturnsArray(t *testing.T) {
	flags := seedLocalPaginationCollections(t, nil)
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := db.SaveSyncState("collections", "", 0); err != nil {
		_ = db.Close()
		t.Fatalf("save completed empty sync state: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	data, prov, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections", nil, nil)
	if err != nil {
		t.Fatalf("resolveRead synced-empty collections: %v", err)
	}
	if string(data) != "[]" {
		t.Fatalf("synced-empty collections data = %q, want []", string(data))
	}
	if prov.Source != "local" || prov.ResourceType != "collections" || prov.SyncedAt == nil {
		t.Fatalf("synced-empty provenance = %+v, want synchronized local collections", prov)
	}
}

func TestWriteThroughCacheStoresKeyedDetailResponse(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	const key = "DETAIL1"
	payload := json.RawMessage(`{"key":"DETAIL1","version":1,"data":{"key":"DETAIL1","itemType":"book","title":"Cached detail"}}`)

	writeThroughCacheForPath(context.Background(), nil, "items", "", payload)

	db, err := store.OpenReadOnlyContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open cached store: %v", err)
	}
	defer db.Close()
	got, err := db.Get("items", key)
	if err != nil {
		t.Fatalf("read cached detail: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("cached detail = %q, want %q", string(got), string(payload))
	}
}

var tagParityTags = []json.RawMessage{
	json.RawMessage(`{"tag":"Alpha","meta":{"type":0,"numItems":1}}`),
	json.RawMessage(`{"tag":"alphabet","meta":{"type":1,"numItems":1}}`),
	json.RawMessage(`{"tag":"Elsewhere","meta":{"type":0,"numItems":1}}`),
}

var tagParityItems = []json.RawMessage{
	json.RawMessage(`{"key":"TAG1","data":{"key":"TAG1","itemType":"book","collections":["COL1"],"tags":[{"tag":"Alpha","type":0},{"tag":"alphabet","type":1}]}}`),
	json.RawMessage(`{"key":"TAG2","data":{"key":"TAG2","itemType":"book","collections":["COL2"],"tags":[{"tag":"Elsewhere","type":0}]}}`),
}

func seedLocalTagParityDB(t *testing.T) *rootFlags {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0")
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("tags", tagParityTags); err != nil {
		_ = db.Close()
		t.Fatalf("seed tags: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", tagParityItems); err != nil {
		_ = db.Close()
		t.Fatalf("seed items: %v", err)
	}
	// COL1 must exist: collection-scoped commands verify it before reading.
	if _, _, err := db.UpsertBatch("collections", []json.RawMessage{json.RawMessage(`{"key":"COL1","version":1,"data":{"key":"COL1","name":"One"}}`)}); err != nil {
		_ = db.Close()
		t.Fatalf("seed collections: %v", err)
	}
	for _, resource := range []string{"collections", "items", "tags"} {
		if err := db.SaveSyncState(resource, "", 1); err != nil {
			_ = db.Close()
			t.Fatalf("save %s sync state: %v", resource, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	return &rootFlags{asJSON: true, dataSource: "local", noCache: true, timeout: time.Second}
}

func TestTagsListLiveLocalParityStartsWith(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tags" {
			t.Errorf("path = %q, want /tags", r.URL.Path)
		}
		if r.URL.Query().Get("q") != "Alp" || r.URL.Query().Get("qmode") != "startsWith" {
			t.Errorf("query = %q, want q=Alp&qmode=startsWith", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`[` + string(tagParityTags[0]) + `,` + string(tagParityTags[1]) + `]`))
	}))
	defer srv.Close()
	t.Setenv("ZOTERO_BASE_URL", srv.URL)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	args := []string{"--query", "Alp", "--query-mode", "startsWith", "--limit", "10"}
	liveNames, _ := runTagsListCommand(t, &rootFlags{asJSON: true, dataSource: "live", noCache: true, timeout: time.Second}, args)

	localNames, prov := runTagsListCommand(t, seedLocalTagParityDB(t), args)
	if !equalKeys(localNames, liveNames) {
		t.Fatalf("local tags = %v, want live parity %v", localNames, liveNames)
	}
	if prov.Source != "local" || prov.ResourceType != "tags" || !prov.Scoped {
		t.Fatalf("local tag provenance = %+v, want scoped local tags", prov)
	}
}

// The local desktop API ignores q/qmode, so the client-side filter must give
// the same rows the Web API (and the local mirror) give for each query mode.
func TestTagsListLiveClientFilterHonorsQueryMode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Ignore q/qmode exactly like the local API and return every tag.
		_, _ = w.Write([]byte(`[` + string(tagParityTags[0]) + `,` + string(tagParityTags[1]) + `,` + string(tagParityTags[2]) + `]`))
	}))
	defer srv.Close()
	t.Setenv("ZOTERO_BASE_URL", srv.URL)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"contains is case-insensitive substring", []string{"--query", "PHA", "--query-mode", "contains"}, []string{"Alpha", "alphabet"}},
		{"contains mid-word", []string{"--query", "HERE", "--query-mode", "contains"}, []string{"Elsewhere"}},
		{"startsWith is case-insensitive prefix", []string{"--query", "ALP", "--query-mode", "startsWith"}, []string{"Alpha", "alphabet"}},
		{"startsWith rejects mid-word", []string{"--query", "pha", "--query-mode", "startsWith"}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			liveNames, _ := runTagsListCommand(t, &rootFlags{asJSON: true, dataSource: "live", noCache: true, timeout: time.Second}, tc.args)
			if !equalKeys(liveNames, tc.want) {
				t.Fatalf("live tags = %v, want %v", liveNames, tc.want)
			}
		})
	}
}

func TestCollectionsTagsLiveLocalParity(t *testing.T) {
	routeLocalAPIToHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/users/0/collections/COL1" {
			// The existence check every collection-scoped command runs first.
			_, _ = w.Write([]byte(`{"key":"COL1","version":1,"data":{"key":"COL1","name":"One"}}`))
			return
		}
		if r.URL.Path != "/api/users/0/collections/COL1/tags" {
			t.Errorf("path = %q, want /api/users/0/collections/COL1/tags", r.URL.Path)
		}
		if r.URL.Query().Get("q") != "Al" || r.URL.Query().Get("qmode") != "startsWith" {
			t.Errorf("query = %q, want q=Al&qmode=startsWith", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`[` + string(tagParityTags[0]) + `,` + string(tagParityTags[1]) + `]`))
	}))
	args := []string{"COL1", "--query", "Al", "--query-mode", "startsWith"}
	liveNames, _ := runCollectionsTagsCommand(t, &rootFlags{asJSON: true, dataSource: "live", noCache: true, timeout: time.Second}, args)

	localNames, prov := runCollectionsTagsCommand(t, seedLocalTagParityDB(t), args)
	if !equalKeys(localNames, liveNames) {
		t.Fatalf("local collection tags = %v, want live parity %v", localNames, liveNames)
	}
	if prov.Source != "local" || prov.ResourceType != "tags" || !prov.Scoped {
		t.Fatalf("local collection-tag provenance = %+v, want scoped local tags", prov)
	}
}

func TestResolveLocalCollectionTagsRequiresItemsHydration(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("tags", []json.RawMessage{
		json.RawMessage(`{"tag":"Known","meta":{"type":0}}`),
	}); err != nil {
		_ = db.Close()
		t.Fatalf("seed tags: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	flags := &rootFlags{dataSource: "local"}
	if _, _, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections/COL1/tags", nil, nil); err == nil ||
		!strings.Contains(err.Error(), `no local data for "items"`) {
		t.Fatalf("collection tags without items error = %v, want items hydration error", err)
	}

	db, err = store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	if err := db.SaveSyncState("items", "", 0); err != nil {
		_ = db.Close()
		t.Fatalf("save empty items sync: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close synced store: %v", err)
	}
	data, prov, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections/COL1/tags", nil, nil)
	if err != nil {
		t.Fatalf("collection tags after empty items sync: %v", err)
	}
	if string(data) != "[]" || !prov.Scoped {
		t.Fatalf("completed empty collection tags = %q, provenance=%+v, want scoped []", data, prov)
	}
}

func TestParseTagListPathRejectsEmptyCollectionKey(t *testing.T) {
	if _, handled, err := parseTagListPath("/collections//tags"); !handled || err == nil {
		t.Fatalf("empty collection path = handled %v, err %v; want handled error", handled, err)
	}
}

func runTagsListCommand(t *testing.T, flags *rootFlags, args []string) ([]string, DataProvenance) {
	t.Helper()
	cmd := newTagsListCmd(flags)
	cmd.SetArgs(args)
	return runTagCommand(t, cmd)
}

func runCollectionsTagsCommand(t *testing.T, flags *rootFlags, args []string) ([]string, DataProvenance) {
	t.Helper()
	cmd := newCollectionsTagsCmd(flags)
	cmd.SetArgs(args)
	return runTagCommand(t, cmd)
}

func runTagCommand(t *testing.T, cmd interface {
	Execute() error
	SetOut(io.Writer)
	SetErr(io.Writer)
}) ([]string, DataProvenance) {
	t.Helper()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("tag command: %v", err)
	}
	var env struct {
		Results []struct {
			Tag string `json:"tag"`
		} `json:"results"`
		Meta DataProvenance `json:"meta"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode tag output %q: %v", out.String(), err)
	}
	names := make([]string, 0, len(env.Results))
	for _, tag := range env.Results {
		names = append(names, tag.Tag)
	}
	return names, env.Meta
}

// localSubcollectionTree is a two-level tree plus a sibling root, so a planner
// that ignored parentCollection would return the sibling and fail visibly.
var localSubcollectionTree = []json.RawMessage{
	json.RawMessage(`{"key":"ROOT","version":1,"data":{"key":"ROOT","name":"Root","parentCollection":false}}`),
	json.RawMessage(`{"key":"KIDB","version":2,"data":{"key":"KIDB","name":"Beta","parentCollection":"ROOT"}}`),
	json.RawMessage(`{"key":"KIDA","version":3,"data":{"key":"KIDA","name":"Alpha","parentCollection":"ROOT"}}`),
	json.RawMessage(`{"key":"GRAND","version":4,"data":{"key":"GRAND","name":"Grandchild","parentCollection":"KIDA"}}`),
	json.RawMessage(`{"key":"OTHER","version":5,"data":{"key":"OTHER","name":"Other root","parentCollection":false}}`),
}

func seedLocalSubcollectionTree(t *testing.T) *rootFlags {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0") // unused in local mode
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("collections", localSubcollectionTree); err != nil {
		t.Fatalf("seed collections: %v", err)
	}
	if err := db.SaveSyncState("collections", "", len(localSubcollectionTree)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return &rootFlags{dataSource: "local", noCache: true, timeout: time.Second}
}

func TestLocalSubcollectionsRequireMoreThanCachedParent(t *testing.T) {
	db, err := store.OpenWithContext(t.Context(), filepath.Join(t.TempDir(), "mirror.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, _, err := db.UpsertBatch("collections", []json.RawMessage{json.RawMessage(`{"key":"ROOT","data":{"name":"Parent"}}`)}); err != nil {
		t.Fatal(err)
	}
	_, _, err = resolveLocalCollectionChildren(t.Context(), db, "/collections/ROOT/collections", nil)
	if ExitCode(err) != 9 {
		t.Fatalf("cached parent: got %v, want exit 9", err)
	}
}

func localSubcollectionKeys(t *testing.T, data json.RawMessage) []string {
	t.Helper()
	var rows []struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		t.Fatalf("decode subcollections %q: %v", string(data), err)
	}
	keys := make([]string, 0, len(rows))
	for _, row := range rows {
		keys = append(keys, row.Key)
	}
	return keys
}

// TestResolveReadLocalSubcollectionsReproducesChildScope covers the planner
// added for /collections/{key}/collections. Before it existed, the generic
// fallback read the trailing "collections" segment as a collection key and
// reported the resource missing, so no recursive local collection walk was
// possible at all.
func TestResolveReadLocalSubcollectionsReproducesChildScope(t *testing.T) {
	flags := seedLocalSubcollectionTree(t)

	data, prov, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections/ROOT/collections", nil, nil)
	if err != nil {
		t.Fatalf("resolveRead subcollections: %v", err)
	}
	if prov.Source != "local" || prov.ResourceType != "collections" || !prov.Scoped {
		t.Fatalf("provenance = %+v, want a scoped local collections read", prov)
	}
	// Ordered by name, so the walk is reproducible run to run.
	if got := localSubcollectionKeys(t, data); !reflect.DeepEqual(got, []string{"KIDA", "KIDB"}) {
		t.Fatalf("children of ROOT = %v, want [KIDA KIDB] ordered by name", got)
	}

	grandchildren, _, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections/KIDA/collections", nil, nil)
	if err != nil {
		t.Fatalf("resolveRead grandchildren: %v", err)
	}
	if got := localSubcollectionKeys(t, grandchildren); !reflect.DeepEqual(got, []string{"GRAND"}) {
		t.Fatalf("children of KIDA = %v, want [GRAND]", got)
	}
}

// A leaf collection has no children, which is a valid answer and must not be
// confused with an unsynced mirror. The tree is seeded here, so the empty list
// is the honest result.
func TestResolveReadLocalSubcollectionsEmptyLeafIsNotAnError(t *testing.T) {
	flags := seedLocalSubcollectionTree(t)

	data, _, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections/GRAND/collections", nil, nil)
	if err != nil {
		t.Fatalf("resolveRead leaf subcollections: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != "[]" {
		t.Fatalf("leaf subcollections = %q, want []", got)
	}
}

func TestResolveReadLocalSubcollectionsPaginateAndRejectUnsupportedParams(t *testing.T) {
	flags := seedLocalSubcollectionTree(t)

	data, _, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections/ROOT/collections", map[string]string{"limit": "1"}, nil)
	if err != nil {
		t.Fatalf("resolveRead limit=1: %v", err)
	}
	if got := localSubcollectionKeys(t, data); !reflect.DeepEqual(got, []string{"KIDA"}) {
		t.Fatalf("limit=1 children = %v, want [KIDA]", got)
	}

	data, _, err = resolveRead(context.Background(), nil, flags, "collections", false, "/collections/ROOT/collections", map[string]string{"start": "1"}, nil)
	if err != nil {
		t.Fatalf("resolveRead start=1: %v", err)
	}
	if got := localSubcollectionKeys(t, data); !reflect.DeepEqual(got, []string{"KIDB"}) {
		t.Fatalf("start=1 children = %v, want [KIDB]", got)
	}

	// An unreproducible filter must fail loudly rather than return the full
	// child list as if the filter had been applied.
	if _, _, err := resolveRead(context.Background(), nil, flags, "collections", false, "/collections/ROOT/collections", map[string]string{"since": "40"}, nil); err == nil {
		t.Fatal("resolveRead with ?since returned no error; an unapplied filter must refuse")
	}
}

// A keyed read missing from a synced mirror is not-found (exit 3); an absent
// or never-synced mirror is the synced_store precondition (exit 9).
func TestResolveLocalKeyedReadExitCodes(t *testing.T) {
	seedLocalQueryPlannerRows(t)
	flags := &rootFlags{dataSource: "local", noCache: true, timeout: time.Second}

	// Items rows exist but no sync completed: the mirror cannot answer.
	_, _, err := resolveRead(context.Background(), nil, flags, "items", false, "/items/MISSING1", nil, nil)
	if err == nil || ExitCode(err) != 9 {
		t.Fatalf("unsynced mirror err = %v (exit %d), want exit 9", err, ExitCode(err))
	}

	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := db.SaveSyncState("items", "", 3); err != nil {
		_ = db.Close()
		t.Fatalf("save sync state: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	_, _, err = resolveRead(context.Background(), nil, flags, "items", false, "/items/MISSING1", nil, nil)
	if err == nil || ExitCode(err) != 3 {
		t.Fatalf("synced mirror missing key err = %v (exit %d), want exit 3", err, ExitCode(err))
	}

	// Mirror file absent entirely.
	t.Setenv("HOME", t.TempDir())
	_, _, err = resolveRead(context.Background(), nil, flags, "items", false, "/items/MISSING1", nil, nil)
	if err == nil || ExitCode(err) != 9 {
		t.Fatalf("absent mirror err = %v (exit %d), want exit 9", err, ExitCode(err))
	}
}

// Every schema command labels its read "schema" whichever endpoint it reads, so
// the mirror must answer from that endpoint's own rows.
func TestResolveReadLocalSchema(t *testing.T) {
	seedLocalParityDB(t, "schema", `{"itemType":"book","localized":"Book"}`)
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.UpsertBatch("schema-item-fields", []json.RawMessage{json.RawMessage(`{"field":"title","localized":"Title"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertKeyed("schema-item-type-fields", []string{"book"}, []json.RawMessage{json.RawMessage(`[{"field":"ISBN"}]`)}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	flags := &rootFlags{dataSource: "local", noCache: true, timeout: time.Second}
	for _, tc := range []struct {
		path     string
		itemType string
		want     string
	}{
		{"/itemTypes", "", `"book"`},
		{"/itemFields", "", `"title"`},
		{"/itemTypeFields", "book", `"ISBN"`},
		{"/itemTypeFields", "map", ""},
		{"/itemTypeCreatorTypes", "book", ""},
		{"/creatorFields", "", ""},
	} {
		// The template command passes isList, the schema commands do not.
		for _, isList := range []bool{false, true} {
			data, _, err := resolveRead(context.Background(), nil, flags, "schema", isList, tc.path, map[string]string{"itemType": tc.itemType}, nil)
			if tc.want == "" {
				if err == nil || ExitCode(err) != 9 {
					t.Errorf("%s %s: got %s, %v; want exit 9 for rows never mirrored", tc.path, tc.itemType, data, err)
				}
				continue
			}
			var rows []map[string]any
			if err != nil || json.Unmarshal(data, &rows) != nil || len(rows) != 1 || !strings.Contains(string(data), tc.want) {
				t.Errorf("%s %s = %s, %v; want one row with %s", tc.path, tc.itemType, data, err, tc.want)
			}
		}
	}

	// Once that resource has synced, a type it lacks does not exist.
	if db, err = store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio")); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveSyncState("schema-item-type-fields", "", 1); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_, _, err = resolveRead(context.Background(), nil, flags, "schema", false, "/itemTypeFields", map[string]string{"itemType": "nosuchtype"}, nil)
	if err == nil || ExitCode(err) != 3 {
		t.Errorf("unknown item type: %v (exit %d), want exit 3", err, ExitCode(err))
	}
}

// A group run reads the group's own mirror, so the advice must sync that one.
func TestLocalReadAdviceNamesTheGroup(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	saved := activeGroupIDLocked()
	t.Cleanup(func() { setActiveGroupID(saved) })
	for group, want := range map[string]string{"": "'zotio sync'", "4711": "'zotio sync --group 4711'"} {
		setActiveGroupID(group)
		_, _, err := resolveLocal(context.Background(), "items", false, "/items", nil, "user_requested")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("group %q: error = %v, want it to name %s", group, err, want)
		}
	}
}
