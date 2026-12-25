// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"bytes"
	"encoding/json"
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

type snapshotV3Row struct {
	key        string
	collection string
	parent     string
	tag        string
	data       string
}

type snapshotV3Fixture struct {
	mu                             sync.Mutex
	library                        int
	items                          []snapshotV3Row
	trash                          []snapshotV3Row
	collections                    []snapshotV3Row
	searches                       []snapshotV3Row
	failItemsAfter                 int
	status                         int
	mixedLibraries                 bool
	collectionPageVersion          string
	resourceLibrary                int
	versionAfterKeyRead            string // the library version once a single item was read
	keyRead                        bool
	recordedKeyEndpointUnavailable bool
	objectVersion                  int
}

const snapshotV3Base = "/users/321"

func newSnapshotV3Fixture() *snapshotV3Fixture {
	return &snapshotV3Fixture{
		library:       321,
		objectVersion: 17,
		items: []snapshotV3Row{
			{key: "ITEM2222", collection: "RUTT2222", tag: "chosen", data: `{"itemType":"book","title":"Direct","collections":["RUTT2222"],"tags":[{"tag":"chosen"}]}`},
			{key: "ITEM3333", parent: "ITEM2222", tag: "chosen", data: `{"itemType":"attachment","parentItem":"ITEM2222","tags":[{"tag":"chosen"}]}`},
			{key: "ITEM4444", parent: "ITEM3333", data: `{"itemType":"annotation","parentItem":"ITEM3333"}`},
			{key: "ITEM5555", collection: "CHLD2222", tag: "chosen", data: `{"itemType":"book","title":"Descendant collection","collections":["CHLD2222"],"tags":[{"tag":"chosen"}]}`},
			{key: "ITEM6666", collection: "RUTT2222", data: `{"itemType":"note","note":"Standalone note","collections":["RUTT2222"],"tags":[{"tag":"Chosen"}]}`},
			{key: "ITEM7777", parent: "ITEM2222", data: `{"itemType":"note","parentItem":"ITEM2222"}`},
		},
		trash: []snapshotV3Row{{key: "TRSH2222", collection: "RUTT2222", tag: "chosen", data: `{"itemType":"book","deleted":1,"collections":["RUTT2222"],"tags":[{"tag":"chosen"}]}`}},
		collections: []snapshotV3Row{
			{key: "RUTT2222", data: `{"name":"Root","parentCollection":false}`},
			{key: "NTHR2222", data: `{"name":"Other","parentCollection":false}`},
			{key: "CHLD2222", data: `{"name":"Child","parentCollection":"RUTT2222"}`},
			{key: "DEEP2222", data: `{"name":"Grandchild","parentCollection":"CHLD2222"}`},
			{key: "LEAF2222", data: `{"name":"Leaf","parentCollection":"DEEP2222"}`},
		},
		searches: []snapshotV3Row{{key: "SRCH2222", data: `{"name":"Saved","conditions":[{"condition":"collection","operator":"is","value":"RUTT2222"}]}`}},
	}
}

func (r snapshotV3Row) envelope(library, version int) json.RawMessage {
	return fmt.Appendf(nil, `{"key":%q,"version":%d,"library":{"type":"user","id":%d},"data":%s}`, r.key, version, library, r.data)
}

func (f *snapshotV3Fixture) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.status != 0 {
		http.Error(w, http.StatusText(f.status), f.status)
		return
	}
	segments := strings.SplitN(r.URL.Path, "/", 4)
	if len(segments) < 4 {
		http.NotFound(w, r)
		return
	}
	path := "/" + segments[3]
	w.Header().Set("Last-Modified-Version", "17")
	switch {
	case strings.HasPrefix(path, "/items/"):
		// A single object's header is its own version, not the library's.
		w.Header().Set("Last-Modified-Version", "3")
		f.keyRead = true
		if f.recordedKeyEndpointUnavailable {
			http.Error(w, "No endpoint found", http.StatusNotFound)
			return
		}
		for _, row := range f.items {
			if path == "/items/"+row.key {
				_, _ = w.Write(row.envelope(f.library, f.objectVersion))
				return
			}
		}
		http.NotFound(w, r)
		return
	case strings.HasPrefix(path, "/collections/") && !strings.HasSuffix(path, "/items"):
		for _, row := range f.collections {
			if path == "/collections/"+row.key {
				_, _ = w.Write(row.envelope(f.library, f.objectVersion))
				return
			}
		}
		http.NotFound(w, r)
		return
	}
	if f.keyRead && f.versionAfterKeyRead != "" {
		w.Header().Set("Last-Modified-Version", f.versionAfterKeyRead)
	}
	query := r.URL.Query()
	start, _ := strconv.Atoi(query.Get("start"))
	limit, _ := strconv.Atoi(query.Get("limit"))
	var rows []snapshotV3Row
	switch {
	case path == "/items" || strings.HasSuffix(path, "/items"):
		if f.failItemsAfter > 0 && start >= f.failItemsAfter {
			http.Error(w, "No endpoint found", http.StatusNotFound)
			return
		}
		collection := strings.TrimSuffix(strings.TrimPrefix(path, "/collections/"), "/items")
		direct := make(map[string]bool)
		if collection != "" {
			for _, row := range f.items {
				if row.collection == collection {
					direct[row.key] = true
				}
			}
		}
		for _, row := range f.items {
			if (collection == "" || direct[row.key] || direct[row.parent]) && (query.Get("tag") == "" || row.tag == query.Get("tag")) {
				rows = append(rows, row)
			}
		}
	case path == "/collections":
		if f.collectionPageVersion != "" {
			w.Header().Set("Last-Modified-Version", f.collectionPageVersion)
		}
		rows = f.collections
	case path == "/searches":
		rows = f.searches
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Total-Results", strconv.Itoa(len(rows)))
	page := make([]json.RawMessage, 0)
	for i := start; i < min(start+limit, len(rows)); i++ {
		library := f.library
		if (path == "/collections" || path == "/searches") && f.resourceLibrary != 0 {
			library = f.resourceLibrary
		}
		if f.mixedLibraries && i == 1 {
			library++
		}
		page = append(page, rows[i].envelope(library, f.objectVersion))
	}
	_ = json.NewEncoder(w).Encode(page)
}

func (f *snapshotV3Fixture) serveTest(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	return server.URL + snapshotV3Base
}

func (f *snapshotV3Fixture) seed(t *testing.T, synced ...string) {
	t.Helper()
	path := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenWithContext(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	resources := map[string][]snapshotV3Row{"items": f.items, "items-trash": f.trash, "collections": f.collections, "searches": f.searches}
	for resource, rows := range resources {
		library := f.library
		if (resource == "collections" || resource == "searches") && f.resourceLibrary != 0 {
			library = f.resourceLibrary
		}
		raw := make([]json.RawMessage, 0, len(rows))
		for _, row := range rows {
			raw = append(raw, row.envelope(library, f.objectVersion))
		}
		if _, failed, err := db.UpsertBatch(resource, raw); err != nil || failed != 0 {
			t.Fatalf("seeding %s: %d rows rejected: %v", resource, failed, err)
		}
	}
	for _, resource := range synced {
		if err := db.SaveSyncState(resource, "", len(resources[resource])); err != nil {
			t.Fatal(err)
		}
	}
}

func isolateSnapshotV3(t *testing.T, base string) {
	t.Helper()
	setMutationCLIEndpoint(t, base)
	t.Setenv("ZOTERO_HOME", t.TempDir())
	t.Setenv("ZOTERO_DATA_DIR", "")
}

func runSnapshotV3(t *testing.T, source string, args ...string) (string, string, error) {
	t.Helper()
	cmd := RootCmd()
	cmd.SetArgs(append([]string{"--data-source", source, "--json", "export", "snapshot"}, args...))
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	err := ExecuteRootInProcess(t.Context(), cmd)
	return stdout.String(), stderr.String(), err
}

func snapshotV3Manifest(t *testing.T, output string) exportLockfile {
	t.Helper()
	manifest, err := readExportLockfile(snapshotManifestPath(output))
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

func mustExportSnapshotV3(t *testing.T, source, scope string) (string, exportLockfile) {
	t.Helper()
	output := filepath.Join(t.TempDir(), "snapshot.jsonl")
	if _, _, err := runSnapshotV3(t, source, scope, "--output", output, "--page-size", "2"); err != nil {
		t.Fatalf("snapshot (%s, %s): %v", source, scope, err)
	}
	return output, snapshotV3Manifest(t, output)
}

func snapshotV3SectionKeys(section *snapshotResourceSection) []string {
	keys := make([]string, 0, len(section.Objects))
	for _, row := range section.Objects {
		keys = append(keys, exportItemKey(row))
	}
	return keys
}

func TestExportSnapshotV3WebResourcesAndCoverage(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	isolateSnapshotV3(t, fixture.serveTest(t))
	t.Setenv("ZOTERO_BASE_URL", strings.Replace(os.Getenv("ZOTERO_BASE_URL"), snapshotV3Base, "/users/999", 1))
	_, whole := mustExportSnapshotV3(t, "live", "library")
	if whole.SchemaVersion != 3 || whole.Source == nil || *whole.Source != (snapshotSource{Plane: "web", Library: "users/321", LibraryVersion: 17}) {
		t.Fatalf("manifest schema=%d source=%+v", whole.SchemaVersion, whole.Source)
	}
	for name, section := range map[string]*snapshotResourceSection{"collections": whole.Resources.Collections, "searches": whole.Resources.Searches} {
		if section.Coverage != "complete" || section.Count != len(section.Objects) || section.SHA256 == "" {
			t.Errorf("%s: %+v", name, section)
		}
	}
	if keys := snapshotV3SectionKeys(whole.Resources.Collections); !slices.Equal(keys, []string{"CHLD2222", "DEEP2222", "LEAF2222", "NTHR2222", "RUTT2222"}) {
		t.Fatalf("collection keys = %v", keys)
	}
	if keys := snapshotV3SectionKeys(whole.Resources.Searches); !slices.Equal(keys, []string{"SRCH2222"}) {
		t.Fatalf("saved searches = %v", keys)
	}
	fixture.mu.Lock()
	fixture.collections[0].data = `{"name":"Renamed","parentCollection":false}`
	fixture.mu.Unlock()
	_, renamed := mustExportSnapshotV3(t, "live", "library")
	if renamed.Resources.Collections.SHA256 == whole.Resources.Collections.SHA256 {
		t.Fatal("collection rename did not change digest")
	}
	for _, scope := range []string{"collection:RUTT2222", "collection:RUTT2222 AND tag:chosen"} {
		_, branch := mustExportSnapshotV3(t, "live", scope)
		if keys := snapshotV3SectionKeys(branch.Resources.Collections); !slices.Equal(keys, []string{"CHLD2222", "DEEP2222", "LEAF2222", "RUTT2222"}) {
			t.Errorf("%s collection keys = %v", scope, keys)
		}
		if branch.Resources.Searches.Coverage != "out_of_scope" {
			t.Errorf("%s searches = %+v", scope, branch.Resources.Searches)
		}
	}
	_, tag := mustExportSnapshotV3(t, "live", "tag:chosen")
	if tag.Resources.Collections.Coverage != "out_of_scope" || tag.Resources.Searches.Coverage != "out_of_scope" {
		t.Fatalf("tag resources = %+v / %+v", tag.Resources.Collections, tag.Resources.Searches)
	}
}

func TestExportSnapshotV3MirrorMatchesLiveItemSelection(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	live := fixture.serveTest(t)
	isolateSnapshotV3(t, live)
	fixture.seed(t, "items", "items-trash", "collections", "searches")
	zeroWire := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("mirror made a request: %s", r.URL)
		http.Error(w, "unexpected request", http.StatusBadRequest)
	}))
	t.Cleanup(zeroWire.Close)
	for _, tc := range []struct {
		scope string
		keys  []string
	}{
		{"library", []string{"ITEM2222", "ITEM3333", "ITEM4444", "ITEM5555", "ITEM6666", "ITEM7777"}},
		{"collection:RUTT2222", []string{"ITEM2222", "ITEM3333", "ITEM6666", "ITEM7777"}},
		{"tag:chosen", []string{"ITEM2222", "ITEM3333", "ITEM5555"}},
		{"tag:chosen AND collection:RUTT2222", []string{"ITEM2222", "ITEM3333"}},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			t.Setenv("ZOTERO_BASE_URL", live)
			liveFile, web := mustExportSnapshotV3(t, "live", tc.scope)
			t.Setenv("ZOTERO_BASE_URL", zeroWire.URL+snapshotV3Base)
			localFile, mirror := mustExportSnapshotV3(t, "local", tc.scope)
			if mirror.Source == nil || mirror.Source.Plane != "mirror" || mirror.Source.Library != "users/321" || mirror.Source.SyncedAt == "" {
				t.Fatalf("mirror source = %+v", mirror.Source)
			}
			if got, want := snapshotV3SortedLines(t, localFile), snapshotV3SortedLines(t, liveFile); !slices.Equal(got, want) {
				t.Fatalf("mirror lines %v != live lines %v", got, want)
			}
			var keys []string
			for _, item := range mirror.Items {
				keys = append(keys, item.Key)
			}
			if !slices.Equal(keys, tc.keys) || mirror.Resources.Collections.SHA256 != web.Resources.Collections.SHA256 || mirror.Resources.Searches.SHA256 != web.Resources.Searches.SHA256 {
				t.Fatalf("scope %s: mirror keys = %v; live and mirror resources differ: %v", tc.scope, keys, mirror.Resources)
			}
			stdout, _, err := runSnapshotV3(t, "local", "verify", snapshotManifestPath(liveFile), "--fail-on-drift")
			if err != nil {
				t.Fatalf("offline verification: %v; %s", err, stdout)
			}
		})
	}
}

func snapshotV3SortedLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	slices.Sort(lines)
	return lines
}

func TestExportSnapshotV3AutoFallbackStagingAndAuth(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	live := fixture.serveTest(t)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	isolateSnapshotV3(t, closed.URL+snapshotV3Base)
	fixture.seed(t, "items", "collections")
	output := filepath.Join(t.TempDir(), "auto.jsonl")
	_, stderr, err := runSnapshotV3(t, "auto", "--output", output)
	if err != nil || !strings.Contains(stderr, "using the local mirror") || snapshotV3Manifest(t, output).Source.Plane != "mirror" {
		t.Fatalf("fallback = %v, stderr=%s", err, stderr)
	}
	if _, _, err := runSnapshotV3(t, "live", "--output", output); err == nil || ExitCode(err) != 9 {
		t.Fatalf("unreachable live error = %v, want exit 9", err)
	}
	t.Setenv("ZOTERO_BASE_URL", live)
	fixture.mu.Lock()
	fixture.status = http.StatusForbidden
	fixture.mu.Unlock()
	if _, stderr, err := runSnapshotV3(t, "auto", "--output", output); err == nil || ExitCode(err) != 4 || strings.Contains(stderr, "using the local mirror") {
		t.Fatalf("403: error = %v, stderr=%s", err, stderr)
	}
	fixture.mu.Lock()
	fixture.status, fixture.failItemsAfter = 0, 1
	fixture.mu.Unlock()
	output = filepath.Join(t.TempDir(), "interrupted.jsonl")
	if _, stderr, err := runSnapshotV3(t, "auto", "--output", output, "--page-size", "1"); err == nil || strings.Contains(stderr, "using the local mirror") {
		t.Fatalf("fallback after staging: error = %v, stderr=%s", err, stderr)
	}
	if lines := snapshotV3SortedLines(t, snapshotPartialPath(output)); len(lines) != 1 || exportItemKey(json.RawMessage(lines[0])) != "ITEM2222" {
		t.Fatalf("interrupted staging lines = %v", lines)
	}
}

func TestExportSnapshotV3MirrorSyncCoverageAndTranslatorRefusal(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	isolateSnapshotV3(t, "http://127.0.0.1:1"+snapshotV3Base)
	fixture.seed(t, "collections")
	output := filepath.Join(t.TempDir(), "local.jsonl")
	if _, _, err := runSnapshotV3(t, "local", "--output", output); err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "zotio sync") {
		t.Fatalf("unsynced items error = %v", err)
	}
	if _, _, err := runSnapshotV3(t, "local", "--format", "bibtex", "--output", output); err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "need Zotero to render") {
		t.Fatalf("translator error = %v", err)
	}
	fixture.seed(t, "items")
	output, lf := mustExportSnapshotV3(t, "local", "library")
	if section := lf.Resources.Searches; section.Coverage != "unavailable" || section.Reason == "" || section.Count != 0 {
		t.Fatalf("unsynced searches section = %+v", section)
	}
	stdout, _, err := runSnapshotV3(t, "local", "verify", snapshotManifestPath(output), "--fail-on-drift")
	var report exportVerifyReport
	if decodeErr := json.Unmarshal([]byte(stdout), &report); err != nil || decodeErr != nil || report.Resources.Searches.Status != "not_verified" || report.Resources.Searches.Summary != nil {
		t.Fatalf("verification of unavailable searches: %v, %v, %s", err, decodeErr, stdout)
	}
}

func TestExportSnapshotV3RefusesResumeFromAnotherLibraryOrPlane(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	fixture.failItemsAfter = 1
	isolateSnapshotV3(t, fixture.serveTest(t))
	output := filepath.Join(t.TempDir(), "interrupted.jsonl")
	args := []string{"--output", output, "--page-size", "1"}
	if _, _, err := runSnapshotV3(t, "live", args...); err == nil {
		t.Fatal("expected export interruption")
	}
	paths := []string{snapshotPartialPath(output), snapshotCheckpointPath(output)}
	before := snapshotV3FileContents(t, paths)
	fixture.mu.Lock()
	fixture.library, fixture.failItemsAfter = 654, 0
	fixture.mu.Unlock()
	resumeArgs := append(args, "--resume")
	for _, tc := range []struct{ source, oldValue, newValue string }{
		{"live", "users/321", "users/654"},
		{"local", "web", "mirror"},
	} {
		if _, _, err := runSnapshotV3(t, tc.source, resumeArgs...); err == nil || !strings.Contains(err.Error(), tc.oldValue) || !strings.Contains(err.Error(), tc.newValue) {
			t.Fatalf("resume with %s: %v", tc.source, err)
		}
		if after := snapshotV3FileContents(t, paths); !slices.Equal(before, after) {
			t.Fatalf("resume with %s changed staged contents", tc.source)
		}
	}
}

func snapshotV3FileContents(t *testing.T, paths []string) []string {
	t.Helper()
	contents := make([]string, 0, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		contents = append(contents, string(data))
	}
	return contents
}

func TestExportSnapshotV3StagedManifestRefusesAnotherLibrary(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	isolateSnapshotV3(t, fixture.serveTest(t))
	output := filepath.Join(t.TempDir(), "interrupted.jsonl")
	func() {
		snapshotBetweenRenames = func() error { return fmt.Errorf("interrupted publication") }
		defer func() { snapshotBetweenRenames = nil }()
		if _, _, err := runSnapshotV3(t, "live", "--output", output); err == nil || !strings.Contains(err.Error(), "interrupted publication") {
			t.Fatalf("expected staged manifest, got %v", err)
		}
	}()
	paths := []string{output, snapshotManifestPartialPath(output), snapshotCheckpointPath(output)}
	before := snapshotV3FileContents(t, paths)
	fixture.mu.Lock()
	fixture.library = 654
	fixture.mu.Unlock()
	if _, _, err := runSnapshotV3(t, "live", "--output", output, "--resume"); err == nil || !strings.Contains(err.Error(), "users/321") || !strings.Contains(err.Error(), "users/654") {
		t.Fatalf("staged manifest recovery against another library = %v", err)
	}
	if after := snapshotV3FileContents(t, paths); !slices.Equal(before, after) {
		t.Fatal("mismatched recovery changed staged contents")
	}
	fixture.mu.Lock()
	fixture.library = 321
	fixture.mu.Unlock()
	if _, _, err := runSnapshotV3(t, "live", "--output", output, "--resume"); err != nil {
		t.Fatalf("recovery on the recorded library: %v", err)
	}
}

func TestExportSnapshotV3VerifyFreshLibraryIdentityAndResourceDrift(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	isolateSnapshotV3(t, fixture.serveTest(t))
	output, lf := mustExportSnapshotV3(t, "live", "library")
	manifest := snapshotManifestPath(output)
	if _, _, err := runSnapshotV3(t, "live", "verify", manifest, "--fail-on-drift"); err != nil {
		t.Fatalf("live verification without a mirror: %v", err)
	}
	fixture.mu.Lock()
	fixture.library = 654
	fixture.mu.Unlock()
	if _, _, err := runSnapshotV3(t, "live", "verify", manifest); err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "users/321") || !strings.Contains(err.Error(), "users/654") {
		t.Fatalf("different-library verification = %v", err)
	}
	lf.SchemaVersion, lf.Source, lf.Resources = 2, nil, nil
	legacy := filepath.Join(t.TempDir(), "v2.json")
	legacyBytes, err := json.Marshal(lf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, legacyBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runSnapshotV3(t, "live", "verify", legacy, "--fail-on-drift"); err != nil {
		t.Fatalf("version 2 item verification: %v", err)
	}
	fixture.mu.Lock()
	fixture.library = 321
	fixture.collections[0].data = `{"name":"New root name","parentCollection":false}`
	fixture.searches = nil
	fixture.mu.Unlock()
	stdout, _, err := runSnapshotV3(t, "live", "verify", manifest, "--fail-on-drift")
	if err == nil || ExitCode(err) != 11 {
		t.Fatalf("verify did not gate on a collection rename and deleted search: %v", err)
	}
	var report exportVerifyReport
	if err := json.NewDecoder(strings.NewReader(stdout)).Decode(&report); err != nil {
		t.Fatalf("decode resource drift report: %v; %s", err, stdout)
	}
	if report.Summary.Unchanged != len(fixture.items) || report.Resources.Collections.Summary.Changed != 1 || report.Resources.Searches.Summary.Removed != 1 || report.Resources.Collections.Objects[0].Key != "RUTT2222" || report.Resources.Searches.Objects[0].Key != "SRCH2222" {
		t.Fatalf("wrong resource drift report: %s", stdout)
	}
}

func TestExportSnapshotV3RefusesMixedEnvelopeLibraries(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	fixture.mixedLibraries = true
	isolateSnapshotV3(t, fixture.serveTest(t))
	output := filepath.Join(t.TempDir(), "mixed.jsonl")
	if _, _, err := runSnapshotV3(t, "live", "--output", output, "--page-size", "1"); err == nil || !strings.Contains(err.Error(), "mixed libraries users/321 and users/322") {
		t.Fatalf("mixed envelope libraries = %v", err)
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("mixed library listing published: %v", err)
	}
}
