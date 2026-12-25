// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"zotio/internal/store"
)

const webTagVersion = 5107

type webPagingTag struct {
	Name    string         `json:"tag"`
	Meta    map[string]int `json:"meta"`
	Version int            `json:"-"`
}

type webTagRequest struct {
	start, limit, since int
}

type webTagPlane struct {
	mu          sync.Mutex
	rows        []webPagingTag
	version     int
	moveAt      int // nonzero offset where the library version changes
	itemAt      int // nonzero offset where an item row replaces the tag page
	pageCap     int
	emptyHead   int // number of initial tag-page requests to answer with []
	emptyAll    bool
	itemTagged  bool
	strictTotal string
	failProbe   bool
	probes      []string
	requests    []webTagRequest
	paths       []string
}

func newTagPlaneFixture(rows int) *webTagPlane {
	p := &webTagPlane{version: webTagVersion}
	for i := range rows {
		p.rows = append(p.rows, webPagingTag{
			Name:    fmt.Sprintf("tag-%03d", i),
			Meta:    map[string]int{"type": 0, "numItems": 1},
			Version: webTagVersion,
		})
	}
	return p
}

func newWebTagPlane(t *testing.T, rows int) (*webTagPlane, string) {
	t.Helper()
	p := newTagPlaneFixture(rows)
	srv := httptest.NewServer(http.HandlerFunc(p.serveHTTP))
	t.Cleanup(srv.Close)
	return p, srv.URL + "/users/902"
}

func (p *webTagPlane) serveHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.Method != http.MethodGet {
		http.Error(w, "expected a GET", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	p.paths = append(p.paths, r.URL.Path)
	path := strings.TrimPrefix(r.URL.Path, "/proxy")
	switch path {
	case "/users/902/tags", "/api/users/0/tags", "/api/users/0/collections/CLCTAB23/tags",
		"/groups/345/collections/CLCTAB23/items/tags", "/groups/345/collections/CLCTAB23/tags",
		"/users/902/collections/CLCTAB23/items/tags", "/users/902/collections/CLCTAB23/tags":
		q := r.URL.Query()
		start, _ := strconv.Atoi(q.Get("start"))
		since, _ := strconv.Atoi(q.Get("since"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		desktop := strings.HasPrefix(path, "/api/")
		if limit < 1 || (limit > 100 && !desktop) || start < 0 || q.Get("format") != "" {
			http.Error(w, "expected tag pagination parameters", http.StatusBadRequest)
			return
		}
		p.requests = append(p.requests, webTagRequest{start, limit, since})
		version := p.version
		if p.moveAt != 0 && start >= p.moveAt {
			version++
		}
		if version > 0 {
			w.Header().Set("Last-Modified-Version", strconv.Itoa(version))
		}
		// Zotero's Web API sends no next link for the tag projection.
		w.Header().Set("Link", `<https://example.invalid/library>; rel="alternate"`)
		rows := p.rows
		if desktop && since > 0 {
			rows = nil // Desktop tags carry no version, so since matches none.
		}
		if strings.Contains(path, "/collections/") {
			if strings.HasSuffix(path, "/collections/CLCTAB23/tags") && !strings.HasPrefix(path, "/api/") {
				rows = nil // The misleading Web route succeeds with no tags.
			} else {
				rows = rows[:min(len(rows), 217)]
			}
		}
		if p.pageCap > 0 {
			limit = min(limit, p.pageCap)
		}
		total := p.strictTotal
		if total == "" {
			total = "0"
			if desktop {
				count := 0
				for _, row := range rows {
					if row.Version > since {
						count++
					}
				}
				total = strconv.Itoa(count)
			}
		}
		w.Header().Set("Total-Results", total)
		if p.emptyHead > 0 {
			p.emptyHead--
			_, _ = fmt.Fprint(w, `[]`)
			return
		}
		if p.emptyAll {
			_, _ = fmt.Fprint(w, `[]`)
			return
		}
		if p.itemAt != 0 && start >= p.itemAt {
			_, _ = fmt.Fprint(w, `[{"key":"ABCD2345","data":{"title":"Not a tag"}}]`)
			return
		}
		page := make([]webPagingTag, 0, limit)
		for _, row := range rows {
			if row.Version <= since {
				continue
			}
			if start > 0 {
				start--
				continue
			}
			page = append(page, row)
			if len(page) == limit {
				break
			}
		}
		_ = json.NewEncoder(w).Encode(page)
	case "/groups/345/collections/CLCTAB23", "/users/902/collections/CLCTAB23", "/api/users/0/collections/CLCTAB23":
		_, _ = fmt.Fprint(w, `{"key":"CLCTAB23","version":5107,"data":{"key":"CLCTAB23","name":"Collection","parentCollection":false}}`)
	case "/users/902/items/ABCD2345":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"key": "ABCD2345", "version": p.version, "data": map[string]any{"tags": p.rows},
		})
	case "/users/902/items", "/api/users/0/items":
		w.Header().Set("Last-Modified-Version", strconv.Itoa(p.version))
		if tag := r.URL.Query().Get("tag"); tag != "" && r.URL.Query().Get("limit") == "1" {
			p.probes = append(p.probes, tag)
			if p.failProbe {
				http.Error(w, "cannot read item evidence", http.StatusBadRequest)
				return
			}
			for _, row := range p.rows {
				if zoteroLiteralTagQuery(row.Name) == tag {
					w.Header().Set("Total-Results", "1")
					_, _ = fmt.Fprint(w, `[{"key":"ABCD2345"}]`)
					return
				}
			}
			w.Header().Set("Total-Results", "0")
			_, _ = fmt.Fprint(w, `[]`)
			return
		}
		if r.URL.Query().Get("start") != "0" {
			http.Error(w, "unexpected offset", http.StatusBadRequest)
			return
		}
		w.Header().Set("Total-Results", "1")
		if p.itemTagged {
			_, _ = fmt.Fprintf(w, `[{"key":"ABCD2345","version":%d,"data":{"itemType":"book","tags":[{"tag":"tag-000"}]}}]`, p.version)
		} else {
			_, _ = fmt.Fprint(w, `[{"key":"ABCD2345"},{"key":"ABCD2346"}]`)
		}
	case "/users/902/items/trash", "/api/users/0/items/trash":
		w.Header().Set("Last-Modified-Version", strconv.Itoa(p.version))
		w.Header().Set("Total-Results", "0")
		if r.URL.Query().Get("format") == "" {
			_, _ = fmt.Fprint(w, `[]`)
		}
	default:
		http.NotFound(w, r)
	}
}

func (p *webTagPlane) assertRequests(t *testing.T, want ...webTagRequest) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !slices.Equal(p.requests, want) {
		t.Fatalf("tag requests = %+v, want %+v", p.requests, want)
	}
	p.requests = nil
}

func (p *webTagPlane) assertPaths(t *testing.T, want ...string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if !slices.Equal(p.paths, want) {
		t.Fatalf("requests = %v, want %v", p.paths, want)
	}
	p.paths = nil
}

func (p *webTagPlane) replaceFirst(name string, tagVersion, count int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.version++
	p.rows[0] = webPagingTag{Name: name, Meta: map[string]int{"type": 0, "numItems": count}, Version: tagVersion}
}

func runWebTagCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := RootCmd()
	var out, diagnostics bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&diagnostics)
	root.SetArgs(append([]string{"--json", "--no-cache"}, args...))
	err := ExecuteRootInProcess(context.Background(), root)
	return out.String(), err
}

func syncWebTags(t *testing.T, flags ...string) (string, error) {
	t.Helper()
	return runWebTagCLI(t, append([]string{"sync", "--resources", "tags"}, flags...)...)
}

func mustSyncWebTags(t *testing.T, flags ...string) {
	t.Helper()
	if out, err := syncWebTags(t, flags...); err != nil {
		t.Fatalf("sync: %v\n%s", err, out)
	}
}

func setupWebTagCLI(t *testing.T, endpoint string) {
	t.Helper()
	setMutationCLIEndpoint(t, endpoint)
	t.Setenv("ZOTERO_HOME", t.TempDir())
}

func setupDesktopTagCLI(t *testing.T, plane *webTagPlane) {
	t.Helper()
	setupWebTagCLI(t, "http://localhost:23119/api/users/0")
	routeLocalAPIToHandler(t, http.HandlerFunc(plane.serveHTTP))
}

func assertWebTagListing(t *testing.T, out string, want []webPagingTag, source string) {
	t.Helper()
	env := collChildCacheDecodeEnvelope(t, out)
	if env.Meta.Source != source {
		t.Errorf("source = %q, want %q", env.Meta.Source, source)
	}
	var rows []webPagingTag
	if err := json.Unmarshal(env.Results, &rows); err != nil {
		t.Fatal(err)
	}
	if source == "local" {
		want = slices.Clone(want)
		byName := func(a, b webPagingTag) int { return strings.Compare(a.Name, b.Name) }
		slices.SortFunc(rows, byName)
		slices.SortFunc(want, byName)
	}
	if len(rows) != len(want) {
		t.Fatalf("got %d tag rows, want %d", len(rows), len(want))
	}
	for i, row := range rows {
		if row.Name != want[i].Name || !maps.Equal(row.Meta, want[i].Meta) {
			t.Fatalf("tag row %d = %+v, want %+v", i, row, want[i])
		}
	}
}

func assertWebTagMirror(t *testing.T, want []webPagingTag) {
	t.Helper()
	out, err := runWebTagCLI(t, "tags", "list", "--data-source", "local")
	if err != nil {
		t.Fatal(err)
	}
	assertWebTagListing(t, out, want, "local")
}

func assertWebTagSyncState(t *testing.T, version int, complete bool) {
	t.Helper()
	path, err := defaultDBPathFor("", "zotio")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := store.OpenReadOnlyContext(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got, _, err := db.StoredLibraryVersionContext(ctx, "tags")
	if got != version || err != nil {
		t.Fatalf("tag checkpoint = %d, %v; want %d", got, err, version)
	}
	cursor, synced, _, err := db.GetSyncState("tags")
	if err != nil || (cursor == "" && !synced.IsZero()) != complete {
		t.Fatalf("tag sync state = (cursor %q, synced %v, err %v); want complete=%t", cursor, synced, err, complete)
	}
}

func TestWebTagsSyncRenameUndoAndCountChanges(t *testing.T) {
	plane, base := newWebTagPlane(t, 250)
	setupWebTagCLI(t, base)
	mustSyncWebTags(t)
	walk := []webTagRequest{{0, 100, 0}, {100, 100, 0}, {200, 100, 0}, {250, 100, 0}}
	plane.assertRequests(t, walk...)
	assertWebTagMirror(t, plane.rows)

	plane.replaceFirst("tag-renamed", webTagVersion+1, 1)
	mustSyncWebTags(t)
	assertWebTagMirror(t, plane.rows)
	plane.assertRequests(t, append([]webTagRequest{{0, 1, 0}}, walk...)...)

	// Undo re-adds the original tag name without changing its tag version.
	plane.replaceFirst("tag-000", webTagVersion, 1)
	mustSyncWebTags(t)
	assertWebTagMirror(t, plane.rows)
	plane.assertRequests(t, append([]webTagRequest{{0, 1, 0}}, walk...)...)

	plane.replaceFirst("tag-000", webTagVersion, 3)
	mustSyncWebTags(t)
	assertWebTagMirror(t, plane.rows)
	plane.assertRequests(t, append([]webTagRequest{{0, 1, 0}}, walk...)...)
	assertWebTagSyncState(t, webTagVersion+3, true)

	mustSyncWebTags(t)
	plane.assertRequests(t, webTagRequest{0, 1, 0})
	assertWebTagSyncState(t, webTagVersion+3, true)
}

func TestWebTagsExplicitSinceUsesFullSnapshot(t *testing.T) {
	plane, base := newWebTagPlane(t, 3)
	setupWebTagCLI(t, base)
	// Even an explicit threshold on a fresh mirror gets an unfiltered list.
	mustSyncWebTags(t, "--since-version", strconv.Itoa(webTagVersion+1))
	plane.assertRequests(t, webTagRequest{0, 100, 0}, webTagRequest{3, 100, 0})
	assertWebTagMirror(t, plane.rows)
	plane.replaceFirst("tag-renamed", webTagVersion, 2)
	mustSyncWebTags(t, "--since-version", strconv.Itoa(webTagVersion+1))
	plane.assertRequests(t, webTagRequest{0, 100, 0}, webTagRequest{3, 100, 0})
	assertWebTagMirror(t, plane.rows)
	assertWebTagSyncState(t, webTagVersion+1, true)
}

func TestWebTagsSyncConfirmsShortAndFullTerminalPages(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rows     int
		cap      int
		requests []webTagRequest
	}{
		{"capped", 180, 50, []webTagRequest{{0, 100, 0}, {50, 100, 0}, {100, 100, 0}, {150, 100, 0}, {180, 100, 0}}},
		{"exact multiple", 200, 0, []webTagRequest{{0, 100, 0}, {100, 100, 0}, {200, 100, 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plane, base := newWebTagPlane(t, tc.rows)
			setupWebTagCLI(t, base)
			mustSyncWebTags(t)
			plane.mu.Lock()
			plane.pageCap = tc.cap
			plane.version++
			plane.requests = nil
			plane.mu.Unlock()
			mustSyncWebTags(t)
			plane.assertRequests(t, append([]webTagRequest{{0, 1, 0}}, tc.requests...)...)
			assertWebTagMirror(t, plane.rows)
			assertWebTagSyncState(t, webTagVersion+1, true)
		})
	}
}

func TestWebTagsSyncRejectsMovingAndItemShapedSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name        string
		move, items int
		message     string
	}{
		{"moving", 250, 0, "offset 250"}, // Even the terminal page must carry the same version.
		{"item-shaped", 0, 200, "invalid tag identity at offset 200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plane, base := newWebTagPlane(t, 250)
			setupWebTagCLI(t, base)
			mustSyncWebTags(t)
			before := slices.Clone(plane.rows)
			plane.replaceFirst("tag-renamed", webTagVersion+1, 2)
			plane.mu.Lock()
			plane.moveAt, plane.itemAt = tc.move, tc.items
			plane.requests = nil
			plane.mu.Unlock()
			out, err := syncWebTags(t, "--full")
			if ExitCode(err) != 13 || !strings.Contains(out, tc.message) {
				t.Fatalf("snapshot: code=%d err=%v\n%s", ExitCode(err), err, out)
			}
			assertWebTagMirror(t, before)
			assertWebTagSyncState(t, webTagVersion, false)
		})
	}
}

func TestWebTagsSyncConfirmsEmptyAndChecksItemEvidence(t *testing.T) {
	for _, scenario := range []string{"transient", "previous items", "same pass items", "truly empty"} {
		t.Run(scenario, func(t *testing.T) {
			plane, base := newWebTagPlane(t, 2)
			setupWebTagCLI(t, base)
			mustSyncWebTags(t)
			before := slices.Clone(plane.rows)
			plane.mu.Lock()
			plane.version++
			plane.itemTagged = true
			plane.requests, plane.paths = nil, nil
			switch scenario {
			case "transient":
				plane.emptyHead = 2 // The version probe and initial page look empty.
			case "previous items":
				plane.emptyHead = 3 // A transient fault outlasts the initial empty-page repeat.
			default:
				plane.emptyAll = true
				if scenario == "truly empty" {
					plane.rows = nil
				}
			}
			plane.mu.Unlock()
			if scenario == "previous items" || scenario == "transient" {
				if out, err := runWebTagCLI(t, "sync", "--full", "--resources", "items"); err != nil {
					t.Fatalf("item sync: %v\n%s", err, out)
				}
			}
			if scenario == "same pass items" {
				out, err := runWebTagCLI(t, "sync", "--full", "--resources", "tags,items", "--concurrency", "1")
				if ExitCode(err) != 13 || !strings.Contains(out, "mirrored items carry tags") {
					t.Fatalf("same pass item witness: code=%d err=%v\n%s", ExitCode(err), err, out)
				}
				plane.assertPaths(t, "/users/902/items", "/users/902/items/trash", "/users/902/tags", "/users/902/tags")
			} else {
				out, err := syncWebTags(t)
				if scenario == "previous items" {
					if ExitCode(err) != 13 || !strings.Contains(out, "mirrored items carry tags") {
						t.Fatalf("previous item witness: code=%d err=%v\n%s", ExitCode(err), err, out)
					}
				} else if err != nil {
					t.Fatalf("confirmed listing: %v\n%s", err, out)
				}
			}
			switch scenario {
			case "same pass items":
				plane.assertRequests(t, webTagRequest{0, 100, 0}, webTagRequest{0, 100, 0})
				assertWebTagSyncState(t, webTagVersion, false)
			case "previous items":
				plane.assertRequests(t, webTagRequest{0, 1, 0}, webTagRequest{0, 100, 0}, webTagRequest{0, 100, 0})
				assertWebTagSyncState(t, webTagVersion, false)
			case "transient":
				plane.assertRequests(t, webTagRequest{0, 1, 0}, webTagRequest{0, 100, 0}, webTagRequest{0, 100, 0}, webTagRequest{2, 100, 0})
				assertWebTagSyncState(t, webTagVersion+1, true)
			case "truly empty":
				plane.assertRequests(t, webTagRequest{0, 1, 0}, webTagRequest{0, 100, 0}, webTagRequest{0, 100, 0})
				assertWebTagSyncState(t, webTagVersion+1, true)
				before = nil
			}
			assertWebTagMirror(t, before)
		})
	}
}

// The desktop gives tags no version, so every pass reads the whole listing:
// a since filter would answer that no tag ever changed.
func TestDesktopTagSyncReadsTheWholeListing(t *testing.T) {
	plane := newTagPlaneFixture(250)
	setupDesktopTagCLI(t, plane)
	whole := webTagRequest{0, desktopTagPageLimit, 0}
	mustSyncWebTags(t, "--full")
	plane.assertPaths(t, "/api/users/0/tags")
	plane.assertRequests(t, whole)
	assertWebTagMirror(t, plane.rows)

	plane.replaceFirst("renamed", webTagVersion+1, 2)
	for _, flags := range [][]string{nil, nil, {"--since-version", strconv.Itoa(webTagVersion)}, {"--latest-only"}} {
		out, err := syncWebTags(t, flags...)
		if err != nil || strings.Contains(out, "sync_anomaly") {
			t.Fatalf("sync %v: %v\n%s", flags, err, out)
		}
		plane.assertRequests(t, whole)
		assertWebTagMirror(t, plane.rows)
		assertWebTagSyncState(t, webTagVersion+1, true)
	}
}

// The default page cap must not refuse a tag snapshot, which is stored whole or
// not at all; an explicit cap still does.
func TestWebTagSyncIsNotCappedByDefault(t *testing.T) {
	plane, base := newWebTagPlane(t, 10_050)
	setupWebTagCLI(t, base)
	mustSyncWebTags(t)
	assertWebTagMirror(t, plane.rows)
	if out, err := syncWebTags(t, "--full", "--max-pages", "100"); ExitCode(err) != 13 {
		t.Errorf("explicit cap: err %v, want exit 13\n%s", err, out)
	}
}

func TestWebTagsLiveListAndWindows(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		start, end int
		cap        int
		requests   []webTagRequest
	}{
		{"library", []string{"tags", "list"}, 0, 250, 0, []webTagRequest{{0, 100, 0}, {100, 100, 0}, {200, 100, 0}, {250, 100, 0}}},
		{"capped query", []string{"tags", "list", "--query", "tag-"}, 0, 250, 50, []webTagRequest{{0, 100, 0}, {50, 100, 0}, {100, 100, 0}, {150, 100, 0}, {200, 100, 0}, {250, 100, 0}}},
		{"multi-page window", []string{"tags", "list", "--start", "25", "--limit", "125"}, 25, 150, 0, []webTagRequest{{25, 100, 0}, {125, 25, 0}}},
		{"single-page window", []string{"tags", "list", "--start", "205", "--limit", "5"}, 205, 210, 0, []webTagRequest{{205, 5, 0}}},
		{"item projection", []string{"items", "tags", "list", "ABCD2345"}, 0, 250, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plane, base := newWebTagPlane(t, 250)
			plane.mu.Lock()
			plane.pageCap = tc.cap
			plane.mu.Unlock()
			setupWebTagCLI(t, base)
			out, err := runWebTagCLI(t, append(tc.args, "--data-source", "live")...)
			if err != nil {
				t.Fatal(err)
			}
			assertWebTagListing(t, out, plane.rows[tc.start:tc.end], "live")
			plane.assertRequests(t, tc.requests...)
		})
	}
}

func TestWebTagsLiveListConfirmsEmptyFirstPage(t *testing.T) {
	plane, base := newWebTagPlane(t, 2)
	plane.mu.Lock()
	plane.emptyHead = 1
	plane.mu.Unlock()
	setupWebTagCLI(t, base)
	out, err := runWebTagCLI(t, "tags", "list", "--data-source", "live")
	if err != nil {
		t.Fatal(err)
	}
	assertWebTagListing(t, out, plane.rows, "live")
	plane.assertRequests(t, webTagRequest{0, 100, 0}, webTagRequest{0, 100, 0}, webTagRequest{2, 100, 0})
}

func TestCollectionsTagsRoutesByPlane(t *testing.T) {
	for _, desktop := range []bool{false, true} {
		name := "web"
		if desktop {
			name = "desktop"
		}
		t.Run(name, func(t *testing.T) {
			plane, base := newWebTagPlane(t, 250)
			args := []string{"collections", "tags", "CLCTAB23", "--data-source", "live"}
			collection := "/groups/345/collections/CLCTAB23"
			tags := collection + "/items/tags"
			paths := []string{collection, tags, tags, tags, tags}
			if desktop {
				setupDesktopTagCLI(t, plane)
				collection = "/api/users/0/collections/CLCTAB23"
				tags = collection + "/tags"
				paths = []string{collection, tags, tags, tags}
			} else {
				args = append(args, "--group", "345")
				setupWebTagCLI(t, base)
			}
			out, err := runWebTagCLI(t, args...)
			if err != nil {
				t.Fatal(err)
			}
			assertWebTagListing(t, out, plane.rows[:217], "live")
			plane.assertPaths(t, paths...)
		})
	}
}

func TestTagPagingRetainsStrictTotals(t *testing.T) {
	plane, base := newWebTagPlane(t, 200)
	plane.mu.Lock()
	plane.strictTotal, plane.version = "250", 0
	plane.mu.Unlock()
	setupWebTagCLI(t, base)
	_, err := runWebTagCLI(t, "tags", "list", "--data-source", "live")
	if ExitCode(err) != 5 || !strings.Contains(err.Error(), "ended after 200 object(s) but Total-Results is 250") {
		t.Fatalf("strict tag listing: code=%d err=%v", ExitCode(err), err)
	}
	_, err = syncWebTags(t, "--full")
	if err == nil || !strings.Contains(err.Error(), "ended after 200 object(s) but Total-Results is 250") {
		t.Fatalf("strict tag sync: code=%d err=%v", ExitCode(err), err)
	}
	assertWebTagSyncState(t, 0, false)
	_, err = runWebTagCLI(t, "items", "list", "--data-source", "live")
	if ExitCode(err) != 5 || !strings.Contains(err.Error(), "offset 0 returned 2 object(s), past Total-Results 1") {
		t.Fatalf("item listing: code=%d err=%v", ExitCode(err), err)
	}
}

func TestWebTagsTailConfirmsCappedWindowBeforeAdvancing(t *testing.T) {
	plane, base := newWebTagPlane(t, 180)
	plane.mu.Lock()
	plane.pageCap, plane.moveAt = 50, 180
	plane.mu.Unlock()
	setupWebTagCLI(t, base)
	args := []string{"tail", "tags", "--follow=false"}
	out, err := runWebTagCLI(t, args...)
	if ExitCode(err) != 13 || !strings.Contains(err.Error(), "offset 180") || strings.Contains(out, `"event":"upsert"`) {
		t.Fatalf("moving tail window: code=%d err=%v\n%s", ExitCode(err), err, out)
	}
	plane.mu.Lock()
	plane.moveAt = 0
	plane.requests = nil
	plane.mu.Unlock()
	out, err = runWebTagCLI(t, args...)
	if err != nil {
		t.Fatal(err)
	}
	events := ndjsonEvents(t, out)
	if len(events) != len(plane.rows) {
		t.Fatalf("got %d upserts, want %d", len(events), len(plane.rows))
	}
	for i, event := range events {
		if event["event"] != "upsert" || event["key"] != plane.rows[i].Name {
			t.Fatalf("event %d = %v, want upsert of %q", i, event, plane.rows[i].Name)
		}
	}
	plane.assertRequests(t, webTagRequest{0, 100, 0}, webTagRequest{50, 100, 0}, webTagRequest{100, 100, 0}, webTagRequest{150, 100, 0}, webTagRequest{180, 100, 0})
}
