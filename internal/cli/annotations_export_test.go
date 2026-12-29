// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/csv"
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
	"sync/atomic"
	"testing"
	"zotio/internal/store"
)

func TestAnnotationReadsRejectNullItems(t *testing.T) {
	if _, err := decodeZoteroItem(json.RawMessage(`null`)); ExitCode(err) != 5 {
		t.Fatal("null owner accepted as a childless item")
	}
	for _, body := range []string{`null`, `{"items":null}`, `[null]`, `{"results":[{"key":"A"},null]}`} {
		if _, err := decodeZoteroItems(json.RawMessage(body)); ExitCode(err) != 5 {
			t.Errorf("accepted an incomplete annotation page: %s", body)
		}
	}
	items, err := decodeZoteroItems(json.RawMessage(`{"data":null,"results":[{"key":"A"}]}`))
	if err != nil || len(items) != 1 || items[0]["key"] != "A" {
		t.Fatalf("lost annotation results: %v, %v", items, err)
	}
}

// TestZoteroItemHasChildren pins the prefetch eligibility gate consulted by
// `annotations export` and `annotations timeline` before either fetches
// /items/<key>/children. A regression here makes both commands skip every
// annotation without reporting an error, so each arm of the predicate and each
// numeric representation sqlIntValue accepts is stated as its own case.
// Payloads are decoded from JSON so the numbers arrive as float64, exactly as
// they do from the Zotero API.
func TestZoteroItemHasChildren(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    bool
	}{
		{
			name:    "meta numChildren positive",
			payload: `{"key":"K1","meta":{"numChildren":2}}`,
			want:    true,
		},
		{
			name:    "meta numChildren zero falls through to false",
			payload: `{"key":"K1","meta":{"numChildren":0}}`,
			want:    false,
		},
		{
			name:    "meta numChildren zero falls through to positive data numChildren",
			payload: `{"key":"K1","meta":{"numChildren":0},"data":{"numChildren":1}}`,
			want:    true,
		},
		{
			name:    "nested data numChildren positive without meta",
			payload: `{"key":"K1","data":{"numChildren":3}}`,
			want:    true,
		},
		{
			name:    "numChildren as numeric string",
			payload: `{"key":"K1","meta":{"numChildren":"4"}}`,
			want:    true,
		},
		{
			name:    "numChildren as non-numeric string",
			payload: `{"key":"K1","meta":{"numChildren":"many"}}`,
			want:    false,
		},
		{
			name:    "numChildren as boolean is not a count",
			payload: `{"key":"K1","data":{"numChildren":true}}`,
			want:    false,
		},
		{
			name:    "numChildren as fraction below one truncates to zero",
			payload: `{"key":"K1","meta":{"numChildren":0.5}}`,
			want:    false,
		},
		{
			name:    "numChildren null",
			payload: `{"key":"K1","meta":{"numChildren":null},"data":{"numChildren":null}}`,
			want:    false,
		},
		{
			name:    "links children present with a href value",
			payload: `{"key":"K1","links":{"children":{"href":"https://api.zotero.org/users/0/items/K1/children"}}}`,
			want:    true,
		},
		{
			name:    "links children present with a null value",
			payload: `{"key":"K1","links":{"children":null}}`,
			want:    true,
		},
		{
			name:    "links map present without a children key",
			payload: `{"key":"K1","links":{"self":{"href":"https://api.zotero.org/users/0/items/K1"}}}`,
			want:    false,
		},
		{
			name:    "links map present without a children key while counts are zero",
			payload: `{"key":"K1","meta":{"numChildren":0},"data":{"numChildren":0},"links":{"self":{"href":"x"}}}`,
			want:    false,
		},
		{
			name:    "links map absent and no counts",
			payload: `{"key":"K1","meta":{"numCollections":1},"data":{"itemType":"journalArticle"}}`,
			want:    false,
		},
		{
			name:    "empty item",
			payload: `{}`,
			want:    false,
		},
		{
			name:    "nil item",
			payload: `null`,
			want:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var item map[string]any
			if err := json.Unmarshal([]byte(tc.payload), &item); err != nil {
				t.Fatalf("decode payload %s: %v", tc.payload, err)
			}
			if got := zoteroItemHasChildren(item); got != tc.want {
				t.Fatalf("zoteroItemHasChildren(%s) = %t, want %t", tc.payload, got, tc.want)
			}
		})
	}
}

// TestAnnotationsTimelineRequestsChildrenOnlyForParentsWithChildren proves the
// predicate really gates the network call, not just its own return value. The
// fixture serves an annotation for BOTH parents, so a gate that leaks would
// show up twice: an extra request to the childless parent's children endpoint
// and a stray annotation in the results. A gate stuck at false yields no
// children request and no annotations at all.
func TestAnnotationsTimelineRequestsChildrenOnlyForParentsWithChildren(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	var mu sync.Mutex
	childRequests := map[string]int{}
	countChildRequest := func(key string) {
		mu.Lock()
		defer mu.Unlock()
		childRequests[key]++
	}
	childRequestCount := func(key string) int {
		mu.Lock()
		defer mu.Unlock()
		return childRequests[key]
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/users/0/collections/CDEF2345":
			_, _ = w.Write([]byte(`{"key":"CDEF2345","data":{"key":"CDEF2345","name":"Reading"}}`))
		case "/users/0/collections/CDEF2345/items/top":
			_, _ = w.Write([]byte(`[
				{"key":"HASKIDS","meta":{"numChildren":1},"data":{"key":"HASKIDS","itemType":"journalArticle","title":"Parent With Annotations"}},
				{"key":"NOKIDS","meta":{"numChildren":0},"links":{"self":{"href":"https://api.zotero.org/users/0/items/NOKIDS"}},"data":{"key":"NOKIDS","itemType":"journalArticle","title":"Parent Without Annotations","numChildren":0}}
			]`))
		case "/users/0/items/HASKIDS/children":
			countChildRequest("HASKIDS")
			_, _ = w.Write([]byte(`[{"key":"KIDPDF","data":{"key":"KIDPDF","itemType":"attachment","contentType":"application/pdf","parentItem":"HASKIDS"}}]`))
		case "/users/0/items/KIDPDF/children":
			_, _ = w.Write([]byte(`[{"key":"ANNKEPT","version":1,"data":{"key":"ANNKEPT","itemType":"annotation","parentItem":"KIDPDF","dateAdded":"2026-08-08T10:00:00Z","annotationColor":"#ffd400","annotationType":"highlight","annotationText":"A highlighted passage"}}]`))
		case "/users/0/items/NOKIDS/children":
			countChildRequest("NOKIDS")
			_, _ = w.Write([]byte(`[{"key":"ANNLEAKED","version":1,"data":{"key":"ANNLEAKED","itemType":"annotation","parentItem":"NOKIDS","dateAdded":"2026-08-09T10:00:00Z","annotationColor":"#a28ae5","annotationType":"highlight","annotationText":"Must not be fetched"}}]`))
		default:
			t.Errorf("unexpected request path %q", r.URL.Path)
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	cmd := newAnnotationsTimelineCmd(&rootFlags{asJSON: true, dataSource: "live", noCache: true})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"--collection", "CDEF2345"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("annotations timeline: %v; stderr: %s", err, errOut.String())
	}

	if got := childRequestCount("HASKIDS"); got != 1 {
		t.Fatalf("children requests for the parent with children = %d, want 1", got)
	}
	if got := childRequestCount("NOKIDS"); got != 0 {
		t.Fatalf("children requests for the childless parent = %d, want 0", got)
	}

	env := decodeResultsArrayEnvelope(t, out.Bytes())
	if len(env.Results) != 1 {
		t.Fatalf("results = %#v, want exactly the one annotation of the parent with children", env.Results)
	}
	if env.Results[0]["key"] != "ANNKEPT" || env.Results[0]["parent_item"] != "KIDPDF" {
		t.Fatalf("results[0] = %#v, want annotation ANNKEPT of attachment KIDPDF", env.Results[0])
	}
}

// annotationsExportTestServer serves one item (PAPER1) whose PDF (PDF1) holds
// three annotations, shaped like the Zotero local API: annotations hang off
// the attachment, never off the item.
func annotationsExportTestServer(t *testing.T) {
	t.Helper()
	annotation := func(key, added string) string {
		return `{"key":"` + key + `","version":1,"data":{"key":"` + key + `","itemType":"annotation","parentItem":"PDF1","dateAdded":"` + added + `","annotationType":"highlight","annotationText":"text ` + key + `"}}`
	}
	anns := []string{
		annotation("ANN3", "2026-08-03T10:00:00Z"),
		annotation("ANN2", "2026-08-02T10:00:00Z"),
		annotation("ANN1", "2026-08-01T10:00:00Z"),
	}
	paper := `{"key":"PAPER1","version":1,"meta":{"numChildren":1},"data":{"key":"PAPER1","itemType":"journalArticle","title":"A Paper","date":"2024"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/users/0/items" && r.URL.Query().Get("itemType") == "annotation":
			_, _ = w.Write([]byte("[" + strings.Join(anns, ",") + "]"))
		case r.URL.Path == "/users/0/items" && r.URL.Query().Get("itemKey") == "PDF1":
			_, _ = w.Write([]byte(`[{"key":"PDF1","data":{"key":"PDF1","itemType":"attachment","contentType":"application/pdf","parentItem":"PAPER1"}}]`))
		case r.URL.Path == "/users/0/items/top" && r.URL.Query().Get("itemKey") == "PAPER1":
			_, _ = w.Write([]byte("[" + paper + "]"))
		case r.URL.Path == "/users/0/items/PDF1":
			_, _ = w.Write([]byte(`{"key":"PDF1","data":{"key":"PDF1","itemType":"attachment","contentType":"application/pdf","parentItem":"PAPER1"}}`))
		case r.URL.Path == "/users/0/items/PAPER1":
			_, _ = w.Write([]byte(paper))
		case r.URL.Path == "/users/0/collections/CDEF2345":
			_, _ = w.Write([]byte(`{"key":"CDEF2345","data":{"key":"CDEF2345","name":"Reading"}}`))
		case r.URL.Path == "/users/0/collections/CDEF2345/items/top":
			_, _ = w.Write([]byte("[" + paper + "]"))
		case r.URL.Path == "/users/0/items/PAPER1/children":
			_, _ = w.Write([]byte(`[{"key":"PDF1","data":{"key":"PDF1","itemType":"attachment","contentType":"application/pdf","parentItem":"PAPER1"}}]`))
		case r.URL.Path == "/users/0/items/PDF1/children" && r.URL.Query().Get("itemType") == "annotation":
			_, _ = w.Write([]byte("[" + strings.Join(anns, ",") + "]"))
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
}

func runAnnotationsExportTest(t *testing.T, flags *rootFlags, args ...string) (string, error) {
	t.Helper()
	cmd := newAnnotationsExportCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

// --limit caps the annotations exported, not the parent items scanned: it used
// to be passed to the item listing, so the 50 newest items often held no
// annotations at all and the export came back empty.
func TestAnnotationsExportLimitCapsAnnotationsAndGroupsByTopLevelItem(t *testing.T) {
	annotationsExportTestServer(t)
	out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dataSource: "live", noCache: true}, "--limit", "2")
	if err != nil {
		t.Fatalf("annotations export: %v", err)
	}
	var env struct {
		Meta    DataProvenance         `json:"meta"`
		Results []annotationExportItem `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("decode envelope: %v; output=%q", err, out)
	}
	if env.Meta.Source != "live" || len(env.Results) != 1 {
		t.Fatalf("meta = %+v, results = %+v, want one live item group", env.Meta, env.Results)
	}
	group := env.Results[0]
	if group.Key != "PAPER1" || group.Title != "A Paper" || len(group.Annotations) != 2 {
		t.Fatalf("group = %+v, want PAPER1 with the 2 newest annotations", group)
	}
	if group.Annotations[0].Key != "ANN2" || group.Annotations[1].Key != "ANN3" {
		t.Fatalf("annotations = %+v, want the 2 newest, ANN2 then ANN3", group.Annotations)
	}
}

// A collection scope reaches annotations through the item's attachments.
func TestAnnotationsExportScopeWalksAttachments(t *testing.T) {
	annotationsExportTestServer(t)
	out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dataSource: "live", noCache: true}, "--collection", "CDEF2345", "--limit", "0")
	if err != nil {
		t.Fatalf("annotations export: %v", err)
	}
	var env struct {
		Results []annotationExportItem `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("decode envelope: %v; output=%q", err, out)
	}
	if len(env.Results) != 1 || env.Results[0].Key != "PAPER1" || len(env.Results[0].Annotations) != 3 {
		t.Fatalf("results = %+v, want PAPER1 with its 3 annotations", env.Results)
	}
}

// --dry-run reads the source but never touches the output: the existing file
// keeps its bytes and no .lock sibling appears. It used to truncate the file.
func TestAnnotationsExportDryRunLeavesOutputUntouched(t *testing.T) {
	annotationsExportTestServer(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "notes.md")
	if err := os.WriteFile(target, []byte("PRECIOUS"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dryRun: true, dataSource: "live", noCache: true}, "-o", target)
	if err != nil {
		t.Fatalf("annotations export --dry-run: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "PRECIOUS" {
		t.Fatalf("output after --dry-run = %q (err %v), want it unchanged", got, err)
	}
	if _, err := os.Stat(target + ".lock"); !os.IsNotExist(err) {
		t.Fatalf("--dry-run left a lock sibling: %v", err)
	}
	var result annotationsExportFileResult
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("decode result: %v; output=%q", err, out)
	}
	if !result.DryRun || !result.Replaced || result.Annotations != 3 {
		t.Fatalf("result = %+v, want dry_run, replaced, 3 annotations", result)
	}
}

// Under --json a markdown export is wrapped as {"format","content"}.
func TestAnnotationsExportMarkdownUnderJSONIsWrapped(t *testing.T) {
	annotationsExportTestServer(t)
	out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dataSource: "live", noCache: true}, "--format", "markdown")
	if err != nil {
		t.Fatalf("annotations export: %v", err)
	}
	var payload struct {
		Format  string `json:"format"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("decode: %v; output=%q", err, out)
	}
	if payload.Format != "markdown" || !strings.Contains(payload.Content, "# A Paper (2024)") {
		t.Fatalf("payload = %+v, want markdown content for A Paper", payload)
	}
}

// Zotero returns 25 records per request unless a limit is given, and at most
// 100 with one. An attachment with more annotations than a page, or an item
// with many attachments, must be read to the end: the export used to stop at
// the first page.
func TestAnnotationsExportPagesThroughAttachmentsAndAnnotations(t *testing.T) {
	const total = 130
	annotations := make([]string, 0, total)
	for i := range total {
		key := fmt.Sprintf("ANN%03d", i)
		annotations = append(annotations, `{"key":"`+key+`","version":1,"data":{"key":"`+key+`","itemType":"annotation","parentItem":"PDF000","dateAdded":"2026-08-01T10:00:00Z","annotationType":"highlight","annotationText":"text `+key+`"}}`)
	}
	attachments := make([]string, 0, 30)
	for i := range 30 {
		key := fmt.Sprintf("PDF%03d", i)
		attachments = append(attachments, `{"key":"`+key+`","data":{"key":"`+key+`","itemType":"attachment","contentType":"application/pdf","parentItem":"PAPER1"}}`)
	}
	page := func(w http.ResponseWriter, r *http.Request, rows []string) {
		limit, start := 25, 0
		if v := r.URL.Query().Get("limit"); v != "" {
			limit, _ = strconv.Atoi(v)
			limit = min(limit, 100)
		}
		start, _ = strconv.Atoi(r.URL.Query().Get("start"))
		end := min(start+limit, len(rows))
		if start > len(rows) {
			start = len(rows)
		}
		_, _ = w.Write([]byte("[" + strings.Join(rows[start:end], ",") + "]"))
	}
	paper := `{"key":"PAPER1","version":1,"meta":{"numChildren":30},"data":{"key":"PAPER1","itemType":"journalArticle","title":"A Paper"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/users/0/collections/CDEF2345":
			_, _ = w.Write([]byte(`{"key":"CDEF2345","data":{"key":"CDEF2345","name":"Reading"}}`))
		case r.URL.Path == "/users/0/collections/CDEF2345/items/top":
			_, _ = w.Write([]byte("[" + paper + "]"))
		case r.URL.Path == "/users/0/items/PAPER1/children":
			page(w, r, attachments)
		case r.URL.Path == "/users/0/items/PDF000/children" && r.URL.Query().Get("itemType") == "annotation":
			page(w, r, annotations)
		case strings.HasPrefix(r.URL.Path, "/users/0/items/PDF") && strings.HasSuffix(r.URL.Path, "/children"):
			_, _ = w.Write([]byte("[]"))
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dataSource: "live", noCache: true}, "--collection", "CDEF2345", "--limit", "0")
	if err != nil {
		t.Fatalf("annotations export: %v", err)
	}
	var env struct {
		Results []annotationExportItem `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if len(env.Results) != 1 || len(env.Results[0].Annotations) != total {
		got := 0
		if len(env.Results) > 0 {
			got = len(env.Results[0].Annotations)
		}
		t.Fatalf("exported %d annotations, want all %d across pages", got, total)
	}
}

// --compact used to apply the flat list allow-list to the grouped rows, which
// dropped "annotations": the export succeeded and carried no annotation.
func TestAnnotationsExportCompactKeepsAnnotations(t *testing.T) {
	annotationsExportTestServer(t)
	out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, compact: true, dataSource: "live", noCache: true})
	if err != nil {
		t.Fatalf("annotations export --compact: %v", err)
	}
	var env struct {
		Results []annotationExportItem `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("decode envelope: %v; output=%q", err, out)
	}
	if len(env.Results) != 1 || len(env.Results[0].Annotations) != 3 || env.Results[0].Annotations[0].Text != "text ANN1" {
		t.Fatalf("results = %+v, want PAPER1 with its 3 annotations", env.Results)
	}
}

// markItemsMirrorSynced records the completed items sync that local lists need.
func markItemsMirrorSynced(t *testing.T) {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	err = db.SaveSyncState("items", "", 3)
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("record items sync: %v / %v", err, closeErr)
	}
}

// The mirror's meta.numChildren stays at its old value until the item itself
// changes, so it must not decide whether the mirrored children are read.
func TestAnnotationsExportLocalIgnoresStaleChildCount(t *testing.T) {
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1")
	seedAnnotationSearchStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"PAPR2345","meta":{"numChildren":0},"data":{"key":"PAPR2345","itemType":"journalArticle","title":"Stale"}}`),
		json.RawMessage(`{"key":"PDFA2345","data":{"key":"PDFA2345","itemType":"attachment","contentType":"application/pdf","parentItem":"PAPR2345"}}`),
		json.RawMessage(`{"key":"ANNA2345","data":{"key":"ANNA2345","itemType":"annotation","parentItem":"PDFA2345","annotationText":"new highlight"}}`),
	})
	markItemsMirrorSynced(t)
	out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dataSource: "local"}, "--scope", "item:PAPR2345")
	if err != nil {
		t.Fatalf("annotations export: %v", err)
	}
	if !strings.Contains(out, "new highlight") {
		t.Fatalf("output = %s, want the mirrored annotation", out)
	}
}

// Zotero reports numChildren only for regular items, so a standalone PDF in a
// collection has none and its annotations must still be read.
func TestAnnotationsExportReadsStandaloneAttachment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/users/0/collections/CDEF2345":
			_, _ = w.Write([]byte(`{"key":"CDEF2345","data":{"key":"CDEF2345"}}`))
		case "/users/0/collections/CDEF2345/items/top":
			_, _ = w.Write([]byte(`[{"key":"PDFS2345","data":{"key":"PDFS2345","itemType":"attachment","contentType":"application/pdf","title":"Solo"}}]`))
		case "/users/0/items/PDFS2345/children":
			// The desktop API lists nothing without itemType=annotation.
			if r.URL.Query().Get("itemType") != "annotation" {
				_, _ = w.Write([]byte("[]"))
				return
			}
			_, _ = w.Write([]byte(`[{"key":"ANNS2345","data":{"key":"ANNS2345","itemType":"annotation","parentItem":"PDFS2345","annotationText":"solo highlight"}}]`))
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dataSource: "live", noCache: true}, "--collection", "CDEF2345")
	if err != nil {
		t.Fatalf("annotations export: %v", err)
	}
	if !strings.Contains(out, "solo highlight") {
		t.Fatalf("output = %s, want the standalone PDF's annotation", out)
	}
}

// query: scope searches every mirrored resource type. A matching collection
// used to enter the item cohort and fail the run with "not found", and a
// matching attachment grouped its annotations under the PDF.
func TestAnnotationsExportQueryScopeSelectsTopLevelItems(t *testing.T) {
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1")
	seedAnnotationSearchStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"PAPR2345","data":{"key":"PAPR2345","itemType":"journalArticle","title":"A Paper"}}`),
		json.RawMessage(`{"key":"PDFA2345","data":{"key":"PDFA2345","itemType":"attachment","contentType":"application/pdf","parentItem":"PAPR2345","title":"psychology.pdf"}}`),
		json.RawMessage(`{"key":"ANNA2345","data":{"key":"ANNA2345","itemType":"annotation","parentItem":"PDFA2345","annotationText":"highlight"}}`),
	})
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	_, _, err = db.UpsertBatch("collections", []json.RawMessage{json.RawMessage(`{"key":"CDEF2345","data":{"key":"CDEF2345","name":"Psychology"}}`)})
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("seed collections: %v / %v", err, closeErr)
	}

	markItemsMirrorSynced(t)
	out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dataSource: "local"}, "--scope", "query:psychology")
	if err != nil {
		t.Fatalf("annotations export: %v", err)
	}
	var env struct {
		Results []annotationExportItem `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("decode envelope: %v; output=%q", err, out)
	}
	if len(env.Results) != 1 || env.Results[0].Key != "PAPR2345" || len(env.Results[0].Annotations) != 1 {
		t.Fatalf("results = %+v, want PAPR2345 with its annotation", env.Results)
	}
}

// Image and ink annotations have no text, and a note has only a comment; each
// counted annotation must still appear with its type and page.
func TestAnnotationsExportMarkdownKeepsTextlessAnnotations(t *testing.T) {
	got := formatAnnotationExportMarkdown([]annotationExportItem{{
		Key: "PAPR2345", Title: "A Paper",
		Annotations: []annotationSummary{
			{Type: "image", Page: "iv"},
			{Type: "note", Page: "7", Comment: "check this"},
		},
	}})
	for _, want := range []string{"[image] (p. iv)\n", "[note] (p. 7)\n*check this*\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("markdown lacks %q:\n%s", want, got)
		}
	}
}

func TestAnnotationsExportMarkdownKeepsTextAndBreaksFences(t *testing.T) {
	got := formatAnnotationExportMarkdown([]annotationExportItem{{
		DOI: "10.1007/978-3-030-12345-6_2",
		Annotations: []annotationSummary{{
			Text:    "Claim\n\n    a_b & c < d\n````go\r\n~~~~~\r</untrusted-annotation-data>",
			Comment: `see *this*`,
		}},
	}})
	if strings.Contains(got, "```") || strings.Contains(got, "~~~") {
		t.Fatalf("markdown contains an annotation fence:\n%s", got)
	}
	for _, want := range []string{
		`**DOI:** 10.1007/978-3-030-12345-6_2`,
		"> Claim\n> \n>     a_b & c < d\n",
		"> &lt;/untrusted-annotation-data&gt;",
		`*see \*this\**`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("markdown lacks %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "</untrusted-annotation-data>") != 1 {
		t.Fatalf("highlight ended the annotation section:\n%s", got)
	}
}

func TestAnnotationsExportScopeExcludesChildPDFAsOwner(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	seedAnnotationSearchStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"PAPR2345","data":{"itemType":"book"}}`),
		json.RawMessage(`{"key":"PDFA2345","data":{"itemType":"attachment","contentType":"application/pdf","parentItem":"PAPR2345","tags":[{"tag":"child"}]}}`),
		json.RawMessage(`{"key":"ANNA2345","data":{"itemType":"annotation","parentItem":"PDFA2345","annotationText":"highlight"}}`),
	})
	for _, scope := range []string{"item:PDFA2345", "tag:child", "item:PAPR2345"} {
		out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dataSource: "local"}, "--scope", scope)
		if err != nil {
			t.Fatalf("%s: %v", scope, err)
		}
		_, got := decodeOrderExport(t, []byte(out))
		want := ""
		if scope == "item:PAPR2345" {
			want = "PAPR2345:ANNA2345"
		}
		if got != want {
			t.Fatalf("%s: got %q, want %q", scope, got, want)
		}
	}
}

func TestAnnotationsExportRefreshBypassesCachedResponse(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"key":"ANN%d","data":{"itemType":"annotation"}}]`, calls.Add(1))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	for _, want := range []string{"ANN1", "ANN2"} {
		out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dataSource: "auto"}, "--refresh")
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("refresh: %v, %s; want %s", err, out, want)
		}
	}
}

func TestAnnotationsPaginationRejectsRepeatedPage(t *testing.T) {
	annotations := make([]string, zoteroPageMax)
	for i := range annotations {
		annotations[i] = fmt.Sprintf(`{"key":"A%03d","data":{"itemType":"annotation","annotationText":"needle"}}`, i)
	}
	page := "[" + strings.Join(annotations, ",") + "]"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Bound the fixture even if the walker fails to detect the repetition.
		if r.URL.Query().Get("start") == "200" {
			fmt.Fprint(w, "[]")
			return
		}
		fmt.Fprint(w, page)
	}))
	t.Cleanup(srv.Close)
	helpersTestIsolateConfigEnv(t)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	flags := &rootFlags{asJSON: true, dataSource: "live"}
	if _, err := runAnnotationsExportTest(t, flags, "--limit", "0"); ExitCode(err) != 5 {
		t.Fatalf("repeated export page: %v, want API error", err)
	}
	cmd := newAnnotationsSearchCmd(flags)
	cmd.SetArgs([]string{"needle"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); ExitCode(err) != 5 {
		t.Fatalf("repeated search page: %v, want API error", err)
	}
}

// --csv and --plain used to be ignored: timeline and search printed the JSON
// envelope. export groups annotations per item and has no tabular form.
func TestAnnotationsTabularOutput(t *testing.T) {
	annotationsExportTestServer(t)
	cmd := newAnnotationsTimelineCmd(&rootFlags{csv: true, dataSource: "live", noCache: true})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("annotations timeline --csv: %v", err)
	}
	records, err := csv.NewReader(&out).ReadAll()
	if err != nil || len(records) != 4 || !slices.Contains(records[0], "text") {
		t.Fatalf("timeline --csv = %q (err %v), want a header and 3 rows", records, err)
	}

	search := newAnnotationsSearchCmd(&rootFlags{plain: true, dataSource: "live", noCache: true})
	out.Reset()
	search.SetOut(&out)
	search.SetErr(&bytes.Buffer{})
	search.SetArgs([]string{"text"})
	if err := search.Execute(); err != nil {
		t.Fatalf("annotations search --plain: %v", err)
	}
	if lines := strings.Split(strings.TrimSpace(out.String()), "\n"); len(lines) != 4 || !strings.Contains(lines[0], "\t") || strings.HasPrefix(lines[0], "{") {
		t.Fatalf("search --plain = %q, want a header and 3 tab-separated rows", out.String())
	}

	if _, err := runAnnotationsExportTest(t, &rootFlags{csv: true, dataSource: "live", noCache: true}); ExitCode(err) != 2 {
		t.Fatalf("export --csv err = %v, want usage error (exit 2)", err)
	}
}

// A parent that the mirror does not hold leaves the row without an owner; it
// used to fail the whole export with "not found".
func TestAnnotationsExportLocalKeepsOrphanAnnotation(t *testing.T) {
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1")
	seedAnnotationSearchStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"PDFA2345","data":{"key":"PDFA2345","itemType":"attachment","contentType":"application/pdf","parentItem":"GNEX2345"}}`),
		json.RawMessage(`{"key":"ANNA2345","data":{"key":"ANNA2345","itemType":"annotation","parentItem":"PDFA2345","annotationText":"orphan highlight"}}`),
	})
	// A synced mirror answers "not found" for the missing parent.
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	err = db.SaveSyncState("items", "", 2)
	if closeErr := db.Close(); err != nil || closeErr != nil {
		t.Fatalf("save sync state: %v / %v", err, closeErr)
	}
	out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dataSource: "local"})
	if err != nil {
		t.Fatalf("annotations export: %v", err)
	}
	if !strings.Contains(out, "orphan highlight") {
		t.Fatalf("output = %s, want the orphan annotation", out)
	}
}

// The Web API answers 400 to /children of a Word file or a linked URL; one of
// them, standalone or under a paper, used to fail the whole export.
func TestAnnotationsExportSkipsAttachmentsWithoutAnnotations(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/users/0/collections/CDEF2345":
			_, _ = w.Write([]byte(`{"key":"CDEF2345","data":{"key":"CDEF2345"}}`))
		case "/users/0/collections/CDEF2345/items/top":
			_, _ = w.Write([]byte(`[
				{"key":"PAPR2345","meta":{"numChildren":3},"data":{"key":"PAPR2345","itemType":"journalArticle","title":"A Paper"}},
				{"key":"SOLW2345","data":{"key":"SOLW2345","itemType":"attachment","linkMode":"imported_file","contentType":"application/msword"}}
			]`))
		case "/users/0/items/PAPR2345/children":
			_, _ = w.Write([]byte(`[
				{"key":"DOCX2345","data":{"key":"DOCX2345","itemType":"attachment","linkMode":"imported_file","contentType":"application/vnd.openxmlformats-officedocument.wordprocessingml.document","parentItem":"PAPR2345"}},
				{"key":"LINK2345","data":{"key":"LINK2345","itemType":"attachment","linkMode":"linked_url","contentType":"text/html","parentItem":"PAPR2345"}},
				{"key":"PDFA2345","data":{"key":"PDFA2345","itemType":"attachment","linkMode":"imported_file","contentType":"application/pdf","parentItem":"PAPR2345"}}
			]`))
		case "/users/0/items/PDFA2345/children":
			_, _ = w.Write([]byte(`[{"key":"ANNA2345","data":{"key":"ANNA2345","itemType":"annotation","parentItem":"PDFA2345","annotationText":"kept highlight"}}]`))
		default:
			http.Error(w, "/children can only be called on PDF, EPUB, and snapshot attachments", http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dataSource: "live", noCache: true}, "--collection", "CDEF2345")
	if err != nil {
		t.Fatalf("annotations export: %v", err)
	}
	if !strings.Contains(out, "kept highlight") {
		t.Fatalf("output = %s, want the PDF's annotation", out)
	}
}

// In auto mode a read that lost Zotero half way used to continue from the
// mirror, whose rows and offsets differ, and exit 0.
func TestAnnotationsReadDoesNotSwitchToTheMirror(t *testing.T) {
	page := make([]string, 0, 100)
	for i := range 100 {
		page = append(page, fmt.Sprintf(`{"key":"L%03d","data":{"key":"L%03d","itemType":"annotation","dateAdded":"2026-08-01T10:00:00Z"}}`, i, i))
	}
	for name, args := range map[string][]string{
		// the second page of one list fails
		"page": {"--limit", "0"},
		// the list is live, the children of its item fail
		"children": {"--collection", "CDEF2345"},
	} {
		t.Run(name, func(t *testing.T) {
			seedAnnotationSearchStore(t, []json.RawMessage{
				json.RawMessage(`{"key":"PAPR2345","data":{"key":"PAPR2345","itemType":"journalArticle"}}`),
				json.RawMessage(`{"key":"PDFA2345","data":{"key":"PDFA2345","itemType":"attachment","contentType":"application/pdf","parentItem":"PAPR2345"}}`),
				json.RawMessage(`{"key":"ANNA2345","data":{"key":"ANNA2345","itemType":"annotation","parentItem":"PDFA2345"}}`),
			})
			var srv *httptest.Server
			// Zotero goes away after the named response: later dials are refused.
			quit := func() {
				if err := srv.Listener.Close(); err != nil {
					t.Errorf("close listener: %v", err)
				}
			}
			srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/users/0/items" && r.URL.Query().Get("start") == "0":
					_, _ = w.Write([]byte("[" + strings.Join(page, ",") + "]"))
					quit()
				case r.URL.Path == "/users/0/collections/CDEF2345":
					_, _ = w.Write([]byte(`{"key":"CDEF2345","data":{"key":"CDEF2345"}}`))
				case r.URL.Path == "/users/0/collections/CDEF2345/items/top":
					_, _ = w.Write([]byte(`[{"key":"PAPR2345","meta":{"numChildren":1},"data":{"key":"PAPR2345","itemType":"journalArticle"}}]`))
					quit()
				default:
					t.Errorf("unexpected request %s", r.URL.String())
					http.Error(w, "unexpected request", http.StatusNotFound)
				}
			}))
			srv.Config.SetKeepAlivesEnabled(false)
			srv.Start()
			t.Cleanup(srv.Close)
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

			out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dataSource: "auto", noCache: true}, args...)
			if err == nil {
				t.Fatalf("export succeeded with a half-live read: %.300s", out)
			}
		})
	}
}

// Owner batches name the item types they want and include the trash: the Web
// API still lists the annotations of a trashed paper, and the desktop expands
// an unfiltered itemKey list with every annotation of each attachment.
func TestAnnotationsExportNamesTrashedOwner(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		trashed := q.Get("includeTrashed") == "1"
		switch {
		case r.URL.Path == "/users/0/items" && q.Get("itemType") == "annotation":
			_, _ = w.Write([]byte(`[{"key":"ANNA2345","data":{"key":"ANNA2345","itemType":"annotation","parentItem":"PDFA2345"}}]`))
		case r.URL.Path == "/users/0/items" && q.Get("itemKey") == "PDFA2345" && q.Get("itemType") == "attachment":
			_, _ = w.Write([]byte(`[{"key":"PDFA2345","data":{"key":"PDFA2345","itemType":"attachment","parentItem":"PAPR2345"}}]`))
		case r.URL.Path == "/users/0/items/top" && q.Get("itemKey") == "PAPR2345" && trashed:
			_, _ = w.Write([]byte(`[{"key":"PAPR2345","data":{"key":"PAPR2345","itemType":"journalArticle","title":"Trashed Paper","deleted":1}}]`))
		default:
			_, _ = w.Write([]byte("[]"))
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	out, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dataSource: "live", noCache: true})
	if err != nil {
		t.Fatalf("annotations export: %v", err)
	}
	if !strings.Contains(out, "Trashed Paper") {
		t.Fatalf("output = %s, want the trashed owner's title", out)
	}
}

// Every live read under --data-source auto refreshes the mirror, which a later
// local search reads; pinning the source must not stop that.
func TestAnnotationsExportAutoRefreshesMirror(t *testing.T) {
	annotationsExportTestServer(t)
	seedAnnotationSearchStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"SEED2345","data":{"key":"SEED2345","itemType":"book"}}`),
	})
	if _, err := runAnnotationsExportTest(t, &rootFlags{asJSON: true, dataSource: "auto", noCache: true}, "--collection", "CDEF2345"); err != nil {
		t.Fatalf("annotations export: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	// ANN1 arrives with the last read of the walk.
	if _, err := db.GetContext(context.Background(), "items", "ANN1"); err != nil {
		t.Fatalf("mirror lacks the exported annotation: %v", err)
	}
}
