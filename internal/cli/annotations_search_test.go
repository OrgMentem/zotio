// Copyright 2026 OrgMentem and contributors. Licensed under MIT. See LICENSE.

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
	"strings"
	"sync"
	"testing"

	"zotio/internal/store"
)

// Verify the colour mapping the source uses: name lower-cased and trimmed to hex.
func TestAnnotationColorHexMapping(t *testing.T) {
	cases := map[string]string{
		"yellow": "#ffd400",
		"red":    "#ff6666",
		"green":  "#5fb236",
		"blue":   "#2ea8e5",
		"purple": "#a28ae5",
		"orange": "#f19837",
	}
	for name, want := range cases {
		t.Run(name, func(t *testing.T) {
			got := annotationColorHex(name)
			if got != want {
				t.Fatalf("annotationColorHex(%q) = %q, want %q", name, got, want)
			}
			// Case-insensitive and trimmed: source folds with ToLower+TrimSpace.
			got2 := annotationColorHex(strings.ToUpper(" " + name + " "))
			if got2 != want {
				t.Fatalf("annotationColorHex folded %q = %q, want %q", name, got2, want)
			}
		})
	}
	// Unknown name is returned as-is (lower-cased trimmed identity is not mapped).
	t.Run("unknown", func(t *testing.T) {
		if got := annotationColorHex("mauve"); got != "mauve" {
			t.Fatalf("annotationColorHex(%q) = %q, want mauve", "mauve", got)
		}
	})
}

func TestAnnotationColorMatches(t *testing.T) {
	for _, tc := range []struct {
		name      string
		actual    string
		requested string
		want      bool
	}{
		{name: "empty requested matches anything", actual: "#ffd400", requested: "", want: true},
		{name: "exact hex match", actual: "#ffd400", requested: "#ffd400", want: true},
		{name: "name resolves to hex", actual: "#ffd400", requested: "yellow", want: true},
		{name: "name case-insensitive", actual: "#ffd400", requested: "YELLOW", want: true},
		{name: "name with spaces trimmed", actual: "#ffd400", requested: " yellow ", want: true},
		{name: "actual case-insensitive", actual: "#FFD400", requested: "yellow", want: true},
		{name: "mismatch", actual: "#ff6666", requested: "yellow", want: false},
		{name: "unknown name does not match hex", actual: "#ffd400", requested: "mauve", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := annotationColorMatches(tc.actual, tc.requested)
			if got != tc.want {
				t.Fatalf("annotationColorMatches(%q,%q) = %v, want %v", tc.actual, tc.requested, got, tc.want)
			}
		})
	}
}

func TestAnnotationsSearchReadsLocalStoreWithLocalProvenance(t *testing.T) {
	seedAnnotationSearchStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"PAPER1","version":1,"data":{"key":"PAPER1","itemType":"journalArticle","title":"Needle Paper"}}`),
		json.RawMessage(`{"key":"PDF1","version":1,"data":{"key":"PDF1","itemType":"attachment","parentItem":"PAPER1"}}`),
		json.RawMessage(`{"key":"ANN1","version":1,"data":{"key":"ANN1","itemType":"annotation","parentItem":"PDF1","annotationText":"Local needle passage","annotationComment":"kept","annotationColor":"#ffd400"}}`),
		json.RawMessage(`{"key":"ANN2","version":1,"data":{"key":"ANN2","itemType":"annotation","parentItem":"PDF2","annotationText":"Unrelated passage","annotationColor":"#ff6666"}}`),
	})

	for _, dataSource := range []string{"auto", "local"} {
		t.Run(dataSource, func(t *testing.T) {
			cmd := newAnnotationsSearchCmd(&rootFlags{asJSON: true, dataSource: dataSource})
			cmd.SetArgs([]string{"needle"})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("annotations search with %s source: %v", dataSource, err)
			}

			var env struct {
				Results []annotationSummary `json:"results"`
				Meta    DataProvenance      `json:"meta"`
			}
			if err := json.Unmarshal(out.Bytes(), &env); err != nil {
				t.Fatalf("decode annotations search envelope: %v; output=%q", err, out.String())
			}
			if len(env.Results) != 1 || env.Results[0].Key != "ANN1" || env.Results[0].Text != "Local needle passage" ||
				env.Results[0].ItemKey != "PAPER1" || env.Results[0].ItemTitle != "Needle Paper" {
				t.Fatalf("results = %+v, want only local annotation ANN1", env.Results)
			}
			if env.Meta.Source != "local" || env.Meta.ResourceType != "annotations" || env.Meta.SyncedAt == nil {
				t.Fatalf("provenance = %+v, want local annotations", env.Meta)
			}
		})
	}
}

func TestAnnotationsSearchLocalWithoutMirrorHasSyncGuidance(t *testing.T) {
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	cmd := newAnnotationsSearchCmd(&rootFlags{dataSource: "local"})
	cmd.SetArgs([]string{"needle"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("annotations search --data-source local without a mirror succeeded")
	}
	if got := ExitCode(err); got != 9 {
		t.Fatalf("missing-mirror exit code = %d (%v), want 9 (synced_store precondition)", got, err)
	}
}

func TestAnnotationsSearchCachedItemDoesNotMakeASyncedIndex(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	annotationsExportTestServer(t)
	db, err := store.OpenWithContext(t.Context(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	err = db.Upsert("items", "PAPER1", json.RawMessage(`{"key":"PAPER1","data":{"itemType":"book","title":"Old","tags":[{"tag":"foo"}],"collections":["CDEF2345"]}}`))
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("seed cached item: %v / %v", err, closeErr)
	}
	for _, scope := range []string{"tag:foo", "collection:CDEF2345", "query:Old", "tag:foo AND query:Old"} {
		cmd := newAnnotationsSearchCmd(&rootFlags{asJSON: true, dataSource: "auto", noCache: true})
		cmd.SetArgs([]string{"text", "--scope", scope})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.Execute(); ExitCode(err) != 9 {
			t.Fatalf("auto search with %s: %v, want a sync precondition", scope, err)
		}
	}
	for _, source := range []string{"local", "auto"} {
		cmd := newAnnotationsSearchCmd(&rootFlags{asJSON: true, dataSource: source, noCache: true})
		cmd.SetArgs([]string{"text"})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		err := cmd.Execute()
		if source == "local" {
			if ExitCode(err) != 9 {
				t.Fatalf("local search: %v, want a sync precondition", err)
			}
			continue
		}
		if err != nil || !strings.Contains(out.String(), "text ANN1") {
			t.Fatalf("auto search did not use the live API: %v; %s", err, out.String())
		}
	}
}

func TestAnnotationsSearchRejectsRefreshWithLocalSource(t *testing.T) {
	cmd := newAnnotationsSearchCmd(&rootFlags{dataSource: "local"})
	cmd.SetArgs([]string{"needle", "--refresh"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("annotations search accepted --refresh with --data-source local")
	}
	if !strings.Contains(err.Error(), "--refresh cannot be used with --data-source local") {
		t.Fatalf("conflict error = %q", err)
	}
	if got := ExitCode(err); got != 2 {
		t.Fatalf("conflict exit code = %d, want 2", got)
	}
}

// A global LIMIT used to drop in-collection hits when a higher-ranked hit sat
// outside the collection; the scope must filter before the limit.
func TestAnnotationsSearchLocalScopeFiltersBeforeLimit(t *testing.T) {
	seedAnnotationSearchStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"INP","version":1,"data":{"key":"INP","itemType":"journalArticle","title":"In","collections":["CDEF2345"]}}`),
		json.RawMessage(`{"key":"OUTP","version":1,"data":{"key":"OUTP","itemType":"journalArticle","title":"Out"}}`),
		json.RawMessage(`{"key":"INPDF","version":1,"data":{"key":"INPDF","itemType":"attachment","parentItem":"INP"}}`),
		json.RawMessage(`{"key":"OUTPDF","version":1,"data":{"key":"OUTPDF","itemType":"attachment","parentItem":"OUTP"}}`),
		json.RawMessage(`{"key":"OUTA","version":1,"data":{"key":"OUTA","itemType":"annotation","parentItem":"OUTPDF","annotationText":"needle needle needle needle"}}`),
		json.RawMessage(`{"key":"INA1","version":1,"data":{"key":"INA1","itemType":"annotation","parentItem":"INPDF","annotationText":"needle needle among a few words"}}`),
		json.RawMessage(`{"key":"INA2","version":1,"data":{"key":"INA2","itemType":"annotation","parentItem":"INPDF","annotationText":"a long passage with one needle among many other words here"}}`),
	})
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Upsert("collections", "EMPT2345", json.RawMessage(`{"key":"EMPT2345","version":1,"data":{"key":"EMPT2345","name":"Empty"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"needle", "--scope", "collection:CDEF2345", "--limit", "1"}, "INA1"},
		{[]string{"needle", "--scope", "collection:CDEF2345"}, "INA1,INA2"},
		{[]string{"needle", "--scope", "collection:EMPT2345"}, ""},
	} {
		cmd := newAnnotationsSearchCmd(&rootFlags{asJSON: true, dataSource: "local"})
		cmd.SetArgs(tc.args)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		var env struct {
			Results []annotationSummary `json:"results"`
		}
		if err := json.Unmarshal(out.Bytes(), &env); err != nil {
			t.Fatalf("decode: %v; output=%q", err, out.String())
		}
		keys := make([]string, 0, len(env.Results))
		for _, r := range env.Results {
			keys = append(keys, r.Key)
		}
		if got := strings.Join(keys, ","); got != tc.want {
			t.Fatalf("%v: keys = %q, want %q", tc.args, got, tc.want)
		}
	}
}

// The live API cannot filter annotations by grand-parent, so the command
// resolves attachment parents in itemKey batches of 50 and filters before
// --limit.
func TestAnnotationsSearchLiveScopeFiltersByAttachmentParent(t *testing.T) {
	seedAnnotationSearchStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"INP","version":1,"data":{"key":"INP","itemType":"journalArticle","title":"In","collections":["CDEF2345"]}}`),
	})
	const n = 60
	anns := make([]string, 0, n)
	for i := range n {
		anns = append(anns, fmt.Sprintf(`{"key":"A%02d","version":1,"data":{"key":"A%02d","itemType":"annotation","parentItem":"PDF%02d","annotationText":"needle","annotationColor":"#ffd400"}}`, i, i, i))
	}
	var mu sync.Mutex
	lookups := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/users/0/items" && q.Get("itemType") == "annotation":
			_, _ = w.Write([]byte("[" + strings.Join(anns, ",") + "]"))
		case (r.URL.Path == "/users/0/items" || r.URL.Path == "/users/0/items/top") && q.Get("itemKey") != "":
			mu.Lock()
			lookups++
			mu.Unlock()
			keys := strings.Split(q.Get("itemKey"), ",")
			if len(keys) > 50 {
				t.Errorf("itemKey batch of %d keys, want <= 50", len(keys))
			}
			atts := make([]string, 0, len(keys))
			for _, key := range keys {
				// Every tenth attachment belongs to the in-scope item.
				parent := "OUTP"
				var i int
				if _, err := fmt.Sscanf(key, "PDF%d", &i); err == nil && i%10 == 0 {
					parent = "INP"
				}
				atts = append(atts, fmt.Sprintf(`{"key":%q,"data":{"key":%q,"itemType":"attachment","parentItem":%q}}`, key, key, parent))
			}
			_, _ = w.Write([]byte("[" + strings.Join(atts, ",") + "]"))
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	cmd := newAnnotationsSearchCmd(&rootFlags{asJSON: true, dataSource: "live", noCache: true})
	cmd.SetArgs([]string{"needle", "--scope", "collection:CDEF2345", "--limit", "5"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("live scoped search: %v", err)
	}
	var env struct {
		Results []annotationSummary `json:"results"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v; output=%q", err, out.String())
	}
	keys := make([]string, 0, len(env.Results))
	for _, r := range env.Results {
		keys = append(keys, r.Key)
	}
	if got := strings.Join(keys, ","); got != "A00,A10,A20,A30,A40" {
		t.Fatalf("keys = %q, want the first five in-scope annotations", got)
	}
	if lookups > (n+49)/50+1 {
		t.Fatalf("owner lookups = %d, want <= %d", lookups, (n+49)/50+1)
	}
}

// A standalone attachment has no parentItem, so it owns its annotations: a
// scope naming it, directly or as a collection member, must keep them on
// both the local and the live path.
func TestAnnotationsSearchScopeKeepsStandaloneAttachmentAnnotations(t *testing.T) {
	seedAnnotationSearchStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"SLPDF234","version":1,"data":{"key":"SLPDF234","itemType":"attachment","title":"Solo PDF","collections":["CDEF2345"]}}`),
		json.RawMessage(`{"key":"SOLOA","version":1,"data":{"key":"SOLOA","itemType":"annotation","parentItem":"SLPDF234","annotationText":"needle in a standalone pdf"}}`),
	})
	var mu sync.Mutex
	searches := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/users/0/items" && q.Get("itemType") == "annotation":
			mu.Lock()
			searches++
			mu.Unlock()
			_, _ = w.Write([]byte(`[{"key":"SOLOA","version":1,"data":{"key":"SOLOA","itemType":"annotation","parentItem":"SLPDF234","annotationText":"needle in a standalone pdf"}}]`))
		case r.URL.Path == "/users/0/items/SLPDF234":
			_, _ = w.Write([]byte(`{"key":"SLPDF234","data":{"key":"SLPDF234","itemType":"attachment","title":"Solo PDF"}}`))
		case r.URL.Path == "/users/0/items" && q.Get("itemKey") == "SLPDF234":
			// A standalone attachment carries no parentItem field.
			_, _ = w.Write([]byte(`[{"key":"SLPDF234","version":1,"data":{"key":"SLPDF234","itemType":"attachment","title":"Solo PDF","collections":["CDEF2345"]}}]`))
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	for _, tc := range []struct {
		source string
		args   []string
	}{
		{"local", []string{"needle", "--scope", "item:SLPDF234"}},
		{"local", []string{"needle", "--scope", "collection:CDEF2345"}},
		{"live", []string{"needle", "--scope", "item:SLPDF234"}},
		{"live", []string{"needle", "--scope", "collection:CDEF2345"}},
	} {
		cmd := newAnnotationsSearchCmd(&rootFlags{asJSON: true, dataSource: tc.source, noCache: true})
		cmd.SetArgs(tc.args)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%s %v: %v", tc.source, tc.args, err)
		}
		var env struct {
			Results []annotationSummary `json:"results"`
		}
		if err := json.Unmarshal(out.Bytes(), &env); err != nil {
			t.Fatalf("decode: %v; output=%q", err, out.String())
		}
		keys := make([]string, 0, len(env.Results))
		for _, r := range env.Results {
			keys = append(keys, r.Key)
		}
		if got := strings.Join(keys, ","); got != "SOLOA" {
			t.Fatalf("%s %v: keys = %q, want SOLOA", tc.source, tc.args, got)
		}
	}
	// The local cases must not reach the API.
	if searches != 2 {
		t.Fatalf("live annotation searches = %d, want 2", searches)
	}
}

func TestAnnotationsSearchLiveScopeWithoutMirrorFails(t *testing.T) {
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	cmd := newAnnotationsSearchCmd(&rootFlags{dataSource: "auto"})
	cmd.SetArgs([]string{"needle", "--refresh", "--scope", "collection:CDEF2345"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil || ExitCode(err) != 9 {
		t.Fatalf("scoped --refresh without a mirror: err = %v, exit %d, want the synced_store precondition (exit 9)", err, ExitCode(err))
	}
}

// With --data-source auto the search reads the local index first: its
// stemming, operators and ranking have no live equivalent, so Zotero is not
// contacted when a synced mirror exists.
func TestAnnotationsSearchAutoIsLocalFirst(t *testing.T) {
	seedAnnotationSearchStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"PAPER1","version":1,"data":{"key":"PAPER1","itemType":"journalArticle","title":"Needle Paper"}}`),
		json.RawMessage(`{"key":"PDF1","version":1,"data":{"key":"PDF1","itemType":"attachment","parentItem":"PAPER1"}}`),
		json.RawMessage(`{"key":"ANN1","version":1,"data":{"key":"ANN1","itemType":"annotation","parentItem":"PDF1","annotationText":"Local needle passage","annotationColor":"#ffd400"}}`),
	})
	var mu sync.Mutex
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	cmd := newAnnotationsSearchCmd(&rootFlags{asJSON: true, dataSource: "auto", noCache: true})
	cmd.SetArgs([]string{"needle"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("auto search with a synced mirror: %v", err)
	}
	var env struct {
		Results []annotationSummary `json:"results"`
		Meta    DataProvenance      `json:"meta"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v; output=%q", err, out.String())
	}
	if len(env.Results) != 1 || env.Results[0].Key != "ANN1" {
		t.Fatalf("results = %+v, want local annotation ANN1", env.Results)
	}
	if env.Meta.Source != "local" || env.Meta.Reason != "local_first" {
		t.Fatalf("meta = %+v, want source local, reason local_first", env.Meta)
	}
	if requests != 0 {
		t.Fatalf("auto search contacted Zotero %d times, want 0 with a synced mirror", requests)
	}
}

// With no synced mirror, auto searches live and fills item_key and item_title
// through the shared owner lookup.
func TestAnnotationsSearchAutoFallsBackToLiveWithoutMirror(t *testing.T) {
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/users/0/items" && r.URL.Query().Get("itemType") == "annotation":
			_, _ = w.Write([]byte(`[{"key":"ANN1","version":1,"data":{"key":"ANN1","itemType":"annotation","parentItem":"PDF1","annotationText":"Live needle passage"}}]`))
		case r.URL.Path == "/users/0/items" && r.URL.Query().Get("itemKey") == "PDF1":
			_, _ = w.Write([]byte(`[{"key":"PDF1","data":{"key":"PDF1","itemType":"attachment","parentItem":"PAPER1"}}]`))
		case r.URL.Path == "/users/0/items/top" && r.URL.Query().Get("itemKey") == "PAPER1":
			_, _ = w.Write([]byte(`[{"key":"PAPER1","data":{"key":"PAPER1","itemType":"journalArticle","title":"Needle Paper"}}]`))
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	cmd := newAnnotationsSearchCmd(&rootFlags{asJSON: true, dataSource: "auto", noCache: true})
	cmd.SetArgs([]string{"needle"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("auto search without a mirror: %v", err)
	}
	var env struct {
		Results []annotationSummary `json:"results"`
		Meta    DataProvenance      `json:"meta"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v; output=%q", err, out.String())
	}
	if len(env.Results) != 1 || env.Results[0].ItemKey != "PAPER1" || env.Results[0].ItemTitle != "Needle Paper" {
		t.Fatalf("results = %+v, want ANN1 with item PAPER1 / Needle Paper", env.Results)
	}
	if env.Meta.Source != "live" || env.Meta.Reason != "no_local_store" {
		t.Fatalf("meta = %+v, want source live, reason no_local_store", env.Meta)
	}
}

func seedAnnotationSearchStore(t *testing.T, items []json.RawMessage) {
	t.Helper()
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open annotation search store: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		_ = db.Close()
		t.Fatalf("seed annotation search items: %v", err)
	}
	// Without a completed pass an empty local list is a refusal.
	if err := db.SaveSyncState("items", "", len(items)); err != nil {
		_ = db.Close()
		t.Fatalf("seed items checkpoint: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close annotation search store: %v", err)
	}
}

func TestIntersectAnnotationCohorts(t *testing.T) {
	item := func(title string) map[string]any { return map[string]any{"title": title} }
	keys := func(cohort []annotationCohortItem) []string {
		out := make([]string, 0, len(cohort))
		for _, c := range cohort {
			out = append(out, c.Key)
		}
		return out
	}
	for _, tc := range []struct {
		name     string
		a, b     []annotationCohortItem
		wantKeys []string
	}{
		{"overlap keeps only common keys in first-arm order", []annotationCohortItem{{Key: "A"}, {Key: "B"}, {Key: "C"}}, []annotationCohortItem{{Key: "C"}, {Key: "A"}, {Key: "Z"}}, []string{"A", "C"}},
		{"disjoint is empty", []annotationCohortItem{{Key: "A"}}, []annotationCohortItem{{Key: "B"}}, []string{}},
		{"empty first arm", nil, []annotationCohortItem{{Key: "B"}}, []string{}},
		{"empty second arm", []annotationCohortItem{{Key: "A"}}, nil, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := keys(intersectAnnotationCohorts(tc.a, tc.b))
			if !slices.Equal(got, tc.wantKeys) {
				t.Fatalf("keys = %v, want %v", got, tc.wantKeys)
			}
		})
	}
	t.Run("nil item borrows metadata from the second arm", func(t *testing.T) {
		got := intersectAnnotationCohorts(
			[]annotationCohortItem{{Key: "A"}, {Key: "B", Item: item("first")}},
			[]annotationCohortItem{{Key: "A", Item: item("second")}, {Key: "B", Item: item("other")}})
		if len(got) != 2 || got[0].Item["title"] != "second" || got[1].Item["title"] != "first" {
			t.Fatalf("items = %+v, want A filled from arm two and B keeping arm one's item", got)
		}
	})
}

// A multi-arm scope must narrow to the items every arm names; the mirror-backed
// arm (query) resolves against the synced store.
func TestAnnotationReaderResolveCohortIntersectsMirrorArms(t *testing.T) {
	seedAnnotationSearchStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"BOTH1","version":1,"data":{"key":"BOTH1","itemType":"journalArticle","title":"Alpha Beta"}}`),
		json.RawMessage(`{"key":"ALPH1","version":1,"data":{"key":"ALPH1","itemType":"journalArticle","title":"Alpha Only"}}`),
		json.RawMessage(`{"key":"BETA1","version":1,"data":{"key":"BETA1","itemType":"journalArticle","title":"Beta Only"}}`),
	})
	cmd := newAnnotationsSearchCmd(&rootFlags{dataSource: "local"})
	reader := newAnnotationReader(cmd, &rootFlags{dataSource: "local"}, &rootFlags{dataSource: "local"}, nil)

	cohort, restricted, err := reader.resolveCohort(context.Background(), "query:Alpha AND query:Beta")
	if err != nil {
		t.Fatalf("resolveCohort: %v", err)
	}
	if !restricted || len(cohort) != 1 || cohort[0].Key != "BOTH1" {
		t.Fatalf("cohort = %+v restricted=%v, want only BOTH1", cohort, restricted)
	}
	single, _, err := reader.resolveCohort(context.Background(), "query:Alpha")
	if err != nil || len(single) != 2 {
		t.Fatalf("single-arm cohort = %+v, %v; want ALPH1 and BOTH1", single, err)
	}
}

// A search the user sends live carries the owner fields like any other.
func TestAnnotationsSearchLiveNamesOwners(t *testing.T) {
	annotationsExportTestServer(t)
	cmd := newAnnotationsSearchCmd(&rootFlags{asJSON: true, dataSource: "live", noCache: true})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"text"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("annotations search: %v", err)
	}
	var env struct {
		Results []annotationSummary `json:"results"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode: %v; output=%q", err, out.String())
	}
	if len(env.Results) != 3 || env.Results[0].ItemKey != "PAPER1" || env.Results[0].ItemTitle != "A Paper" {
		t.Fatalf("results = %+v, want owner PAPER1 \"A Paper\"", env.Results)
	}
}

// A scope that names a missing item or collection is "not found", as it is for
// timeline and export, not an empty result.
func TestAnnotationsSearchUnknownScopeTargetIsNotFound(t *testing.T) {
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1")
	seedAnnotationSearchStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"PAPR2345","data":{"key":"PAPR2345","itemType":"journalArticle"}}`),
	})
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	_, _, err = db.UpsertBatch("collections", []json.RawMessage{json.RawMessage(`{"key":"CDEF2345","data":{"key":"CDEF2345"}}`)})
	if err == nil {
		// Collections that were never synced say nothing about a key.
		err = db.SaveSyncState("collections", "", 1)
	}
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("seed collections: %v / %v", err, closeErr)
	}
	for _, scope := range []string{"collection:ZZZZ2345", "item:ZZZZ2345", "item:PAPR2345 AND collection:ZZZZ2345"} {
		cmd := newAnnotationsSearchCmd(&rootFlags{asJSON: true, dataSource: "local"})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"needle", "--scope", scope})
		if err := cmd.Execute(); ExitCode(err) != 3 {
			t.Fatalf("--scope %s: err = %v, want not found (exit 3)", scope, err)
		}
	}
}

// Zotero's magenta and gray are colors users can name.
func TestAnnotationColorMatchesMagentaAndGray(t *testing.T) {
	for name, hex := range map[string]string{"magenta": "#e56eee", "gray": "#aaaaaa"} {
		if !annotationColorMatches(hex, name) {
			t.Errorf("--color %s does not match %s", name, hex)
		}
	}
}

// A live search scoped to an item that the mirror does not hold yet must ask
// the API, not report "not found" from the mirror.
func TestAnnotationsSearchLiveScopeItemNewerThanMirror(t *testing.T) {
	seedAnnotationSearchStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"PAPR2345","data":{"key":"PAPR2345","itemType":"journalArticle"}}`),
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/users/0/items/NEWP2345":
			_, _ = w.Write([]byte(`{"key":"NEWP2345","data":{"key":"NEWP2345","itemType":"journalArticle"}}`))
		case "/users/0/items":
			_, _ = w.Write([]byte("[]"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	for key, want := range map[string]int{"NEWP2345": 0, "ZZZZ2345": 3} {
		cmd := newAnnotationsSearchCmd(&rootFlags{asJSON: true, dataSource: "live", noCache: true})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"needle", "--scope", "item:" + key})
		err := cmd.Execute()
		got := 0
		if err != nil {
			got = ExitCode(err)
		}
		if got != want {
			t.Fatalf("--scope item:%s: exit %d (%v), want %d", key, got, err, want)
		}
	}
}

func TestAnnotationsSearchLiveItemScopeNeedsNoItemsSync(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })
	const owner = `{"key":"NEWP2345","data":{"itemType":"attachment","title":"New PDF"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/users/0/items/NEWP2345":
			fmt.Fprint(w, owner)
		case r.URL.Query().Get("itemType") == "annotation":
			fmt.Fprint(w, `[{"key":"ANNA2345","data":{"itemType":"annotation","parentItem":"NEWP2345","annotationText":"needle"}}]`)
		case r.URL.Query().Get("itemKey") == "NEWP2345":
			fmt.Fprint(w, "["+owner+"]")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	search := func(scope string) {
		t.Helper()
		cmd := newAnnotationsSearchCmd(&rootFlags{asJSON: true, dataSource: "auto"})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"needle", "--refresh", "--scope", scope})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%s: %v", scope, err)
		}
		env := decodeResultsArrayEnvelope(t, out.Bytes())
		if len(env.Results) != 1 || env.Results[0]["item_key"] != "NEWP2345" {
			t.Fatalf("%s: want the live PDF's annotation, got %v", scope, env.Results)
		}
	}
	search("item:NEWP2345")
	db, err := store.OpenWithContext(t.Context(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	err = db.SaveSyncState("collections", "", 0)
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("seed collections-only mirror: %v / %v", err, closeErr)
	}
	search("item:NEWP2345 AND item:NEWP2345")
}

// --scope names top-level items: a query that hits a paper's PDF selects the
// paper, as for export and timeline.
func TestAnnotationsSearchQueryScopeSelectsTopLevelItems(t *testing.T) {
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1")
	seedAnnotationSearchStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"PAPR2345","data":{"key":"PAPR2345","itemType":"journalArticle","title":"A Paper"}}`),
		json.RawMessage(`{"key":"PDFA2345","data":{"key":"PDFA2345","itemType":"attachment","contentType":"application/pdf","parentItem":"PAPR2345","title":"psychology.pdf"}}`),
		json.RawMessage(`{"key":"ANNA2345","data":{"key":"ANNA2345","itemType":"annotation","parentItem":"PDFA2345","annotationText":"needle"}}`),
	})
	cmd := newAnnotationsSearchCmd(&rootFlags{asJSON: true, dataSource: "local"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"needle", "--scope", "query:psychology"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("annotations search: %v", err)
	}
	if env := decodeResultsArrayEnvelope(t, out.Bytes()); len(env.Results) != 1 {
		t.Fatalf("results = %#v, want the paper's annotation", env.Results)
	}
}

// Owners are read in itemKey batches: one request per attachment and parent
// cost up to two requests per result.
func TestAnnotationsSearchLiveReadsOwnersInBatches(t *testing.T) {
	const n = 60
	anns := make([]string, 0, n)
	for i := range n {
		anns = append(anns, fmt.Sprintf(`{"key":"A%02d","data":{"key":"A%02d","itemType":"annotation","parentItem":"PDF%02d","annotationText":"needle"}}`, i, i, i))
	}
	var mu sync.Mutex
	owners := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/users/0/items" && q.Get("itemType") == "annotation":
			_, _ = w.Write([]byte("[" + strings.Join(anns, ",") + "]"))
		case (r.URL.Path == "/users/0/items" || r.URL.Path == "/users/0/items/top") && q.Get("itemKey") != "":
			mu.Lock()
			owners++
			mu.Unlock()
			var rows []string
			for _, key := range strings.Split(q.Get("itemKey"), ",") {
				if key == "PAPR2345" {
					rows = append(rows, `{"key":"PAPR2345","data":{"key":"PAPR2345","itemType":"journalArticle","title":"A Paper"}}`)
					continue
				}
				rows = append(rows, fmt.Sprintf(`{"key":%q,"data":{"key":%q,"itemType":"attachment","parentItem":"PAPR2345"}}`, key, key))
			}
			_, _ = w.Write([]byte("[" + strings.Join(rows, ",") + "]"))
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	cmd := newAnnotationsSearchCmd(&rootFlags{asJSON: true, dataSource: "live", noCache: true})
	cmd.SetArgs([]string{"needle", "--limit", "0"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("annotations search: %v", err)
	}
	env := decodeResultsArrayEnvelope(t, out.Bytes())
	if len(env.Results) != n || env.Results[n-1]["item_key"] != "PAPR2345" {
		t.Fatalf("got %d results, want %d owned by PAPR2345", len(env.Results), n)
	}
	// 60 attachments in two batches and their one parent in a third.
	if owners != 3 {
		t.Fatalf("owner requests = %d, want 3", owners)
	}
}
