// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"zotio/internal/store"
)

func seedCollectionGapsStore(t *testing.T) localQueryStore {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	items := []json.RawMessage{
		json.RawMessage(`{"key":"SRC","version":1,"data":{"key":"SRC","itemType":"journalArticle","title":"Seed Paper","DOI":"10.1000/source","collections":["COL"],"dateModified":"2026-01-02T00:00:00Z"}}`),
		json.RawMessage(`{"key":"HAVE","version":2,"data":{"key":"HAVE","itemType":"journalArticle","title":"Already Held","DOI":"10.1000/existing","dateModified":"2026-01-01T00:00:00Z"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	// The store persists top-level items with parent_key = '' — the query must
	// match that shape as-written; no fixture normalization (regression guard
	// for the parent_key IS NULL bug caught in review).
	return localQueryStore{db}
}

func TestBuildCollectionGapsReportRanksExcludesAndLooksUpOnlyTopTitles(t *testing.T) {
	db := seedCollectionGapsStore(t)

	coci := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decoded, err := url.PathUnescape(r.URL.EscapedPath())
		if err != nil || decoded != "/references/10.1000/source" {
			http.Error(w, "unexpected COCI path", http.StatusNotFound)
			t.Errorf("COCI path = escaped %q decoded %q err %v", r.URL.EscapedPath(), decoded, err)
			return
		}
		_, _ = w.Write([]byte(`[` +
			`{"cited":"10.1000/existing"},` +
			`{"cited":"10.1000/BETA"},` +
			`{"cited":"https://doi.org/10.1000/beta"},` +
			`{"cited":"10.1000/alpha"},` +
			`{"cited":"10.1000/gamma"}` +
			`]`))
	}))
	t.Cleanup(coci.Close)
	withBase(t, &collectionGapsOpenCitationsBase, coci.URL)

	ss := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("Semantic Scholar should not be queried when COCI returns references; got %s", r.URL.String())
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	t.Cleanup(ss.Close)
	withBase(t, &enrichSemanticScholarBase, ss.URL)

	var crossrefDOIs []string
	crossref := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decoded, err := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), "/works/"))
		if err != nil {
			t.Errorf("CrossRef path = %q: %v", r.URL.EscapedPath(), err)
			http.Error(w, "bad path", http.StatusBadRequest)
			return
		}
		crossrefDOIs = append(crossrefDOIs, decoded)
		title := map[string]string{
			"10.1000/beta":  "Beta Gap Title",
			"10.1000/alpha": "Alpha Gap Title",
		}[decoded]
		if title == "" {
			t.Errorf("CrossRef title lookup for non-top DOI %q", decoded)
			http.Error(w, "unexpected DOI", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"message": map[string]any{"title": []string{title}}})
	}))
	t.Cleanup(crossref.Close)
	withBase(t, &enrichCrossRefBase, crossref.URL)

	report, err := buildCollectionGapsReportWithCache(context.Background(), db, http.DefaultClient, nil, "COL", 10, 2)
	if err != nil {
		t.Fatalf("buildCollectionGapsReportWithCache: %v", err)
	}
	wantSummary := collectionGapsSummary{ItemsTotal: 1, ItemsScanned: 1, ReferencesSeen: 5, UniqueCitedDOIs: 4, AlreadyInLibrary: 1, Gaps: 3}
	if report.Summary != wantSummary {
		t.Fatalf("summary = %+v, want %+v", report.Summary, wantSummary)
	}
	if len(report.Rows) != 2 {
		t.Fatalf("rows = %+v, want top 2", report.Rows)
	}
	wantRows := []collectionGapRow{
		{Rank: 1, DOI: "10.1000/beta", Count: 2, Title: "Beta Gap Title", Action: "zotio import doi 10.1000/beta"},
		{Rank: 2, DOI: "10.1000/alpha", Count: 1, Title: "Alpha Gap Title", Action: "zotio import doi 10.1000/alpha"},
	}
	if !reflect.DeepEqual(report.Rows, wantRows) {
		t.Fatalf("rows = %+v, want %+v", report.Rows, wantRows)
	}
	if !reflect.DeepEqual(crossrefDOIs, []string{"10.1000/beta", "10.1000/alpha"}) {
		t.Fatalf("CrossRef title lookups = %v, want top rows only", crossrefDOIs)
	}
}

func TestFetchOutgoingReferenceDOIsFallsBackToSemanticScholarOnCOCIEmptyOrError(t *testing.T) {
	cases := []struct {
		name       string
		cociStatus int
		cociBody   string
	}{
		{name: "empty COCI", cociStatus: http.StatusOK, cociBody: `[]`},
		{name: "COCI error", cociStatus: http.StatusServiceUnavailable, cociBody: `temporarily unavailable`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			coci := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.cociStatus)
				_, _ = w.Write([]byte(tc.cociBody))
			}))
			t.Cleanup(coci.Close)
			withBase(t, &collectionGapsOpenCitationsBase, coci.URL)

			ss := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				decoded, err := url.PathUnescape(r.URL.EscapedPath())
				if err != nil || !strings.HasPrefix(decoded, "/paper/DOI:10.2000/source/references") {
					http.Error(w, "unexpected Semantic Scholar path", http.StatusNotFound)
					t.Errorf("Semantic Scholar path = escaped %q decoded %q err %v", r.URL.EscapedPath(), decoded, err)
					return
				}
				_, _ = w.Write([]byte(`{"data":[{"citedPaper":{"externalIds":{"MAG":"2101","DOI":"10.2000/ref","CorpusId":215416146},"title":"Fallback Reference"}}]}`))
			}))
			t.Cleanup(ss.Close)
			withBase(t, &enrichSemanticScholarBase, ss.URL)
			refs, err := fetchOutgoingReferences(context.Background(), http.DefaultClient, "10.2000/source", referenceFetchOptions{})
			if err != nil {
				t.Fatalf("fetchOutgoingReferences: %v", err)
			}
			if !reflect.DeepEqual(refs.DOIs, []string{"10.2000/ref"}) {
				t.Fatalf("refs = %v, want Semantic Scholar DOI fallback", refs.DOIs)
			}
			if refs.Titles["10.2000/ref"] != "Fallback Reference" {
				t.Fatalf("titles = %v, want Semantic Scholar reference title", refs.Titles)
			}
		})
	}
}

func runCollectionsGapsTestCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newCollectionsGapsCmd(&rootFlags{})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

// The command handler owns two flag bounds that buildCollectionGapsReportWithCache
// never sees: a negative --limit would make the scan query nonsensical and a
// negative --top would slice a negative ranking (0 means no limit for both).
// Both must surface as usage errors
// (exit 2), which is what shells and CI branch on to tell a caller mistake apart
// from a real failure.
func TestCollectionsGapsCmdRejectsOutOfRangeFlags(t *testing.T) {
	tests := []struct {
		name string
		flag string
		want string
	}{
		{name: "negative_limit", flag: "--limit=-1", want: "invalid --limit -1"},
		{name: "negative_top", flag: "--top=-1", want: "invalid --top -1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := runCollectionsGapsTestCmd(t, tt.flag, "COL"); err == nil {
				t.Fatalf("%s = nil error, want a usage error", tt.flag)
			} else if got := ExitCode(err); got != 2 {
				t.Fatalf("exit code = %d, want 2 (usage); err=%v", got, err)
			} else if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want it to name %q", err.Error(), tt.want)
			}
		})
	}
}

// No sync has run, so openStoreForRead finds no database file and returns a nil
// store. That must reach the caller as a precondition (exit 9) carrying the sync
// remediation, not as a nil-store panic inside the report builder: exit 9 is the
// code that tells CI to run sync and retry.
func TestCollectionsGapsCmdRequiresASyncedStore(t *testing.T) {
	restore := SnapshotGlobals()
	defer restore()
	setActiveGroupID("")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTIO_DEMO", "")
	t.Setenv("ZOTERO_HOME", "")
	t.Setenv("ZOTERO_DATA_DIR", "")
	dbPath, pathErr := defaultDBPath("zotio")
	if pathErr != nil {
		t.Fatalf("defaultDBPath: %v", pathErr)
	}
	wantDBPath := filepath.Join(os.Getenv("HOME"), ".local", "share", "zotio", "data.db")
	if dbPath != wantDBPath {
		t.Fatalf("defaultDBPath = %q, want %q under the test HOME", dbPath, wantDBPath)
	}

	_, err := runCollectionsGapsTestCmd(t, "COL")
	if err == nil {
		t.Fatal("gaps against an unsynced store = nil error, want a precondition error")
	}
	if got := ExitCode(err); got != 9 {
		t.Fatalf("exit code = %d, want 9 (precondition); err=%v", got, err)
	}
	if !strings.Contains(err.Error(), "zotio sync") {
		t.Fatalf("error = %q, want the sync remediation", err.Error())
	}
}

// A gap row is remote text end to end: the DOI arrives from COCI or Semantic
// Scholar and the title from Semantic Scholar or Crossref, so a third party,
// not the operator's own library, chooses these bytes. normalizedGapDOI only
// trims the edges, so an interior control byte survives it and the renderer
// has to fold it.
func TestPrintCollectionGapsReportRendersHostileRemoteTextAsInertData(t *testing.T) {
	const hostileDOI = "10.1000/a\tb\n== FAKE HEADING ==\x1b[31m"
	if got := normalizedGapDOI(hostileDOI); !strings.ContainsAny(got, "\t\n\x1b") {
		t.Fatalf("normalizedGapDOI(%q) = %q, want the control bytes this test drives to survive it", hostileDOI, got)
	}

	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	report := collectionGapsReport{
		CollectionKey: "COL",
		Summary:       collectionGapsSummary{ItemsScanned: 2, ReferencesSeen: 3, UniqueCitedDOIs: 3, AlreadyInLibrary: 1, Gaps: 2},
		Rows: []collectionGapRow{
			{Rank: 1, Count: 2, DOI: "10.1000/beta", Title: "Beta Gap Title", Action: gapImportActionPrefix + "10.1000/beta"},
			{Rank: 2, Count: 1, DOI: hostileDOI, Title: hostileLibraryText, Action: gapImportActionPrefix + hostileDOI},
		},
	}
	if err := printCollectionGapsReport(cmd, &rootFlags{group: "7"}, report); err != nil {
		t.Fatalf("printCollectionGapsReport: %v", err)
	}
	body := out.String()
	assertNoTerminalInjection(t, "collections gaps", body)
	assertOneRowPerRecord(t, "collections gaps", body, "RANK", 2)
	if !strings.Contains(body, "Summary: items scanned=2") {
		t.Fatalf("the summary line is gone:\n%q", body)
	}
	// The ACTION cell is pasted into a shell, so a newline there would forge a
	// second command line. The trusted command name is never what truncation
	// eats: it is printed whole beside the folded DOI.
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), gapImportActionPrefix) {
			t.Fatalf("a line begins with the import command, so a row forged a pasteable line of its own:\n%q", body)
		}
	}
	if got := strings.Count(body, " --group 7\n"); got != 2 {
		t.Errorf("%d import commands name the group, want 2:\n%q", got, body)
	}
	if got := strings.Count(body, gapImportActionPrefix); got != 2 {
		t.Fatalf("the ACTION column names %q %d times, want once per row:\n%q", gapImportActionPrefix, got, body)
	}
}

// One source returns references the library already holds while both reference
// providers fail for the other. The scan must say it is incomplete, name the
// failed source with its provider error, and count it as failed rather than
// scanned instead of reporting a clean zero-gap result.
func TestCollectionGapsReportsPartialSourceFailure(t *testing.T) {
	db := seedCollectionGapsStore(t)
	more := []json.RawMessage{
		json.RawMessage(`{"key":"SRC2","version":3,"data":{"key":"SRC2","itemType":"journalArticle","title":"Second Paper","DOI":"10.1000/other","collections":["COL"],"dateModified":"2026-01-01T12:00:00Z"}}`),
	}
	if _, _, err := db.UpsertBatch("items", more); err != nil {
		t.Fatalf("seed second source: %v", err)
	}

	coci := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.EscapedPath(), "source") {
			_, _ = w.Write([]byte(`[{"cited":"10.1000/existing"}]`))
			return
		}
		http.Error(w, "COCI down", http.StatusInternalServerError)
	}))
	t.Cleanup(coci.Close)
	withBase(t, &collectionGapsOpenCitationsBase, coci.URL)
	ss := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "S2 down", http.StatusInternalServerError)
	}))
	t.Cleanup(ss.Close)
	withBase(t, &enrichSemanticScholarBase, ss.URL)

	report, err := buildCollectionGapsReportWithCache(context.Background(), db, http.DefaultClient, nil, "COL", 10, 5)
	if err != nil {
		t.Fatalf("buildCollectionGapsReportWithCache: %v", err)
	}
	if !report.Incomplete || report.Summary.ItemsScanned != 1 || report.Summary.ItemsFailed != 1 || report.Summary.Gaps != 0 {
		t.Fatalf("report = %+v, want incomplete with one scanned, one failed, zero gaps", report)
	}
	var failed []referenceSourceSummary
	for _, source := range report.Sources {
		if source.Error != "" {
			failed = append(failed, source)
		}
	}
	if len(failed) != 1 || failed[0].Key != "SRC2" || !strings.Contains(failed[0].Error, "500") {
		t.Fatalf("failed sources = %+v, want SRC2 with its provider error", failed)
	}

	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := printCollectionGapsReport(cmd, &rootFlags{}, report); err != nil {
		t.Fatalf("printCollectionGapsReport: %v", err)
	}
	if !strings.Contains(out.String(), "INCOMPLETE: 1 source item(s) could not be scanned") || !strings.Contains(out.String(), "SRC2") {
		t.Fatalf("human output does not mark the partial scan:\n%s", out.String())
	}
}

// stubGapProviders points every reference provider at one server that reports
// cited for each source.
func stubGapProviders(t *testing.T, cited string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/coci/") {
			_, _ = w.Write([]byte(cited))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &collectionGapsOpenCitationsBase, srv.URL+"/coci")
	withBase(t, &enrichSemanticScholarBase, srv.URL+"/s2")
	withBase(t, &enrichCrossRefBase, srv.URL+"/crossref")
}

func TestCollectionGapsHonorsCancellationDuringTitleLookup(t *testing.T) {
	db := seedCollectionGapsStore(t)
	stubGapProviders(t, `[{"cited":"10.1000/gap"}]`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		http.Error(w, "stopped", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	withBase(t, &enrichCrossRefBase, srv.URL)
	_, err := buildCollectionGapsReportWithCache(ctx, db, http.DefaultClient, nil, "COL", 0, 0)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("title lookup returned %v, want cancellation instead of a successful report", err)
	}
}

func TestCollectionGapsTreatsExtraDOIsAsHeldAndIgnoresTrash(t *testing.T) {
	db := seedStoreWithItems(t, []json.RawMessage{
		json.RawMessage(`{"key":"SRC","data":{"key":"SRC","itemType":"journalArticle","DOI":"10.1000/source","collections":["COL"]}}`),
		json.RawMessage(`{"key":"BOOK","data":{"key":"BOOK","itemType":"book","extra":"Citation Key: x\nDOI: https://doi.org/10.1000/IN-EXTRA"}}`),
		json.RawMessage(`{"key":"BIN","data":{"key":"BIN","itemType":"journalArticle","DOI":"10.1000/trashed","collections":["COL"]}}`),
	})
	trashInMirror(t, db.Store, "BIN")
	stubGapProviders(t, `[{"cited":"10.1000/in-extra"},{"cited":"10.1000/trashed"}]`)

	report, err := buildCollectionGapsReportWithCache(context.Background(), db, http.DefaultClient, nil, "COL", 0, 0)
	if err != nil {
		t.Fatalf("build report: %v", err)
	}
	if report.Summary.ItemsScanned != 1 || report.Summary.AlreadyInLibrary != 1 || len(report.Rows) != 1 || report.Rows[0].DOI != "10.1000/trashed" {
		t.Fatalf("summary = %+v rows = %+v; want one source, the Extra DOI held, the trashed DOI a gap", report.Summary, report.Rows)
	}
}

func TestCollectionsGapsSaysWhenLimitLeavesItemsUnscanned(t *testing.T) {
	seedCommandMirror(t, true,
		`{"key":"S1","data":{"key":"S1","itemType":"journalArticle","DOI":"10.1000/s1","collections":["COL"]}}`,
		`{"key":"S2","data":{"key":"S2","itemType":"journalArticle","DOI":"10.1000/s2","collections":["COL"]}}`,
		`{"key":"S3","data":{"key":"S3","itemType":"journalArticle","DOI":"10.1000/s3","collections":["COL"]}}`,
	)
	stubGapProviders(t, `[{"cited":"10.1000/gap"}]`)

	for _, asJSON := range []bool{false, true} {
		cmd := newCollectionsGapsCmd(&rootFlags{asJSON: asJSON, noCache: true})
		var stdout, stderr bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"COL", "--limit", "1"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("json=%v: %v", asJSON, err)
		}
		if got := stderr.String(); !strings.Contains(got, "2 of 3 DOI-bearing collection items") {
			t.Errorf("json=%v: stderr = %q, want the unscanned count", asJSON, got)
		}
	}
}

// JSON readers do not see the stderr warning, so the summary carries the
// collection's DOI item total. A --limit cut alone stays a complete, exit 0 run.
func TestCollectionsGapsJSONReportsItemsTotal(t *testing.T) {
	seedCommandMirror(t, true,
		`{"key":"S1","data":{"key":"S1","itemType":"journalArticle","DOI":"10.1000/s1","collections":["COL"]}}`,
		`{"key":"S2","data":{"key":"S2","itemType":"journalArticle","DOI":"10.1000/s2","collections":["COL"]}}`,
		`{"key":"S3","data":{"key":"S3","itemType":"journalArticle","DOI":"10.1000/s3","collections":["COL"]}}`,
		`{"key":"NODOI","data":{"key":"NODOI","itemType":"book","collections":["COL"]}}`,
		`{"key":"ELSEWHERE","data":{"key":"ELSEWHERE","itemType":"journalArticle","DOI":"10.1000/elsewhere"}}`,
	)
	stubGapProviders(t, `[{"cited":"10.1000/gap"}]`)

	for _, tt := range []struct {
		name, limit string
		compact     bool
		wantScanned int
	}{
		{name: "limited", limit: "1", wantScanned: 1},
		{name: "limited_compact", limit: "1", compact: true, wantScanned: 1},
		{name: "unlimited", limit: "0", wantScanned: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newCollectionsGapsCmd(&rootFlags{asJSON: true, compact: tt.compact, noCache: true})
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetArgs([]string{"COL", "--limit", tt.limit})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("execute: %v", err)
			}
			var got struct {
				Summary    map[string]int `json:"summary"`
				Incomplete *bool          `json:"incomplete"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				t.Fatalf("decode %q: %v", stdout.String(), err)
			}
			if got.Summary["items_total"] != 3 || got.Summary["items_scanned"] != tt.wantScanned {
				t.Errorf("summary = %v, want items_total 3 and items_scanned %d", got.Summary, tt.wantScanned)
			}
			if got.Incomplete == nil || *got.Incomplete {
				t.Errorf("incomplete = %v, want false", got.Incomplete)
			}
		})
	}
}
