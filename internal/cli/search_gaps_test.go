// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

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
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"zotio/internal/store"
)

func TestSearchIsNilOrEmpty(t *testing.T) {
	tests := []struct {
		name string
		raw  json.RawMessage
		want bool
	}{
		{name: "nil", raw: nil, want: true},
		{name: "null", raw: json.RawMessage(`null`), want: true},
		{name: "empty array", raw: json.RawMessage(`[]`), want: true},
		{name: "empty object", raw: json.RawMessage(`{}`), want: true},
		{name: "whitespace", raw: json.RawMessage(`   `), want: true},
		{name: "blank title", raw: json.RawMessage(`{"title":" \t "}`), want: true},
		{name: "non-empty title", raw: json.RawMessage(`{"title":"Zotero paper"}`), want: false},
		{name: "numeric id", raw: json.RawMessage(`{"id":42}`), want: false},
		{name: "nested document slug", raw: json.RawMessage(`{"score":0.9,"document":{"slug":"paper-1"}}`), want: false},
		{name: "score only", raw: json.RawMessage(`{"score":0}`), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isNilOrEmpty(tt.raw); got != tt.want {
				t.Fatalf("isNilOrEmpty(%s) = %v, want %v", string(tt.raw), got, tt.want)
			}
		})
	}
}

func TestSearchExtractSearchResultsShapesAndErrors(t *testing.T) {
	tests := []struct {
		name      string
		data      json.RawMessage
		wantCount int
		wantFirst string
		wantErr   bool
	}{
		{
			name:      "bare array",
			data:      json.RawMessage(`[{"id":"a"},{"id":"b"}]`),
			wantCount: 2,
			wantFirst: `{"id":"a"}`,
		},
		{
			name:      "data envelope",
			data:      json.RawMessage(`{"data":[{"id":"data-1"}]}`),
			wantCount: 1,
			wantFirst: `{"id":"data-1"}`,
		},
		{
			name:      "results envelope",
			data:      json.RawMessage(`{"results":[{"id":"results-1"}]}`),
			wantCount: 1,
			wantFirst: `{"id":"results-1"}`,
		},
		{
			name:      "items envelope",
			data:      json.RawMessage(`{"items":[{"id":"items-1"}]}`),
			wantCount: 1,
			wantFirst: `{"id":"items-1"}`,
		},
		{
			name:      "records envelope",
			data:      json.RawMessage(`{"records":[{"id":"records-1"}]}`),
			wantCount: 1,
			wantFirst: `{"id":"records-1"}`,
		},
		{
			name:      "entries envelope",
			data:      json.RawMessage(`{"entries":[{"id":"entries-1"}]}`),
			wantCount: 1,
			wantFirst: `{"id":"entries-1"}`,
		},
		{
			name:      "single object",
			data:      json.RawMessage(`{"id":"single"}`),
			wantCount: 1,
			wantFirst: `{"id":"single"}`,
		},
		{
			name:      "empty array",
			data:      json.RawMessage(`[]`),
			wantCount: 0,
		},
		{
			name:    "malformed response returns an error",
			data:    json.RawMessage(`not-json`),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := extractSearchResults(tt.data)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("extractSearchResults(%s) returned nil error", string(tt.data))
				}
				return
			}
			if err != nil {
				t.Fatalf("extractSearchResults(%s) error = %v", string(tt.data), err)
			}
			if len(got) != tt.wantCount {
				t.Fatalf("len(extractSearchResults(%s)) = %d, want %d", string(tt.data), len(got), tt.wantCount)
			}
			if tt.wantCount > 0 && string(got[0]) != tt.wantFirst {
				t.Fatalf("first result = %s, want %s", string(got[0]), tt.wantFirst)
			}
		})
	}
}

func TestSearchCommandLiveFiltersEmptyResults(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/items" {
			t.Errorf("path = %q, want /items", r.URL.Path)
			http.Error(w, "bad path", http.StatusBadRequest)
			return
		}
		if got := r.URL.Query().Get("q"); got != "paper" {
			t.Errorf("q = %q, want paper", got)
			http.Error(w, "bad q", http.StatusBadRequest)
			return
		}
		if got := r.URL.Query().Get("qmode"); got != "everything" {
			t.Errorf("qmode = %q, want everything", got)
			http.Error(w, "bad qmode", http.StatusBadRequest)
			return
		}
		if got := r.URL.Query().Get("limit"); got != "10" {
			t.Errorf("limit = %q, want 10", got)
			http.Error(w, "bad limit", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{}, {"key":"ITEM1","version":1,"data":{"title":"Paper One","itemType":"journalArticle"}}, {"document":{"slug":"wrapped-paper"}}]}`))
	}))
	defer server.Close()

	t.Setenv("ZOTERO_BASE_URL", server.URL)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	flags := &rootFlags{asJSON: true, dataSource: "live", noCache: true, timeout: time.Second, rateLimit: 0}
	cmd := newSearchCmd(flags)
	cmd.SetArgs([]string{"paper", "--limit", "10"})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var got struct {
		Results []json.RawMessage `json:"results"`
		Meta    struct {
			Source string `json:"source"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal output %q: %v", stdout.String(), err)
	}
	if got.Meta.Source != "live" {
		t.Fatalf("meta.source = %q, want live", got.Meta.Source)
	}
	if len(got.Results) != 2 {
		t.Fatalf("filtered result count = %d, want 2; output %s", len(got.Results), stdout.String())
	}
	// Compare semantically; the command emits indented JSON, so exact-byte
	// matches against compact strings are brittle.
	var r0 map[string]any
	if err := json.Unmarshal(got.Results[0], &r0); err != nil {
		t.Fatalf("unmarshal first result %q: %v", string(got.Results[0]), err)
	}
	if r0["key"] != "ITEM1" {
		t.Fatalf("first result fields = %+v", r0)
	}
	var r1 struct {
		Document struct {
			Slug string `json:"slug"`
		} `json:"document"`
	}
	if err := json.Unmarshal(got.Results[1], &r1); err != nil {
		t.Fatalf("unmarshal second result %q: %v", string(got.Results[1]), err)
	}
	if r1.Document.Slug != "wrapped-paper" {
		t.Fatalf("second result = %s", string(got.Results[1]))
	}
}

func TestSearchCommandAutoFallsBackToLocalOnNetworkError(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "search.db")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := db.Upsert("papers", "local-1", json.RawMessage(`{"id":"local-1","title":"Local Paper","abstract":"contains fallbackneedle"}`)); err != nil {
		t.Fatalf("upsert search fixture: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("closed server should not receive requests")
	}))
	baseURL := server.URL
	server.Close()

	t.Setenv("ZOTERO_BASE_URL", baseURL)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	flags := &rootFlags{asJSON: true, dataSource: "auto", noCache: true, timeout: 50 * time.Millisecond, rateLimit: 0}
	cmd := newSearchCmd(flags)
	cmd.SetArgs([]string{"fallbackneedle", "--db", dbPath, "--limit", "5"})
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v; stderr %s", err, stderr.String())
	}

	var got struct {
		Results []json.RawMessage `json:"results"`
		Meta    struct {
			Source string `json:"source"`
			Reason string `json:"reason"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal output %q: %v", stdout.String(), err)
	}
	if got.Meta.Source != "local" || got.Meta.Reason != "api_unreachable" {
		t.Fatalf("meta = %+v, want local/api_unreachable", got.Meta)
	}
	if len(got.Results) != 1 {
		t.Fatalf("fallback result count = %d, want 1; output %s", len(got.Results), stdout.String())
	}
	// Compare semantically: the local-store path emits indented JSON while the
	// live path is compact, so an exact-byte match is brittle.
	var fr map[string]any
	if err := json.Unmarshal(got.Results[0], &fr); err != nil {
		t.Fatalf("unmarshal fallback result %q: %v", string(got.Results[0]), err)
	}
	if fr["id"] != "local-1" || fr["title"] != "Local Paper" || fr["abstract"] != "contains fallbackneedle" {
		t.Fatalf("fallback result fields = %+v", fr)
	}
}

func TestSearchCommandFulltextReturnsParentContext(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "search-fulltext.db")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"PARENT","data":{"key":"PARENT","itemType":"journalArticle","title":"Parent Paper"}}`),
		json.RawMessage(`{"key":"ATTACH","data":{"key":"ATTACH","itemType":"attachment","parentItem":"PARENT"}}`),
	}); err != nil {
		t.Fatalf("seed parent and attachment: %v", err)
	}
	if _, err := db.UpsertKeyed("fulltext", []string{"ATTACH"}, []json.RawMessage{
		json.RawMessage(`{"content":"A distinctive calibration passage in the PDF."}`),
	}); err != nil {
		t.Fatalf("seed full text: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	flags := &rootFlags{asJSON: true, dataSource: "local"}
	cmd := newSearchCmd(flags)
	cmd.SetArgs([]string{"distinctive calibration", "--fulltext", "--db", dbPath})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var got struct {
		Results []struct {
			ItemKey       string `json:"item_key"`
			AttachmentKey string `json:"attachment_key"`
			Title         string `json:"title"`
			Snippet       string `json:"snippet"`
		} `json:"results"`
		Meta struct {
			Source       string `json:"source"`
			Reason       string `json:"reason"`
			ResourceType string `json:"resource_type"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal output %q: %v", stdout.String(), err)
	}
	if got.Meta.Source != "local" || got.Meta.Reason != "user_requested" || got.Meta.ResourceType != "fulltext" {
		t.Fatalf("meta = %+v, want local fulltext provenance", got.Meta)
	}
	if len(got.Results) != 1 {
		t.Fatalf("results = %+v, want one match", got.Results)
	}
	result := got.Results[0]
	if result.ItemKey != "PARENT" || result.AttachmentKey != "ATTACH" || result.Title != "Parent Paper" {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(result.Snippet, "distinctive calibration") {
		t.Fatalf("snippet = %q, want matching PDF text", result.Snippet)
	}
}

func TestSearchCommandFulltextRejectsLiveMode(t *testing.T) {
	tests := []struct {
		name       string
		dataSource string
		args       []string
		want       string
	}{
		{name: "live", dataSource: "live", args: []string{"term", "--fulltext"}, want: "requires synced local data"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newSearchCmd(&rootFlags{dataSource: tt.dataSource})
			cmd.SetArgs(tt.args)
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Execute() error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

// TestSearchCommandLocalProvenanceMatchesListCommands pins the envelope the
// unified read path now emits. `search` used to build its own provenance by
// hand, so it reported neither the scoped flag every other planner-served
// local read sets nor the freshness metadata resolveRead attaches — an agent
// could not tell a reproduced local read from a best-effort dump.
func TestSearchCommandLocalProvenanceMatchesListCommands(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "search.db")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := db.Upsert("papers", "local-1", json.RawMessage(`{"id":"local-1","title":"Local Paper","abstract":"contains provenanceneedle"}`)); err != nil {
		t.Fatalf("upsert search fixture: %v", err)
	}
	if err := db.SaveSyncState("papers", "", 1); err != nil {
		t.Fatalf("save sync state: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	cmd := newSearchCmd(&rootFlags{asJSON: true, dataSource: "local", noCache: true, timeout: time.Second})
	cmd.SetArgs([]string{"provenanceneedle", "--db", dbPath})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var got struct {
		Results []json.RawMessage `json:"results"`
		Meta    struct {
			Source       string `json:"source"`
			Reason       string `json:"reason"`
			ResourceType string `json:"resource_type"`
			SyncedAt     string `json:"synced_at"`
			Scoped       bool   `json:"scoped"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal output %q: %v", stdout.String(), err)
	}
	if len(got.Results) != 1 {
		t.Fatalf("results = %d, want the seeded match; output %s", len(got.Results), stdout.String())
	}
	if got.Meta.Source != "local" || got.Meta.Reason != "user_requested" {
		t.Fatalf("meta = %+v, want a user-requested local read", got.Meta)
	}
	// The query was applied, so this is a reproduced scope,
	// not the generic dump the flag exists to distinguish (ADR-0002).
	if !got.Meta.Scoped {
		t.Fatalf("meta.scoped = false; a filtered FTS read is a scoped local read: %+v", got.Meta)
	}
	if got.Meta.ResourceType != "search" {
		t.Fatalf("meta = %+v, want resource_type search", got.Meta)
	}
}

// A local search against a library that was never synced answers nothing, so
// it is the unsynced-store precondition (exit 9) every other read reports,
// never an empty exit-0 answer an agent would read as "no match". It must also
// not create the mirror it failed to find: `--group all` fans search across
// every accessible group, so a creating open would leave an empty
// data-group-<id>.db behind for each of them — a write performed by a read the
// fan-out allowlist certifies as side-effect-free.
func TestSearchLocalMissingMirrorIsAPreconditionAndCreatesNothing(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "never-synced.db")
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	cmd := newSearchCmd(&rootFlags{asJSON: true, dataSource: "local", noCache: true, timeout: time.Second})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs([]string{"anything", "--db", dbPath})
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	err := cmd.Execute()
	if err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "zotio sync") {
		t.Fatalf("Execute() error = %v (exit %d), want precondition exit 9 naming 'zotio sync'; stdout %s", err, ExitCode(err), stdout.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want no empty result envelope for a search that never ran", stdout.String())
	}
	if _, err := os.Stat(dbPath); err == nil {
		t.Fatalf("search created %s; reading a library must not write one", dbPath)
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat %s: %v", dbPath, err)
	}
}

// An unreachable API in auto mode with no mirror to fall back on is the shared
// offline rule: exit 9 carrying the live error, not an empty local answer.
func TestSearchAutoUnreachableWithoutMirrorIsAPrecondition(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	baseURL := server.URL
	server.Close()
	dbPath := filepath.Join(t.TempDir(), "never-synced.db")
	t.Setenv("ZOTERO_BASE_URL", baseURL)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	cmd := newSearchCmd(&rootFlags{asJSON: true, dataSource: "auto", noCache: true, timeout: 50 * time.Millisecond})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs([]string{"anything", "--db", dbPath})
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "zotio sync") || !strings.Contains(err.Error(), "Original error") {
		t.Fatalf("Execute() error = %v (exit %d), want exit 9 naming 'zotio sync' and the live error; stdout %s", err, ExitCode(err), stdout.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want no empty result envelope", stdout.String())
	}
}

// A mirror file that exists but never completed an items sync cannot vouch for
// an empty answer either.
func TestSearchLocalUnsyncedMirrorEmptyAnswerIsAPrecondition(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "created-not-synced.db")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	// One cached live read does not establish that the library was searched.
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{json.RawMessage(`{"key":"CACHED22","data":{"title":"unrelated"}}`)}); err != nil {
		t.Fatal(err)
	}
	// Nor does it establish that a collection has no members.
	if err := db.Upsert("collections", "EMPTY234", json.RawMessage(`{"key":"EMPTY234","data":{"key":"EMPTY234","name":"Empty"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	for _, args := range [][]string{
		{"anything", "--db", dbPath},
		{"anything", "--db", dbPath, "--fulltext", "--scope", "collection:EMPTY234"},
	} {
		cmd := newSearchCmd(&rootFlags{asJSON: true, dataSource: "local", noCache: true, timeout: time.Second})
		cmd.SetArgs(args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.Execute(); err == nil || ExitCode(err) != 9 {
			t.Fatalf("%v: error = %v (exit %d), want precondition exit 9", args, err, ExitCode(err))
		}
	}
}

func TestSearchLimitZeroReturnsEveryLocalMatch(t *testing.T) {
	const matches = 60
	items := make([]json.RawMessage, 0, 2*matches)
	texts := map[string]json.RawMessage{}
	for i := range matches {
		parent, att := "P"+strconv.Itoa(1000+i), "A"+strconv.Itoa(1000+i)
		items = append(items,
			json.RawMessage(`{"key":"`+parent+`","version":1,"data":{"key":"`+parent+`","itemType":"book","title":"zebra"}}`),
			json.RawMessage(`{"key":"`+att+`","version":1,"data":{"key":"`+att+`","itemType":"attachment","parentItem":"`+parent+`"}}`))
		texts[att] = json.RawMessage(`{"content":"zebra"}`)
	}
	trashParityMirror(t, map[string][]json.RawMessage{"items": items}, func(db *store.Store) {
		for key, text := range texts {
			if _, err := db.UpsertFulltextContext(context.Background(), []string{key}, []json.RawMessage{text}, "test", map[string]int{key: 1}); err != nil {
				t.Fatalf("seeding fulltext: %v", err)
			}
		}
	})

	for _, args := range [][]string{
		{"search", "zebra", "--data-source", "local"},
		{"search", "zebra", "--data-source", "local", "--fulltext"},
	} {
		// A parent and its attachment text are separate cross-resource hits.
		want := matches
		if !slices.Contains(args, "--fulltext") {
			want = 2 * matches
		}
		if got := len(trashParityKeys(t, append(args, "--limit", "0")...)); got != want {
			t.Errorf("%q --limit 0: %d results, want %d", args, got, want)
		}
	}
}

// --select names the fields a caller wants of each match, and a field no match
// has is a usage error, as on every other list.
func TestSearchJSONHonoursSelect(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	trashParityMirror(t, map[string][]json.RawMessage{"items": {
		json.RawMessage(`{"key":"ZEBR2345","version":1,"links":{},"data":{"key":"ZEBR2345","itemType":"book","title":"zebra"}}`),
	}}, nil)
	run := func(field string) (string, error) {
		cmd := RootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"search", "zebra", "--data-source", "local", "--json", "--select", field})
		err := cmd.Execute()
		return out.String(), err
	}
	out, err := run("key")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "ZEBR2345") || strings.Contains(out, "itemType") {
		t.Errorf("--select key printed %s", out)
	}
	if out, err := runWebTagCLI(t, "search", "zebra", "--data-source", "local", "--compact"); err != nil || strings.Contains(out, "links") || !strings.Contains(out, "ZEBR2345") {
		t.Errorf("--compact printed %s, %v", out, err)
	}
	if _, err := run("nosuchfield"); err == nil || ExitCode(err) != 2 {
		t.Errorf("--select nosuchfield: err = %v, want exit 2", err)
	}
}

// trashParityPlane is a live item plane that lists only items outside the
// trash, as /items does, with the Web API headers.
func trashParityPlane(t *testing.T, live ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users/0/items" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Last-Modified-Version", "20")
		w.Header().Set("Total-Results", strconv.Itoa(len(live)))
		_, _ = w.Write([]byte("[" + strings.Join(live, ",") + "]"))
	}))
	t.Cleanup(srv.Close)
	setMutationCLIEndpoint(t, srv.URL+"/users/0")
	t.Setenv("ZOTERO_HOME", t.TempDir())
	return srv
}

// trashParityMirror opens the default mirror, seeds rows per resource, and
// marks items and items-trash synced.
func trashParityMirror(t *testing.T, rows map[string][]json.RawMessage, after func(*store.Store)) {
	t.Helper()
	path, err := defaultDBPathFor("", "zotio")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenWithContext(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for resource, batch := range rows {
		if _, _, err := db.UpsertBatch(resource, batch); err != nil {
			t.Fatal(err)
		}
	}
	for _, resource := range []string{"items", "items-trash"} {
		if err := db.SaveSyncState(resource, "", len(rows[resource])); err != nil {
			t.Fatal(err)
		}
	}
	if after != nil {
		after(db)
	}
}

// trashParityKeys runs one read and returns the sorted keys it listed.
func trashParityKeys(t *testing.T, args ...string) []string {
	t.Helper()
	out, err := runWebTagCLI(t, args...)
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	var env struct {
		Results []struct {
			Key  string `json:"key"`
			Data struct {
				Key string `json:"key"`
			} `json:"data"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("%v: decoding %s: %v", args, out, err)
	}
	keys := make([]string, 0, len(env.Results))
	for _, r := range env.Results {
		key := r.Key
		if key == "" {
			key = r.Data.Key
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

const (
	trashParityLive    = `{"key":"LIVE2345","version":5,"data":{"key":"LIVE2345","version":5,"itemType":"journalArticle","title":"Lab synthetic article live"}}`
	trashParityTrashed = `{"key":"TRSH2345","version":6,"data":{"key":"TRSH2345","version":6,"itemType":"journalArticle","title":"Lab synthetic article trashed","deleted":1}}`
	trashParityNote    = `{"key":"NOTE2345","version":6,"data":{"key":"NOTE2345","version":6,"itemType":"note","parentItem":"TRSH2345","note":"Lab synthetic note"}}`
)

// Local search must agree with live: items in the trash are not results.
// Before, every trashed item of the mirror matched, each with deleted: 1.
func TestSearchLocalExcludesTrashedItemsLikeLive(t *testing.T) {
	trashParityPlane(t, trashParityLive)
	trashParityMirror(t, map[string][]json.RawMessage{
		"items":       {json.RawMessage(trashParityLive), json.RawMessage(trashParityNote)},
		"items-trash": {json.RawMessage(trashParityTrashed)},
	}, nil)

	want := []string{"LIVE2345"}
	for _, args := range [][]string{
		{"search", "Lab synthetic", "--data-source", "live"},
		{"search", "Lab synthetic", "--data-source", "local"},
		{"items", "list", "--data-source", "local", "--query", "Lab synthetic"},
	} {
		if got := trashParityKeys(t, args...); !slices.Equal(got, want) {
			t.Errorf("%v keys = %v, want %v", args, got, want)
		}
	}
}

// An item just trashed through zotio keeps its live mirror row next to the
// trash row until the next sync (mirrorTrashedItem). Local item lists and
// search must already agree with the live plane, which lists it no longer.
func TestLocalItemReadsExcludeItemTrashedThroughZotioBeforeSync(t *testing.T) {
	const window = `{"key":"WIND2345","version":5,"data":{"key":"WIND2345","version":5,"itemType":"journalArticle","title":"Lab synthetic article window"}}`
	trashParityPlane(t, trashParityLive)
	trashParityMirror(t, map[string][]json.RawMessage{
		"items": {json.RawMessage(trashParityLive), json.RawMessage(window)},
	}, func(db *store.Store) {
		mirrorTrashedItem(db, localQueryStore{Store: db}, "WIND2345")
		if ids, _ := db.ResourceIDs("items"); !ids["WIND2345"] {
			t.Fatal("fixture: the trash write-through no longer keeps the live row")
		}
	})

	want := []string{"LIVE2345"}
	for _, pair := range [][2][]string{
		{{"items", "list", "--data-source", "live"}, {"items", "list", "--data-source", "local"}},
		{{"search", "Lab synthetic", "--data-source", "live"}, {"search", "Lab synthetic", "--data-source", "local"}},
	} {
		live, local := trashParityKeys(t, pair[0]...), trashParityKeys(t, pair[1]...)
		if !slices.Equal(live, want) || !slices.Equal(local, live) {
			t.Errorf("live %v = %v, local %v = %v; want both %v", pair[0], live, pair[1], local, want)
		}
	}
}
