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
	"testing"
)

func orderTestAnnotation(key, pdf, page, sortIndex, added string) string {
	return fmt.Sprintf(`{"key":%q,"version":1,"data":{"key":%q,"itemType":"annotation","parentItem":%q,"dateAdded":%q,"annotationType":"highlight","annotationText":"text %s","annotationPageLabel":%q,"annotationSortIndex":%q}}`,
		key, key, pdf, added, key, page, sortIndex)
}

// orderTestItems is a library of two papers. Its annotations are listed newest
// first, which is not reading order: PAPER2 was read last, and PAPER1's preface
// (page iv) was highlighted after page 12.
func orderTestItems() (papers, pdfs, anns []string) {
	for _, n := range []string{"1", "2"} {
		papers = append(papers, `{"key":"PAPER`+n+`","version":1,"meta":{"numChildren":1},"data":{"key":"PAPER`+n+`","itemType":"journalArticle","title":"Paper `+n+`"}}`)
		pdfs = append(pdfs, `{"key":"PDF`+n+`","version":1,"data":{"key":"PDF`+n+`","itemType":"attachment","contentType":"application/pdf","parentItem":"PAPER`+n+`"}}`)
	}
	anns = []string{
		orderTestAnnotation("BPAGE9", "PDF2", "9", "00008|000100|00100", "2026-08-05T10:00:00Z"),
		orderTestAnnotation("APREFACE", "PDF1", "iv", "00003|000100|00100", "2026-08-04T10:00:00Z"),
		orderTestAnnotation("APAGE3LOW", "PDF1", "3", "00012|000900|00500", "2026-08-03T10:00:00Z"),
		orderTestAnnotation("APAGE3TOP", "PDF1", "3", "00012|000100|00100", "2026-08-02T10:00:00Z"),
		orderTestAnnotation("APAGE12", "PDF1", "12", "00021|000100|00100", "2026-08-01T10:00:00Z"),
	}
	return papers, pdfs, anns
}

// orderTestServer serves orderTestItems. Total-Results is sent only when
// withTotal is set.
func orderTestServer(t *testing.T, withTotal bool) {
	t.Helper()
	papers, pdfs, anns := orderTestItems()
	list := func(w http.ResponseWriter, r *http.Request, rows []string) {
		if withTotal {
			w.Header().Set("Total-Results", strconv.Itoa(len(rows)))
		}
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		rows = rows[min(start, len(rows)):]
		if limit, _ := strconv.Atoi(r.URL.Query().Get("limit")); limit > 0 {
			rows = rows[:min(limit, len(rows))]
		}
		_, _ = w.Write([]byte("[" + strings.Join(rows, ",") + "]"))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path, query := strings.TrimPrefix(r.URL.Path, "/users/0"), r.URL.Query()
		byKeys := func(rows []string) []string {
			var kept []string
			for _, row := range rows {
				for _, key := range strings.Split(query.Get("itemKey"), ",") {
					if strings.HasPrefix(row, `{"key":"`+key+`"`) {
						kept = append(kept, row)
					}
				}
			}
			return kept
		}
		switch {
		case path == "/items" && query.Get("itemType") == "annotation":
			list(w, r, anns)
		case (path == "/items" || path == "/items/top") && query.Get("itemKey") != "":
			list(w, r, byKeys(append(slices.Clone(papers), pdfs...)))
		case path == "/collections/CDEF2345":
			_, _ = w.Write([]byte(`{"key":"CDEF2345","data":{"key":"CDEF2345","name":"Reading"}}`))
		case path == "/collections/CDEF2345/items/top":
			list(w, r, papers[:1])
		case path == "/items/PAPER1":
			_, _ = w.Write([]byte(papers[0]))
		case path == "/items/PAPER2":
			_, _ = w.Write([]byte(papers[1]))
		case path == "/items/PDF1":
			_, _ = w.Write([]byte(pdfs[0]))
		case path == "/items/PDF2":
			_, _ = w.Write([]byte(pdfs[1]))
		case path == "/items/PAPER1/children":
			list(w, r, pdfs[:1])
		case path == "/items/PDF1/children":
			list(w, r, anns[1:])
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

func runOrderExport(t *testing.T, flags *rootFlags, args ...string) (stdout, stderr string) {
	t.Helper()
	cmd := newAnnotationsExportCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("annotations export %v: %v", args, err)
	}
	return out.String(), errOut.String()
}

// decodeOrderExport returns the meta object and "ITEM:ANN,ANN" per group.
func decodeOrderExport(t *testing.T, data []byte) (map[string]any, string) {
	t.Helper()
	var env struct {
		Meta    map[string]any         `json:"meta"`
		Results []annotationExportItem `json:"results"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("decode envelope: %v; output=%q", err, data)
	}
	groups := make([]string, 0, len(env.Results))
	for _, item := range env.Results {
		groups = append(groups, item.Key+":"+strings.Join(keysOf(item.Annotations), ","))
	}
	return env.Meta, strings.Join(groups, " ")
}

func TestAnnotationsExportReadingOrderAndExtent(t *testing.T) {
	const all = "PAPER2:BPAGE9 PAPER1:APREFACE,APAGE3TOP,APAGE3LOW,APAGE12"
	const paper1 = "PAPER1:APREFACE,APAGE3TOP,APAGE3LOW,APAGE12"
	for _, tc := range []struct {
		name      string
		local     bool
		noTotal   bool
		args      []string
		want      string
		truncated bool
		total     any
		note      string
	}{
		{name: "library", want: all, total: 5.0},
		{name: "no limit", args: []string{"--limit", "0"}, want: all, total: 5.0},
		{name: "limit equal to the count is no cut", args: []string{"--limit", "5"}, want: all, total: 5.0},
		// The newest annotations are kept, then put in reading order.
		{name: "library cut", args: []string{"--limit", "4"}, want: "PAPER2:BPAGE9 PAPER1:APREFACE,APAGE3TOP,APAGE3LOW", truncated: true, total: 5.0, note: "4 of 5 annotations"},
		{name: "library cut, no count header", noTotal: true, args: []string{"--limit", "4"}, want: "PAPER2:BPAGE9 PAPER1:APREFACE,APAGE3TOP,APAGE3LOW", truncated: true, note: "4 annotations"},
		{name: "mirror", local: true, want: all, total: 5.0},
		{name: "mirror cut", local: true, args: []string{"--limit", "1"}, want: "PAPER2:BPAGE9", truncated: true, total: 5.0, note: "1 of 5 annotations"},
		{name: "scope", args: []string{"--collection", "CDEF2345"}, want: paper1, total: 4.0},
		{name: "scope cut", args: []string{"--collection", "CDEF2345", "--limit", "2"}, want: "PAPER1:APREFACE,APAGE3LOW", truncated: true, total: 4.0, note: "2 of 4 annotations"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := &rootFlags{asJSON: true, dataSource: "live", noCache: true}
			if tc.local {
				papers, pdfs, anns := orderTestItems()
				var rows []json.RawMessage
				for _, row := range slices.Concat(papers, pdfs, anns) {
					rows = append(rows, json.RawMessage(row))
				}
				seedNoteTemplateMirror(t, rows)
				markItemsMirrorSynced(t)
				flags.dataSource = "local"
			} else {
				orderTestServer(t, !tc.noTotal)
			}
			out, errOut := runOrderExport(t, flags, tc.args...)
			meta, got := decodeOrderExport(t, []byte(out))
			if got != tc.want {
				t.Errorf("order = %q, want %q", got, tc.want)
			}
			if meta["truncated"] != tc.truncated || meta["total"] != tc.total {
				t.Errorf("meta = %v, want truncated=%v total=%v", meta, tc.truncated, tc.total)
			}
			if tc.note == "" && strings.Contains(errOut, "--limit") {
				t.Errorf("stderr reports a cut that did not happen: %q", errOut)
			}
			if !strings.Contains(errOut, tc.note) {
				t.Errorf("stderr = %q, want %q", errOut, tc.note)
			}
			if strings.Contains(out, "ortIndex") || strings.Contains(out, "sort_index") {
				t.Errorf("the sort key leaked into the output: %s", out)
			}
		})
	}
}

func TestAnnotationsExportFileReportsTruncation(t *testing.T) {
	orderTestServer(t, true)
	flags := &rootFlags{asJSON: true, dataSource: "live", noCache: true}
	target := filepath.Join(t.TempDir(), "notes.json")
	out, errOut := runOrderExport(t, flags, "--output", target, "--limit", "4")
	var report map[string]any
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode report: %v; output=%q", err, out)
	}
	if report["truncated"] != true || report["total"] != 5.0 || report["annotations"] != 4.0 {
		t.Errorf("report = %v, want 4 annotations, truncated, total 5", report)
	}
	if !strings.Contains(errOut, "4 of 5 annotations") {
		t.Errorf("stderr = %q, want the truncation note", errOut)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if meta, _ := decodeOrderExport(t, data); meta["truncated"] != true || meta["total"] != 5.0 {
		t.Errorf("file meta = %v, want truncated, total 5", meta)
	}

	// A complete export keeps the report it always had.
	out, _ = runOrderExport(t, flags, "--output", target, "--limit", "0")
	if strings.Contains(out, "truncated") || strings.Contains(out, "total") {
		t.Errorf("complete export report = %s, want no truncation keys", out)
	}
}

// The commands that read annotations from the mirror share one order.
func TestAnnotationSummariesSortedUsesPosition(t *testing.T) {
	rows := []json.RawMessage{
		json.RawMessage(orderTestAnnotation("NOINDEX12", "PDF1", "12", "", "2026-01-01T00:00:00Z")),
		json.RawMessage(orderTestAnnotation("NOINDEX2", "PDF1", "2", "", "2026-01-02T00:00:00Z")),
		json.RawMessage(orderTestAnnotation("PAGE1", "PDF1", "1", "00010|000100|00100", "2026-01-01T00:00:00Z")),
		json.RawMessage(orderTestAnnotation("SAMELATER", "PDF1", "iv", "00003|000100|00100", "2026-01-04T00:00:00Z")),
		json.RawMessage(orderTestAnnotation("SAMEEARLIER", "PDF1", "iv", "00003|000100|00100", "2026-01-03T00:00:00Z")),
	}
	got := strings.Join(keysOf(annotationSummariesSorted(rows)), ",")
	if want := "SAMEEARLIER,SAMELATER,PAGE1,NOINDEX2,NOINDEX12"; got != want {
		t.Fatalf("order = %s, want %s", got, want)
	}
}

func TestAnnotationsExportEqualPositionsUseInstants(t *testing.T) {
	rows := []annotationRow{
		{Summary: annotationSummary{Key: "NEW", ParentItem: "PDF", sortIndex: "00001", DateAdded: "2026-01-02T09:00:00Z"}},
		{Summary: annotationSummary{Key: "OLD", ParentItem: "PDF", sortIndex: "00001", DateAdded: "2026-01-02T10:00:00+02:00"}},
	}
	got := groupAnnotationRows(rows)
	if len(got) != 1 || strings.Join(keysOf(got[0].Annotations), ",") != "OLD,NEW" {
		t.Fatalf("highlights at the same position: %+v, want the earlier instant first", got)
	}
}

// A live note template lists the highlights in the order of the mirror's.
func TestItemsNoteTemplateLiveUsesPosition(t *testing.T) {
	orderTestServer(t, true)
	cmd := newItemsNoteTemplateCmd(&rootFlags{dataSource: "live"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"PAPER1"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	last := -1
	for _, key := range []string{"APREFACE", "APAGE3TOP", "APAGE3LOW", "APAGE12"} {
		at := strings.Index(out.String(), "text "+key)
		if at <= last {
			t.Fatalf("%s is missing or out of reading order:\n%s", key, out.String())
		}
		last = at
	}
}
