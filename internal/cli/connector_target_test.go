// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/connector"
)

func TestConnectorTargetPaths(t *testing.T) {
	selected := connector.SelectedCollection{Targets: []connector.SelectedTarget{
		{ID: "L1", Name: "My Library", Level: 0, FilesEditable: true},
		{ID: "C1", Name: "Parent", Level: 1, FilesEditable: true},
		{ID: "C2", Name: "Child", Level: 2, FilesEditable: true},
		{ID: "C3", Name: "Sibling", Level: 1, FilesEditable: true},
	}}
	got := connectorTargetPaths(selected)
	paths := map[string]string{}
	for _, target := range got {
		paths[target.ID] = target.Path
	}
	want := map[string]string{"C1": "Parent", "C2": "Parent/Child", "C3": "Sibling"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths = %#v, want %#v", paths, want)
	}
}

// A collection whose ancestors desktop did not list in full has no path. A
// shorter one would match a different collection of that name.
func TestConnectorTargetPathsUnresolvedAncestors(t *testing.T) {
	got := connectorTargetPaths(connector.SelectedCollection{Targets: []connector.SelectedTarget{
		{ID: "L1", Name: "My Library"},
		{ID: "C1", Name: "Reading", Level: 2},
		{ID: "C2", Name: "Deeper", Level: 3},
		{ID: "C3", Name: "Top", Level: 1},
		{ID: "C4", Name: "Skipped", Level: 3},
		{ID: "C5", Name: "Child", Level: 2},
		{ID: "C6", Name: " ", Level: 1},
		{ID: "C7", Name: "Under blank", Level: 2},
		{ID: "C8", Name: "Last", Level: 1},
		{ID: "L2", Name: "Group"},
		{ID: "C9", Name: "Orphan", Level: 2},
	}})
	paths := map[string]string{}
	for _, target := range got {
		paths[target.ID] = target.Path
	}
	want := map[string]string{"C1": "", "C2": "", "C3": "Top", "C4": "", "C5": "Top/Child", "C6": "", "C7": "", "C8": "Last", "C9": ""}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths = %#v, want %#v", paths, want)
	}
}

func TestAPICollectionPaths(t *testing.T) {
	rows := []apiCollectionRow{
		collectionRow("PARENT", "Parent", nil),
		collectionRow("CHILD", "Child", "PARENT"),
		collectionRow("SIBLING", "Sibling", nil),
	}
	got := apiCollectionPaths(rows)
	want := map[string]string{"PARENT": "Parent", "CHILD": "Parent/Child", "SIBLING": "Sibling"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("paths = %#v, want %#v", got, want)
	}
}

func TestAPICollectionPathsUnresolvedParents(t *testing.T) {
	rows := []apiCollectionRow{
		collectionRow("SELF", "Self", "SELF"),
		collectionRow("A", "A", "B"),
		collectionRow("B", "B", "A"),
		collectionRow("CHILD", "Reading", "MISSING"),
		collectionRow("ROOT", "Reading", false),
	}

	got := apiCollectionPaths(rows)
	for _, key := range []string{"SELF", "A", "B", "CHILD"} {
		if got[key] != "" {
			t.Errorf("collection %s has no valid ancestry but maps to %q", key, got[key])
		}
	}
	if got["ROOT"] != "Reading" {
		t.Errorf("root path = %q, want Reading", got["ROOT"])
	}
}

func TestAPICollectionPathsSharedAncestor(t *testing.T) {
	rows := []apiCollectionRow{
		collectionRow("A", "A", nil),
		collectionRow("B", "B", "A"),
		collectionRow("C", "C", "A"),
		collectionRow("D", "D", "B"),
		collectionRow("E", "E", "C"),
	}

	got := apiCollectionPaths(rows)
	want := map[string]string{
		"A": "A",
		"B": "A/B",
		"C": "A/C",
		"D": "A/B/D",
		"E": "A/C/E",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("diamond paths = %#v, want %#v", got, want)
	}
}

func collectionRow(key, name string, parent any) apiCollectionRow {
	var row apiCollectionRow
	row.Key = key
	row.Data.Key = key
	row.Data.Name = name
	row.Data.ParentCollection = parent
	return row
}

// fakeConnectorTarget is one row of the desktop connector's target tree, kept
// separate from connector.SelectedTarget so the fixture writes the real wire
// JSON instead of round-tripping the very struct the production decoder uses.
type fakeConnectorTarget struct {
	id    string
	name  string
	level int
}

// connectorTargetFake serves both halves of the write-routing decision: the
// Zotero Web API /collections list that apiCollectionPath paginates, and the
// desktop /connector/getSelectedCollection tree that resolveConnectorTarget
// matches against.
type connectorTargetFake struct {
	srv *httptest.Server
	// collectionPages[i] holds the raw row JSON returned for start=i*100.
	collectionPages    [][]string
	collectionsStatus  int
	collectionsBody    string
	targets            []fakeConnectorTarget
	collectionRequests atomic.Int64
	connectorRequests  atomic.Int64
}

func newConnectorTargetFake(t *testing.T) *connectorTargetFake {
	t.Helper()
	fake := &connectorTargetFake{}
	fake.srv = httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(fake.srv.Close)
	return fake
}

func (f *connectorTargetFake) handle(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/users/0/collections":
		// The production collection listing is a Web API GET (client.Client.Get
		// routes /collections through do(ctx, "GET", ...)), so any other verb is
		// a request Zotero would reject and must not be answered with rows.
		if r.Method != http.MethodGet {
			http.Error(w, `{"error":"expected GET, got `+r.Method+`"}`, http.StatusMethodNotAllowed)
			return
		}
		// A paginator that never advances start would otherwise spin forever;
		// fail the request instead of hanging the test.
		if f.collectionRequests.Add(1) > 8 {
			http.Error(w, `{"error":"collection paging did not terminate"}`, http.StatusInternalServerError)
			return
		}
		if f.collectionsStatus != 0 && f.collectionsStatus != http.StatusOK {
			http.Error(w, `{"error":"denied"}`, f.collectionsStatus)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if f.collectionsBody != "" {
			_, _ = w.Write([]byte(f.collectionsBody))
			return
		}
		start, err := strconv.Atoi(r.URL.Query().Get("start"))
		if err != nil {
			http.Error(w, `{"error":"missing start parameter"}`, http.StatusBadRequest)
			return
		}
		var page []string
		if index := start / 100; index >= 0 && index < len(f.collectionPages) {
			page = f.collectionPages[index]
		}
		_, _ = w.Write([]byte("[" + strings.Join(page, ",") + "]"))
	case "/connector/getSelectedCollection":
		// connector.Client.SelectedCollection posts "{}" to this endpoint
		// (internal/connector/connector.go), and the desktop only accepts POST.
		// Answering a GET here would hide a verb regression from every routing
		// case below.
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"expected POST, got `+r.Method+`"}`, http.StatusMethodNotAllowed)
			return
		}
		f.connectorRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(selectedCollectionJSON(f.targets)))
	default:
		http.Error(w, "unexpected request "+r.URL.Path, http.StatusNotFound)
	}
}

func (f *connectorTargetFake) connectorClient() *connector.Client {
	return connector.New(f.srv.URL+"/connector", time.Second)
}

func (f *connectorTargetFake) flags(t *testing.T, connectorTarget string) *rootFlags {
	t.Helper()
	// config.Load applies ZOTERO_BASE_URL after it reads the config file, so an
	// inherited value would silently outrank configPath and point this test at
	// the operator's real Zotero desktop. ZOTIO_DEMO short-circuits Load before
	// the file is read at all, and ZOTERO_API_KEY would swap in a live
	// credential. Clear all three, following ensure_live_test.go.
	t.Setenv("ZOTIO_DEMO", "")
	t.Setenv("ZOTERO_BASE_URL", "")
	t.Setenv("ZOTERO_API_KEY", "")
	return &rootFlags{
		configPath:      testConfigFile(t, f.srv.URL+"/users/0"),
		connectorTarget: connectorTarget,
		timeout:         time.Second,
	}
}

// selectedCollectionJSON renders the desktop connector's getSelectedCollection
// payload exactly as Zotero sends it.
func selectedCollectionJSON(targets []fakeConnectorTarget) string {
	rendered := make([]string, 0, len(targets))
	for _, target := range targets {
		rendered = append(rendered, fmt.Sprintf(`{"id":%q,"name":%q,"level":%d,"filesEditable":true}`, target.id, target.name, target.level))
	}
	return `{"libraryID":1,"libraryName":"My Library","editable":true,"filesEditable":true,"id":null,"name":"My Library","targets":[` +
		strings.Join(rendered, ",") + `],"translatorMode":false}`
}

// servePersonalSelection answers getSelectedCollection for a desktop with only
// the personal library, selected, and one collection in it.
func servePersonalSelection(w http.ResponseWriter) {
	_, _ = w.Write([]byte(selectedCollectionJSON([]fakeConnectorTarget{{id: "L1", name: "My Library"}, {id: "C1", name: "Reading", level: 1}})))
}

// apiCollectionRowJSON renders one Web API collection row. Zotero reports a
// top-level collection as parentCollection:false, not null, so the fixture
// does the same.
func apiCollectionRowJSON(key, name, parentKey string) string {
	parent := "false"
	if parentKey != "" {
		parent = fmt.Sprintf("%q", parentKey)
	}
	return fmt.Sprintf(`{"key":%q,"version":1,"library":{"type":"user","id":0},"data":{"key":%q,"version":1,"name":%q,"parentCollection":%s}}`,
		key, key, name, parent)
}

// TestAPICollectionPathPaginatesCollections proves the resolver keeps paging
// past the first full page of /collections. A collection that lives on page
// two must still resolve, and its path must be joined to a parent that lives
// on page one.
func TestAPICollectionPathPaginatesCollections(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fake := newConnectorTargetFake(t)
	firstPage := make([]string, 0, 100)
	for i := range 99 {
		firstPage = append(firstPage, apiCollectionRowJSON(fmt.Sprintf("FILL%02d", i), fmt.Sprintf("Filler %02d", i), ""))
	}
	firstPage = append(firstPage, apiCollectionRowJSON("TOPKEY", "Top", ""))
	fake.collectionPages = [][]string{
		firstPage,
		{apiCollectionRowJSON("CHILDKEY", "Child", "TOPKEY")},
	}

	got, err := apiCollectionPath(t.Context(), fake.flags(t, ""), "CHILDKEY")
	if err != nil {
		t.Fatalf("apiCollectionPath returned error %v, want path %q", err, "Top/Child")
	}
	if got != "Top/Child" {
		t.Fatalf("path = %q, want %q", got, "Top/Child")
	}
	if n := fake.collectionRequests.Load(); n != 2 {
		t.Fatalf("collection requests = %d, want 2 (one full page plus the short final page)", n)
	}
}

// TestAPICollectionPathFailures pins the arms where the Web API cannot supply a
// trustworthy path. Every one must return an error, because a silent empty path
// would file the write into the desktop root.
func TestAPICollectionPathFailures(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cases := []struct {
		name    string
		setup   func(fake *connectorTargetFake)
		key     string
		wantErr string
	}{
		{
			name: "absent collection key refuses to invent a path",
			setup: func(fake *connectorTargetFake) {
				fake.collectionPages = [][]string{{apiCollectionRowJSON("TOPKEY", "Top", "")}}
			},
			key:     "GHOSTKEY",
			wantErr: `collection key GHOSTKEY was not found in the live Zotero collection list`,
		},
		{
			name: "non-2xx collection listing fails closed",
			setup: func(fake *connectorTargetFake) {
				fake.collectionsStatus = http.StatusForbidden
			},
			key:     "CHILDKEY",
			wantErr: "403",
		},
		{
			name: "undecodable collection listing fails closed",
			setup: func(fake *connectorTargetFake) {
				fake.collectionsBody = `{"collections":"not a list"}`
			},
			key:     "CHILDKEY",
			wantErr: "decoding collections for connector target resolution",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newConnectorTargetFake(t)
			tc.setup(fake)
			got, err := apiCollectionPath(t.Context(), fake.flags(t, ""), tc.key)
			if err == nil {
				t.Fatalf("apiCollectionPath = %q, want error containing %q", got, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want it to contain %q", err.Error(), tc.wantErr)
			}
			if got != "" {
				t.Fatalf("path = %q, want empty on failure", got)
			}
		})
	}
}

// TestResolveConnectorTargetRouting pins every write-routing outcome of
// resolveConnectorTarget and resolveConnectorTargetForItem: which desktop
// target a Web API collection key selects, and when the resolver must refuse
// to select one at all.
func TestResolveConnectorTargetRouting(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	nestedTree := []fakeConnectorTarget{
		{id: "L1", name: "My Library", level: 0},
		{id: "C1", name: "Top", level: 1},
		{id: "C2", name: "Child", level: 2},
		{id: "C3", name: "Sibling", level: 1},
	}
	ambiguousTree := []fakeConnectorTarget{
		{id: "L1", name: "My Library", level: 0},
		{id: "C1", name: "Top", level: 1},
		{id: "C2", name: "Child", level: 2},
		{id: "C3", name: "Top", level: 1},
		{id: "C4", name: "Child", level: 2},
	}
	// Desktop left out the level-1 parent of a nested collection named Top.
	gapTree := []fakeConnectorTarget{
		{id: "L1", name: "My Library", level: 0},
		{id: "C5", name: "Top", level: 2},
	}
	unrelatedTree := []fakeConnectorTarget{
		{id: "L1", name: "My Library", level: 0},
		{id: "C9", name: "Somewhere Else", level: 1},
	}
	collections := []string{
		apiCollectionRowJSON("TOPKEY", "Top", ""),
		apiCollectionRowJSON("CHILDKEY", "Child", "TOPKEY"),
	}

	cases := []struct {
		name string
		// viaItem selects resolveConnectorTargetForItem over resolveConnectorTarget.
		viaItem             bool
		item                map[string]any
		collectionRequested bool
		collectionKey       string
		override            string
		targets             []fakeConnectorTarget
		wantTarget          string
		wantErr             string
		// wantErrExact pins the whole diagnostic, including the remediation
		// suffix, for arms whose message is itself the contract.
		wantErrExact       string
		wantCollectionReqs int64
		wantConnectorReqs  int64
	}{
		{
			name:                "explicit --connector-target wins over the item's collection",
			viaItem:             true,
			item:                map[string]any{"collections": []any{"CHILDKEY"}},
			collectionRequested: true,
			override:            "C3",
			targets:             nestedTree,
			wantTarget:          "C3",
			wantConnectorReqs:   1, // desktop must list it
		},
		{
			name:       "no collection requested resolves no target",
			viaItem:    true,
			item:       map[string]any{"collections": []any{"CHILDKEY"}},
			targets:    nestedTree,
			wantTarget: "",
			// The selected library is read to keep the item out of a group.
			wantConnectorReqs: 1,
		},
		{
			name:                "collection requested without a key on the item fails closed",
			viaItem:             true,
			item:                map[string]any{"title": "No collections"},
			collectionRequested: true,
			targets:             nestedTree,
			wantErr:             "a destination (--to) was requested but no collection key was present on the item",
		},
		{
			name:               "unknown collection key fails before the desktop is asked",
			collectionKey:      "GHOSTKEY",
			targets:            nestedTree,
			wantErr:            "collection key GHOSTKEY was not found in the live Zotero collection list",
			wantCollectionReqs: 1,
		},
		{
			name:               "single matching desktop path selects that target",
			collectionKey:      "CHILDKEY",
			targets:            nestedTree,
			wantTarget:         "C2",
			wantCollectionReqs: 1,
			wantConnectorReqs:  1,
		},
		{
			name:                "item collection key routes through the desktop tree",
			viaItem:             true,
			item:                map[string]any{"collections": []any{"CHILDKEY"}},
			collectionRequested: true,
			targets:             nestedTree,
			wantTarget:          "C2",
			wantCollectionReqs:  1,
			wantConnectorReqs:   1,
		},
		{
			name:               "no matching desktop path refuses to file the write",
			collectionKey:      "CHILDKEY",
			targets:            unrelatedTree,
			wantErr:            `collection CHILDKEY maps to path "Top/Child", but no desktop connector target matched it`,
			wantCollectionReqs: 1,
			wantConnectorReqs:  1,
		},
		{
			name:               "a nested desktop collection without its parent is not a root collection",
			collectionKey:      "TOPKEY",
			targets:            gapTree,
			wantErr:            `collection TOPKEY maps to path "Top", but no desktop connector target matched it`,
			wantCollectionReqs: 1,
			wantConnectorReqs:  1,
		},
		{
			name:               "two desktop paths matching one collection fail closed",
			collectionKey:      "CHILDKEY",
			targets:            ambiguousTree,
			wantErrExact:       `collection CHILDKEY maps to ambiguous connector path "Top/Child" (C2, C4); pass --connector-target C<n>`,
			wantCollectionReqs: 1,
			wantConnectorReqs:  1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newConnectorTargetFake(t)
			fake.collectionPages = [][]string{collections}
			fake.targets = tc.targets
			flags := fake.flags(t, tc.override)

			var (
				got string
				err error
			)
			if tc.viaItem {
				got, err = resolveConnectorTargetForItem(context.Background(), flags, fake.connectorClient(), tc.item, tc.collectionRequested)
			} else {
				got, err = resolveConnectorTarget(context.Background(), flags, fake.connectorClient(), tc.collectionKey)
			}

			switch {
			case tc.wantErrExact != "":
				if err == nil {
					t.Fatalf("resolve returned target %q, want error %q", got, tc.wantErrExact)
				}
				if err.Error() != tc.wantErrExact {
					t.Fatalf("error = %q, want exactly %q", err.Error(), tc.wantErrExact)
				}
			case tc.wantErr != "":
				if err == nil {
					t.Fatalf("resolve returned target %q, want error containing %q", got, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %q, want it to contain %q", err.Error(), tc.wantErr)
				}
			default:
				if err != nil {
					t.Fatalf("resolve returned error %v, want target %q", err, tc.wantTarget)
				}
			}
			if got != tc.wantTarget {
				t.Fatalf("target = %q, want %q", got, tc.wantTarget)
			}
			if n := fake.collectionRequests.Load(); n != tc.wantCollectionReqs {
				t.Fatalf("collection requests = %d, want %d", n, tc.wantCollectionReqs)
			}
			if n := fake.connectorRequests.Load(); n != tc.wantConnectorReqs {
				t.Fatalf("connector requests = %d, want %d", n, tc.wantConnectorReqs)
			}
		})
	}
}

// localZoteroFake stands in for the desktop (data API and connector) and the
// Web API. Requests for 127.0.0.1:23119 are redirected to it in-process, so a
// test can use the local base URL that selects the connector route without
// ever contacting a running Zotero.
type localZoteroFake struct {
	mu          sync.Mutex
	webBase     string
	saveItems   int
	targets     []string
	webCreates  []map[string]any
	saveStatus  int // non-zero: saveItems commits, then answers this status
	saved       []map[string]any
	updateFails bool
	pingStatus  int
	existing    []string // titles of books the library held before any save
	saveLost    bool     // saveItems never makes the item visible
	selectedLib int      // desktop's selected library; 0 means the personal one
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func startLocalZoteroFake(t *testing.T) *localZoteroFake {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTIO_DEMO", "")
	t.Setenv("ZOTERO_BASE_URL", "")
	t.Setenv("ZOTERO_API_KEY", "")
	f := &localZoteroFake{}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	f.webBase = srv.URL
	transport := http.DefaultTransport
	http.DefaultTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Port() == "23119" {
			r = r.Clone(r.Context())
			r.URL.Host = strings.TrimPrefix(srv.URL, "http://")
		}
		return transport.RoundTrip(r)
	})
	oldWebBase, oldWindow := zoteroWebAPIBase, connectorCreateRecoveryWindow
	zoteroWebAPIBase, connectorCreateRecoveryWindow = srv.URL, 0
	t.Cleanup(func() {
		http.DefaultTransport = transport
		zoteroWebAPIBase, connectorCreateRecoveryWindow = oldWebBase, oldWindow
	})
	return f
}

func (f *localZoteroFake) flags(t *testing.T, via string) *rootFlags {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("base_url = \"http://127.0.0.1:23119/api/users/0\"\napi_key = \"test-key\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return &rootFlags{asJSON: true, yes: true, maxChanges: -1, via: via, timeout: time.Second, configPath: path}
}

func (f *localZoteroFake) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/connector/ping":
		if f.pingStatus != 0 {
			w.WriteHeader(f.pingStatus)
		}
	case "/connector/getSelectedCollection":
		body := selectedCollectionJSON([]fakeConnectorTarget{
			{id: "L1", name: "My Library"}, {id: "C1", name: "Team", level: 1}, {id: "C2", name: "Other", level: 1},
			{id: "L5", name: "Group"},
		})
		if f.selectedLib != 0 {
			body = strings.Replace(body, `"libraryID":1,`, fmt.Sprintf(`"libraryID":%d,`, f.selectedLib), 1)
		}
		_, _ = w.Write([]byte(body))
	case "/connector/import":
		f.saveItems++
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`[{"key":"IMPORTED","itemType":"book","title":"From File"}]`))
	case "/connector/saveItems":
		var body struct {
			Items []map[string]any `json:"items"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.saveItems++
		if !f.saveLost {
			f.saved = append(f.saved, body.Items...)
		}
		if f.saveStatus != 0 {
			http.Error(w, `{"error":"save failed"}`, f.saveStatus)
			return
		}
		w.WriteHeader(http.StatusCreated)
	case "/connector/updateSession":
		var body struct {
			Target string `json:"target"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.targets = append(f.targets, body.Target)
		if f.updateFails {
			http.Error(w, `{"error":"no"}`, http.StatusBadRequest)
		}
	case "/api/users/0/collections":
		_, _ = w.Write([]byte("[" + apiCollectionRowJSON("ABCD2345", "Team", "") + "," + apiCollectionRowJSON("EFGH2345", "Other", "") + "]"))
	case "/api/users/0/items/top":
		rows := make([]map[string]any, 0, len(f.saved))
		for _, item := range f.saved {
			rows = append(rows, map[string]any{"key": "SAVEDKEY", "data": map[string]any{
				"key": "SAVEDKEY", "title": item["title"], "itemType": item["itemType"],
				"dateAdded": time.Now().UTC().Format(time.RFC3339),
			}})
		}
		for i, title := range f.existing {
			rows = append(rows, map[string]any{"key": fmt.Sprintf("OLDITEM%d", i+2), "data": map[string]any{
				"title": title, "itemType": "book",
				"dateAdded": time.Now().UTC().Add(-30 * time.Second).Format(time.RFC3339),
			}})
		}
		_ = json.NewEncoder(w).Encode(rows)
	case "/keys/current":
		_, _ = w.Write([]byte(`{"userID":0}`))
	case "/items/new":
		_, _ = w.Write([]byte(`{"itemType":"book","title":"","collections":[],"tags":[]}`))
	case "/users/0/items":
		var items []map[string]any
		_ = json.NewDecoder(r.Body).Decode(&items)
		f.webCreates = append(f.webCreates, items...)
		_, _ = w.Write([]byte(`{"successful":{"0":{"key":"WEBKEY22"}},"success":{"0":"WEBKEY22"},"unchanged":{},"failed":{}}`))
	default:
		http.Error(w, "unexpected request "+r.URL.Path, http.StatusNotFound)
	}
}

// runItemsNew runs "items new --item-type book --stdin" with body on stdin.
func runItemsNew(flags *rootFlags, body string, args ...string) error {
	cmd := newItemsNewCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetIn(strings.NewReader(body))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(append([]string{"--item-type", "book", "--stdin"}, args...))
	return cmd.ExecuteContext(context.Background())
}

// A collection named only in the item body must file the connector create too:
// without a target the item lands in whatever collection desktop has selected,
// while zotio reports it created in the named one.
func TestItemsNewFilesBodyCollectionThroughConnector(t *testing.T) {
	fake := startLocalZoteroFake(t)
	if err := runItemsNew(fake.flags(t, "auto"), `{"title":"Body Filed","collections":["ABCD2345"]}`); err != nil {
		t.Fatalf("items new: %v", err)
	}
	if fake.saveItems != 1 || !reflect.DeepEqual(fake.targets, []string{"C1"}) {
		t.Fatalf("saveItems=%d targets=%v, want one save filed into C1", fake.saveItems, fake.targets)
	}
}

// A connector save session has one target, so an item listing two collections
// goes to the Web API, and an explicit --via connector is refused.
func TestItemsNewSeveralCollectionsAvoidsConnector(t *testing.T) {
	const body = `{"title":"Two Homes","collections":["ABCD2345","EFGH2345"]}`
	t.Run("auto uses the Web API", func(t *testing.T) {
		fake := startLocalZoteroFake(t)
		if err := runItemsNew(fake.flags(t, "auto"), body); err != nil {
			t.Fatalf("items new: %v", err)
		}
		if fake.saveItems != 0 || len(fake.webCreates) != 1 {
			t.Fatalf("saveItems=%d webCreates=%d, want one Web create only", fake.saveItems, len(fake.webCreates))
		}
		if got := fake.webCreates[0]["collections"]; !reflect.DeepEqual(got, []any{"ABCD2345", "EFGH2345"}) {
			t.Fatalf("collections = %v, want both", got)
		}
	})
	for _, yes := range []bool{false, true} {
		t.Run(fmt.Sprintf("connector refused yes=%v", yes), func(t *testing.T) {
			fake := startLocalZoteroFake(t)
			flags := fake.flags(t, "connector")
			flags.yes = yes
			err := runItemsNew(flags, body)
			if err == nil || ExitCode(err) != 2 {
				t.Fatalf("err = %v (exit %d), want usage refusal", err, ExitCode(err))
			}
			if fake.saveItems != 0 || len(fake.webCreates) != 0 {
				t.Fatalf("saveItems=%d webCreates=%d, want no write", fake.saveItems, len(fake.webCreates))
			}
		})
	}
}

// A save that errors after committing is recovered, and still has to be filed:
// otherwise --to is dropped with exit 0.
func TestItemsNewFilesRecoveredConnectorCreate(t *testing.T) {
	fake := startLocalZoteroFake(t)
	fake.saveStatus = http.StatusInternalServerError
	if err := runItemsNew(fake.flags(t, "connector"), `{"title":"Recovered"}`, "--to", "ABCD2345"); err != nil {
		t.Fatalf("items new: %v", err)
	}
	if !reflect.DeepEqual(fake.targets, []string{"C1"}) {
		t.Fatalf("updateSession targets = %v, want [C1]", fake.targets)
	}
}

// A Web create has no save targets, so --connector-target would be dropped and
// the item would land in the library root. It is refused before any write, in
// preview too.
func TestConnectorTargetRefusedOnWebRoute(t *testing.T) {
	manifest := writeImportApplyTestManifest(t, importManifest{SchemaVersion: importManifestSchemaVersion, Entries: []importManifestEntry{{
		Path: "/tmp/paper.pdf", Action: "create", Status: "resolved", Title: "Paper A",
		Item: map[string]any{"itemType": "book", "title": "Paper A"},
	}}})
	execute := func(cmd *cobra.Command, args ...string) error {
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(args)
		return cmd.ExecuteContext(context.Background())
	}
	cases := []struct {
		name, via, reason string
		desktopDown       bool
		run               func(flags *rootFlags) error
	}{
		{name: "items new --via web", via: "web", reason: "--via web", run: func(flags *rootFlags) error {
			return runItemsNew(flags, `{"title":"Targeted"}`)
		}},
		{name: "items new with desktop down", via: "auto", reason: "did not answer", desktopDown: true, run: func(flags *rootFlags) error {
			return runItemsNew(flags, `{"title":"Targeted"}`)
		}},
		{name: "import doi", via: "web", reason: "--via web", run: func(flags *rootFlags) error {
			return execute(newImportDoiCmd(flags), "10.1234/x")
		}},
		{name: "import file", via: "auto", reason: "--via connector", run: func(flags *rootFlags) error {
			bib := filepath.Join(t.TempDir(), "one.bib")
			if err := os.WriteFile(bib, []byte("@book{k, title={From File}}\n"), 0o600); err != nil {
				return err
			}
			return execute(newImportFileCmd(flags), bib)
		}},
		{name: "import apply metadata only", via: "auto", reason: "--attach-mode stored", run: func(flags *rootFlags) error {
			return execute(newImportApplyCmd(flags), manifest)
		}},
		{name: "import apply stored with desktop down", via: "auto", reason: "did not answer", desktopDown: true, run: func(flags *rootFlags) error {
			return execute(newImportApplyCmd(flags), "--attach-mode", "stored", manifest)
		}},
	}
	for _, tc := range cases {
		for _, yes := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s yes=%v", tc.name, yes), func(t *testing.T) {
				fake := startLocalZoteroFake(t)
				oldCrossRef, oldDataCite := enrichCrossRefBase, enrichDataCiteBase
				enrichCrossRefBase, enrichDataCiteBase = fake.webBase, fake.webBase
				t.Cleanup(func() { enrichCrossRefBase, enrichDataCiteBase = oldCrossRef, oldDataCite })
				if tc.desktopDown {
					fake.pingStatus = http.StatusServiceUnavailable
				}
				flags := fake.flags(t, tc.via)
				flags.yes = yes
				flags.connectorTarget = "C1"
				err := tc.run(flags)
				if err == nil || ExitCode(err) != 2 {
					t.Fatalf("err = %v (exit %d), want usage refusal", err, ExitCode(err))
				}
				if !strings.Contains(err.Error(), "--connector-target") || !strings.Contains(err.Error(), tc.reason) {
					t.Fatalf("err = %v, want it to name %q", err, tc.reason)
				}
				if fake.saveItems != 0 || len(fake.webCreates) != 0 {
					t.Fatalf("saveItems=%d webCreates=%d, want no write", fake.saveItems, len(fake.webCreates))
				}
			})
		}
	}
}

// An item with the same title and type, added minutes earlier, is never
// reported as the one this save created.
func TestConnectorCreateIgnoresItemsFromBeforeTheSave(t *testing.T) {
	cases := []struct {
		name       string
		saveStatus int
		saveLost   bool
		wantKey    string
		wantErr    string
	}{
		{name: "failed save creates nothing", saveStatus: http.StatusInternalServerError, saveLost: true, wantErr: "unresolved"},
		{name: "new item not yet visible", saveLost: true},
		{name: "failed save that did commit", saveStatus: http.StatusInternalServerError, wantKey: "SAVEDKEY"},
		{name: "saved", wantKey: "SAVEDKEY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := startLocalZoteroFake(t)
			fake.existing = []string{"Editorial"}
			fake.saveStatus, fake.saveLost = tc.saveStatus, tc.saveLost
			res, err := routeCreateItemVia(context.Background(), fake.flags(t, "connector"), "connector", nil,
				map[string]any{"title": "Editorial", "itemType": "book"}, "", false)
			if (err != nil) != (tc.wantErr != "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if res.WebKey != tc.wantKey {
				t.Fatalf("key = %q, want %q", res.WebKey, tc.wantKey)
			}
		})
	}
}

// A create that names no destination follows desktop's selection, which must
// not carry it into a group library: the connector route is personal only.
func TestUnfiledConnectorCreateStaysInPersonalLibrary(t *testing.T) {
	bib := filepath.Join(t.TempDir(), "one.bib")
	if err := os.WriteFile(bib, []byte("@book{k, title={From File}}\n"), 0o600); err != nil {
		t.Fatalf("write bib: %v", err)
	}
	commands := map[string]func(flags *rootFlags) error{
		"items new": func(flags *rootFlags) error { return runItemsNew(flags, `{"title":"Unfiled"}`) },
		"import file": func(flags *rootFlags) error {
			cmd := newImportFileCmd(flags)
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{bib})
			return cmd.ExecuteContext(context.Background())
		},
	}
	for name, run := range commands {
		for _, tc := range []struct {
			library int
			want    []string
		}{{library: 1}, {library: 5, want: []string{"L1"}}} {
			t.Run(fmt.Sprintf("%s library %d selected", name, tc.library), func(t *testing.T) {
				fake := startLocalZoteroFake(t)
				fake.selectedLib = tc.library
				flags := fake.flags(t, "connector")
				if name == "import file" && tc.library != 1 {
					// Moving imported items to another library gives them new
					// keys, so the reported ones would name erased items.
					env, err := importfileRunCommand(t, context.Background(), newImportFileCmd(flags), bib)
					if err == nil || env.Result == nil || len(env.Result.Items) != 1 {
						t.Fatalf("err = %v, result = %+v; want one refused record", err, env.Result)
					}
					if reason := fmt.Sprint(env.Result.Items[0].Reason); !strings.Contains(reason, "goes to another library") || fake.saveItems != 0 {
						t.Fatalf("reason = %s, saves = %d; want a refusal before the import", reason, fake.saveItems)
					}
					return
				}
				if err := run(flags); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if fake.saveItems != 1 || !reflect.DeepEqual(fake.targets, tc.want) {
					t.Fatalf("saves=%d targets=%v, want one save and %v", fake.saveItems, fake.targets, tc.want)
				}
			})
		}
	}
}

// A group library with a collection of the same path must not make a personal
// --to ambiguous, and a group base URL must never map into the personal tree.
func TestConnectorTargetsStayInPersonalLibrary(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fake := newConnectorTargetFake(t)
	fake.collectionPages = [][]string{{apiCollectionRowJSON("AAAAAAA2", "Reading", "")}}
	fake.targets = []fakeConnectorTarget{
		{id: "L1", name: "My Library"}, {id: "C1", name: "Reading", level: 1},
		{id: "L5", name: "Group"}, {id: "C9", name: "Reading", level: 1},
	}
	got, err := resolveConnectorTarget(context.Background(), fake.flags(t, ""), fake.connectorClient(), "AAAAAAA2")
	if err != nil || got != "C1" {
		t.Fatalf("target = %q, err = %v, want C1", got, err)
	}

	group := fake.flags(t, "")
	group.configPath = testConfigFile(t, fake.srv.URL+"/groups/5")
	if got, err := connectorLibraryRootTarget(context.Background(), group, fake.connectorClient()); err == nil {
		t.Fatalf("group base URL root target = %q, want a refusal", got)
	}
	if got, err := resolveConnectorTarget(context.Background(), group, fake.connectorClient(), "AAAAAAA2"); err == nil || !strings.Contains(err.Error(), "group library") {
		t.Fatalf("group base URL target = %q, err = %v, want a group library refusal", got, err)
	}
}

// An item listing several collections cannot go through a one-target connector
// session, even in a run with no destination. --via connector refuses it;
// --via auto takes the Web API, whose stored upload this WebDAV desktop refuses.
func TestImportApplyConnectorRefusesItemListingSeveralCollections(t *testing.T) {
	for _, via := range []string{"connector", "auto"} {
		t.Run(via, func(t *testing.T) {
			fake := startLocalZoteroFake(t)
			stubZoteroFileStorage(t, "webdav", true)
			manifest := writeImportApplyTestManifest(t, importManifest{SchemaVersion: importManifestSchemaVersion, Entries: []importManifestEntry{{
				Path: writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF)), Action: "create", Status: "resolved", Title: "Paper A",
				Item: map[string]any{"itemType": "book", "title": "Paper A", "collections": []any{"ABCD2345", "EFGH2345"}},
			}}})
			_, _, err := runImportApplyTestCmdWithFlags(t, fake.flags(t, via), []string{"--attach-mode", "stored", manifest})
			if err == nil || !strings.Contains(err.Error(), "several collections") {
				t.Fatalf("err = %v, want a refusal naming several collections", err)
			}
			if fake.saveItems != 0 || len(fake.webCreates) != 0 {
				t.Fatalf("saveItems=%d webCreates=%d, want no write", fake.saveItems, len(fake.webCreates))
			}
		})
	}
}

func TestRefuseUnlistedConnectorTarget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { servePersonalSelection(w) }))
	t.Cleanup(srv.Close)
	conn := connector.New(srv.URL+"/connector", time.Second)
	for target, listed := range map[string]bool{"C1": true, "L1": true, "C999": false} {
		got, err := resolveConnectorTargetForItem(context.Background(), &rootFlags{connectorTarget: target}, conn, nil, false)
		if listed && (err != nil || got != target) || !listed && ExitCode(err) != 2 {
			t.Errorf("%s = %q, %v; want listed=%v", target, got, err, listed)
		}
	}
}
