// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// preprintDetectStubGetter is a fake zoteroGetter serving one canned page per
// query shape. Both candidate sources paginate through fetchZoteroItems, which
// stops at the first short page, so one response per source is enough.
type preprintDetectStubGetter struct {
	t     *testing.T
	pages map[string][]map[string]any
}

func (s *preprintDetectStubGetter) Get(path string, params map[string]string) (json.RawMessage, error) {
	// The fake must mirror the real query shapes: fetchPreprintCheckCandidates
	// pages /items with itemType=preprint and /items/top with q=arxiv.
	// Ignoring path and serving the arXiv page for any non-preprint query
	// let a dropped q=arxiv or a wrong endpoint pass.
	if want := map[bool]string{true: "/items/top", false: "/items"}[params["q"] != ""]; path != want {
		return nil, fmt.Errorf("stub Get path = %q, want %s", path, want)
	}
	if params["start"] != "0" && params["start"] != "" {
		return json.RawMessage(`[]`), nil
	}
	var items []map[string]any
	switch {
	case params["itemType"] == "preprint" && params["q"] == "":
		items = s.pages["preprint"]
	case params["q"] == "arxiv" && params["itemType"] == "":
		items = s.pages["arxiv"]
	default:
		return nil, fmt.Errorf("stub Get params = %#v, want itemType=preprint or q=arxiv", params)
	}
	raw, err := json.Marshal(items)
	if err != nil {
		s.t.Fatalf("marshal stub items: %v", err)
	}
	return raw, nil
}

// fetchArxivPreprintCandidates had no command-level witness: the arXiv-ID
// filter and cross-source dedup could regress (dropping every candidate or
// double-reporting) while CI stayed green.
func TestFetchArxivPreprintCandidatesFiltersAndDedups(t *testing.T) {
	withArxiv := map[string]any{"key": "PUB1", "title": "Published paper", "url": "https://arxiv.org/abs/2301.00001"}
	withoutArxiv := map[string]any{"key": "DRAFT1", "title": "Draft without identifier", "itemType": "preprint"}
	// ARXIVONLY exists only in the q=arxiv source: dropping that query must
	// lose it, so the test proves the second candidate source is queried.
	arxivOnly := map[string]any{"key": "ARXIVONLY", "title": "Found only by q=arxiv", "url": "https://arxiv.org/abs/2301.00003"}
	stub := &preprintDetectStubGetter{t: t, pages: map[string][]map[string]any{
		"preprint": {withArxiv, withoutArxiv},
		"arxiv":    {withArxiv, arxivOnly},
	}}

	candidates, err := fetchArxivPreprintCandidates(stub, 20)
	if err != nil {
		t.Fatalf("fetchArxivPreprintCandidates: %v", err)
	}
	got := map[string]bool{}
	for _, c := range candidates {
		got[zoteroString(c, "key")] = true
	}
	for _, want := range []string{"PUB1", "ARXIVONLY"} {
		if !got[want] {
			t.Errorf("candidates missing %q (got keys %v); q=arxiv source may not have been queried", want, got)
		}
	}
	if got["DRAFT1"] {
		t.Errorf("candidates contain DRAFT1 (got keys %v); the arXiv-ID filter did not drop the identifier-less draft", got)
	}
	if len(candidates) != 2 {
		keys := make([]string, 0, len(candidates))
		for _, c := range candidates {
			keys = append(keys, zoteroString(c, "key"))
		}
		t.Fatalf("candidates = %v, want [PUB1 ARXIVONLY] (arxiv-only, deduped across sources)", keys)
	}
}

// preprintCheckFindings maps published results to agent-consumable Findings.
// The mapping (Kind, evidence, autofix flag, remediation command) was
// unexercised: a dropped or malformed published finding would pass CI.
func TestPreprintCheckFindingsMapsPublishedResults(t *testing.T) {
	results := []preprintCheckResult{
		{Key: "PUB1", Title: "Published paper", ArxivID: "2301.00001", Status: "published", DOI: "10.1145/1234567.890123", Venue: "Journal of Tests", Year: 2024},
		{Key: "DRAFT1", Title: "Still a preprint", ArxivID: "2301.00002", Status: "preprint"},
	}

	findings := preprintCheckFindings(results)
	if len(findings) != 1 {
		t.Fatalf("findings = %d, want 1 (the preprint-only result maps to nothing)", len(findings))
	}
	finding := findings[0]
	if finding.Kind != "preprint_published" {
		t.Errorf("Kind = %q, want preprint_published", finding.Kind)
	}
	if finding.ItemKey != "PUB1" || finding.Title != "Published paper" {
		t.Errorf("finding targets %q/%q, want PUB1/Published paper", finding.ItemKey, finding.Title)
	}
	for key, want := range map[string]any{
		"arxiv_id": "2301.00001",
		"doi":      "10.1145/1234567.890123",
		"status":   "published",
		"venue":    "Journal of Tests",
		"year":     2024,
	} {
		if finding.Evidence[key] != want {
			t.Errorf("evidence[%q] = %#v, want %#v (full evidence: %#v)", key, finding.Evidence[key], want, finding.Evidence)
		}
	}
	if !finding.Autofixable {
		t.Error("Autofixable = false, want true so the fix subcommand is offered")
	}
	if finding.RecommendedAction == nil || finding.RecommendedAction.Command != "zotio items preprint-check fix" {
		t.Errorf("RecommendedAction = %#v, want the preprint-check fix command", finding.RecommendedAction)
	}

	if len(preprintCheckFindings([]preprintCheckResult{{Key: "D", Status: "preprint"}})) != 0 {
		t.Fatal("preprint-only results produced findings, want none")
	}
}

// checkPreprintCandidate wires one Zotero candidate through both metadata
// providers. The stub transport answers both hosts, so this exercises the
// published path end to end without network and without the command's
// inter-item sleep.
func TestCheckPreprintCandidateResolvesPublished(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Hostname() {
		case "export.arxiv.org":
			// The arXiv query must carry this candidate's ID: sending
			// 2301.00002 for PUB1 used to return the same DOI fixture and
			// still mark it published.
			if got := req.URL.Query().Get("id_list"); got != "2301.00001" {
				return nil, fmt.Errorf("arXiv id_list = %q, want 2301.00001 for PUB1", got)
			}
			return testHTTPResponse(http.StatusOK, arxivAtomFeedXML(`<id>http://arxiv.org/abs/2301.00001v2</id><arxiv:doi>10.1145/1234567.890123</arxiv:doi>`)), nil
		case "api.crossref.org":
			// lookupCrossrefDOI escapes the DOI into the path, so the slash
			// arrives as %2F; pin the escaped form to catch a wrong DOI too.
			if got := req.URL.EscapedPath(); got != "/works/10.1145%2F1234567.890123" {
				return nil, fmt.Errorf("CrossRef path = %q, want /works/10.1145%%2F1234567.890123", got)
			}
			return testHTTPResponse(http.StatusOK, crossrefWorkJSON("10.1145/1234567.890123", "Journal of Tests", 2024)), nil
		default:
			t.Fatalf("unexpected host %q", req.URL.Hostname())
			return nil, nil
		}
	})
	httpClient := &http.Client{Transport: transport}

	published, err := checkPreprintCandidate(context.Background(),
		map[string]any{"key": "PUB1", "title": "Published paper", "url": "https://arxiv.org/abs/2301.00001"},
		httpClient)
	if err != nil {
		t.Fatalf("checkPreprintCandidate: %v", err)
	}
	if published.Status != "published" || published.DOI != "10.1145/1234567.890123" || published.Venue != "Journal of Tests" || published.Year != 2024 {
		t.Fatalf("published result = %+v, want the CrossRef match recorded", published)
	}
	if findings := preprintCheckFindings([]preprintCheckResult{published}); len(findings) != 1 || findings[0].ItemKey != "PUB1" {
		t.Fatalf("findings for resolved candidate = %#v, want one finding for PUB1", findings)
	}

	control, err := checkPreprintCandidate(context.Background(),
		map[string]any{"key": "DRAFT1", "title": "Draft", "url": "https://arxiv.org/abs/2301.00002"},
		&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() == "export.arxiv.org" {
				if got := req.URL.Query().Get("id_list"); got != "2301.00002" {
					return nil, fmt.Errorf("arXiv id_list = %q, want 2301.00002 for DRAFT1", got)
				}
				return testHTTPResponse(http.StatusOK, arxivAtomFeedXML(`<id>http://arxiv.org/abs/2301.00002</id>`)), nil
			}
			t.Fatalf("unexpected host %q (no external DOI means no CrossRef call)", req.URL.Hostname())
			return nil, nil
		})})
	if err != nil {
		t.Fatalf("checkPreprintCandidate (control): %v", err)
	}
	if control.Status != "preprint" {
		t.Fatalf("control status = %q, want preprint", control.Status)
	}
}

// An arXiv feed with no entry at all says nothing about the paper. It must
// surface as a lookup error: reading it as "no external DOI" tells the operator
// a published preprint is still a preprint, and the finding never appears.
func TestCheckPreprintCandidateRejectsEmptyArxivFeed(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() != "export.arxiv.org" {
			t.Fatalf("unexpected host %q: an empty feed must stop before CrossRef", req.URL.Hostname())
		}
		return testHTTPResponse(http.StatusOK, `<?xml version="1.0" encoding="UTF-8"?><feed xmlns="http://www.w3.org/2005/Atom"></feed>`), nil
	})}
	result, err := checkPreprintCandidate(context.Background(),
		map[string]any{"key": "PUB1", "title": "Published paper", "url": "https://arxiv.org/abs/2301.00001"},
		client)
	if err == nil || !strings.Contains(err.Error(), "2301.00001") || !strings.Contains(err.Error(), "no entries") {
		t.Fatalf("checkPreprintCandidate = %+v, %v; want an error naming the arXiv ID and the empty feed, not Status preprint", result, err)
	}
}

// runPreprintCheckCmd executes the preprint-check command against a stub
// Zotero server holding one arXiv-linked item, with arXiv and CrossRef
// answered by the given transport.
func runPreprintCheckCmd(t *testing.T, providers roundTripFunc) (string, error) {
	t.Helper()
	zoteroServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(strings.TrimSuffix(r.URL.Path, "/top"), "/items") {
			_, _ = w.Write([]byte(`[{
				"key":"PUB1","version":3,
				"data":{"key":"PUB1","itemType":"preprint","title":"Published paper","url":"https://arxiv.org/abs/2401.00001"}
			}]`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(zoteroServer.Close)

	savedTransport := http.DefaultTransport
	withDefaultTransport(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "export.arxiv.org", "api.crossref.org":
			return providers(req)
		default:
			return savedTransport.RoundTrip(req)
		}
	}))

	t.Setenv("ZOTERO_BASE_URL", zoteroServer.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	flags := &rootFlags{asJSON: true, timeout: time.Second}
	cmd := newItemsPreprintCheckCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--limit", "1"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.ExecuteContext(context.Background())
	return out.String(), err
}

func TestItemsPreprintCheckReportsPublishedPreprints(t *testing.T) {
	out, err := runPreprintCheckCmd(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "export.arxiv.org" {
			return testHTTPResponse(http.StatusOK, arxivAtomFeedXML(`<id>http://arxiv.org/abs/2401.00001</id><arxiv:doi>10.2000/published</arxiv:doi>`)), nil
		}
		return testHTTPResponse(http.StatusOK, crossrefWorkJSON("10.2000/published", "Journal", 2025)), nil
	})
	if err != nil {
		t.Fatalf("preprint-check: %v", err)
	}
	var report FindingsReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode report %q: %v", out, err)
	}
	if len(report.Findings) != 1 {
		t.Fatalf("findings = %+v, want one published preprint", report.Findings)
	}
	if f := report.Findings[0]; f.Kind != "preprint_published" || f.ItemKey != "PUB1" {
		t.Fatalf("finding = %+v, want preprint_published for PUB1", f)
	}
	if !strings.Contains(out, "10.2000/published") {
		t.Fatalf("output %q lacks the published DOI", out)
	}
}

func TestItemsPreprintCheckReportsProviderErrorsAsDegraded(t *testing.T) {
	out, err := runPreprintCheckCmd(t, func(req *http.Request) (*http.Response, error) {
		return testHTTPResponse(http.StatusInternalServerError, "upstream down"), nil
	})
	var ce *cliError
	if !errors.As(err, &ce) || ce.code != 13 {
		t.Fatalf("err = %v, want degraded exit 13", err)
	}
	var report FindingsReport
	if jerr := json.Unmarshal([]byte(out), &report); jerr != nil {
		t.Fatalf("output is not a findings report: %v\n%s", jerr, out)
	}
	if len(report.Errors) != 1 || report.Errors[0].ItemKey != "PUB1" || report.Errors[0].ArxivID != "2401.00001" || !strings.Contains(report.Errors[0].Error, "500") {
		t.Fatalf("errors = %+v, want PUB1/2401.00001 with HTTP 500", report.Errors)
	}
}

// preprintSearchStub answers item lists the way Zotero desktop does: a q search
// without qmode=everything looks at titles only, /items/top holds no child
// items, and lists are paged.
type preprintSearchStub []map[string]any

func (s preprintSearchStub) Get(path string, params map[string]string) (json.RawMessage, error) {
	matched := []map[string]any{}
	for _, item := range s {
		if strings.HasSuffix(path, "/top") && zoteroString(item, "parentItem") != "" {
			continue
		}
		if want := params["itemType"]; want != "" && zoteroString(item, "itemType") != want {
			continue
		}
		if q := params["q"]; q != "" {
			text := zoteroString(item, "title")
			if params["qmode"] == "everything" {
				text += " " + zoteroString(item, "url") + " " + zoteroString(item, "extra")
			}
			if !strings.Contains(strings.ToLower(text), q) {
				continue
			}
		}
		matched = append(matched, item)
	}
	start, _ := strconv.Atoi(params["start"])
	matched = matched[min(start, len(matched)):]
	if limit, _ := strconv.Atoi(params["limit"]); limit > 0 {
		matched = matched[:min(limit, len(matched))]
	}
	return json.Marshal(matched)
}

// A wide search hit is a candidate only when the item is itself an arXiv record
// without a published DOI; fix would otherwise write another paper's DOI.
func TestFetchArxivPreprintCandidatesSkipsMentionsAndPublishedItems(t *testing.T) {
	library := preprintSearchStub{
		{"key": "DATASET", "itemType": "dataset", "DOI": "", "extra": "Companion paper: https://arxiv.org/abs/2101.00001"},
		{"key": "COMMENT", "itemType": "journalArticle", "DOI": "", "extra": "Comment on arXiv:2101.00001"},
		{"key": "PUBLISHED", "itemType": "journalArticle", "DOI": "10.1000/other", "extra": "arXiv: 2101.00001 [hep-ph]"},
		{"key": "CHAPTER", "itemType": "bookSection", "extra": "DOI: 10.2000/journal\narXiv: 2101.00001"},
		{"key": "SELFDOI", "itemType": "journalArticle", "DOI": "10.48550/arXiv.2101.00002", "extra": "Comment on arXiv:2101.00001\narXiv: 2101.00002"},
	}
	for name, fetch := range map[string]func(zoteroGetter, int) ([]map[string]any, error){
		"check": fetchArxivPreprintCandidates, "fix": fetchPreprintCheckFixCandidates,
	} {
		candidates, err := fetch(library, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(candidates) != 1 || zoteroString(candidates[0], "key") != "SELFDOI" {
			t.Fatalf("%s: candidates = %v, want only SELFDOI", name, candidates)
		}
		if id := ownArxivID(candidates[0]); id != "2101.00002" {
			t.Errorf("%s: arXiv ID = %q, want the item's own 2101.00002", name, id)
		}
	}
}

// Preprints of other servers have nothing to look up and must not use up the
// limit, or fix plans nothing for the items preprint-check reported.
func TestFetchPreprintCheckFixCandidatesLimitCountsArxivItems(t *testing.T) {
	library := preprintSearchStub{
		{"key": "BIO1", "itemType": "preprint", "title": "a"},
		{"key": "BIO2", "itemType": "preprint", "title": "b"},
		{"key": "ARX1", "itemType": "preprint", "title": "c", "url": "https://arxiv.org/abs/2101.00001"},
		{"key": "ARX2", "itemType": "preprint", "title": "d", "url": "https://arxiv.org/abs/2101.00002"},
	}
	candidates, err := fetchPreprintCheckFixCandidates(library, 1)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(candidates); n != 3 || zoteroString(candidates[n-1], "key") != "ARX1" {
		t.Fatalf("candidates = %v, want both unchecked preprints and ARX1", candidates)
	}
}

func TestFirstPreprintCandidatesSaysWhenTheLimitCuts(t *testing.T) {
	library := preprintSearchStub{
		{"key": "ARX1", "itemType": "preprint", "title": "a", "url": "https://arxiv.org/abs/2101.00001"},
		{"key": "ARX2", "itemType": "preprint", "title": "b", "url": "https://arxiv.org/abs/2101.00002"},
	}
	for limit, want := range map[int]struct {
		n    int
		note bool
	}{0: {2, false}, 1: {1, true}, 2: {2, false}} {
		cmd := &cobra.Command{}
		var stderr bytes.Buffer
		cmd.SetErr(&stderr)
		got, err := firstPreprintCandidates(cmd, &rootFlags{}, fetchArxivPreprintCandidates, library, limit)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != want.n || strings.Contains(stderr.String(), "--limit") != want.note {
			t.Errorf("limit %d: %d candidates, stderr %q; want %d, note=%v", limit, len(got), stderr.String(), want.n, want.note)
		}
	}
}

func TestFetchArxivPreprintCandidatesSelectsBibliographicItemsAcrossPages(t *testing.T) {
	var library preprintSearchStub
	for i := range 120 {
		library = append(library, map[string]any{"key": fmt.Sprintf("SNAP%d", i), "itemType": "attachment", "parentItem": "ART1", "title": "arXiv.org Snapshot", "url": "http://arxiv.org/abs/2101.00001"})
	}
	library = append(library,
		map[string]any{"key": "NOTE1", "itemType": "note", "extra": "arXiv:2101.00002"},
		map[string]any{"key": "ART1", "itemType": "journalArticle", "title": "Deep nets", "extra": "arXiv:2101.00001"},
		map[string]any{"key": "ART2", "itemType": "report", "title": "Shallow nets", "url": "https://arxiv.org/abs/2101.00003"},
	)

	for limit, want := range map[int][]string{0: {"ART1", "ART2"}, 1: {"ART1"}} {
		candidates, err := fetchArxivPreprintCandidates(library, limit)
		if err != nil {
			t.Fatalf("fetchArxivPreprintCandidates: %v", err)
		}
		var keys []string
		for _, item := range candidates {
			keys = append(keys, zoteroString(item, "key"))
		}
		if !slices.Equal(keys, want) {
			t.Errorf("limit %d: candidates = %v, want %v", limit, keys, want)
		}
	}
}

// An item that already records the published DOI, as preprint-check fix
// leaves it, is not reported again.
func TestCheckPreprintCandidateDropsRemediatedItem(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == "export.arxiv.org" {
			return testHTTPResponse(http.StatusOK, arxivAtomFeedXML(`<id>http://arxiv.org/abs/2401.00001</id><arxiv:doi>10.2000/published</arxiv:doi>`)), nil
		}
		return testHTTPResponse(http.StatusOK, crossrefWorkJSON("10.2000/published", "Journal", 2025)), nil
	})}
	item := map[string]any{"key": "PUB1", "data": map[string]any{
		"url":   "https://arxiv.org/abs/2401.00001",
		"extra": "zotio preprint-check: published as doi:10.2000/published (Journal, 2025) on 2026-10-01",
	}}
	result, err := checkPreprintCandidate(context.Background(), item, client)
	if err != nil {
		t.Fatalf("checkPreprintCandidate: %v", err)
	}
	if findings := preprintCheckFindings([]preprintCheckResult{result}); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none for a remediated item", findings)
	}
}
