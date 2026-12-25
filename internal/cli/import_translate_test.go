// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const citationHTML = `<!doctype html><html><head>
<title>Publisher Page Title</title>
<meta name="citation_title" content="Attention Is All You Need">
<meta name="citation_author" content="Vaswani, Ashish">
<meta name="citation_author" content="Shazeer, Noam">
<meta name="citation_doi" content="10.5555/attention">
<meta name="citation_journal_title" content="NeurIPS">
<meta name="citation_publication_date" content="2017/06/12">
<meta name="citation_abstract" content="The dominant sequence models use recurrence.">
<meta property="og:description" content="ignored when citation_abstract present">
</head><body>...</body></html>`

func TestExtractDOIFromURL(t *testing.T) {
	cases := map[string]string{
		"https://doi.org/10.1234/abc.def":                                                               "10.1234/abc.def",
		"https://publisher.example/articles/10.5555/x.pdf":                                              "10.5555/x",
		"https://example.com/no-doi-here":                                                               "",
		"https://journals.plos.org/plosone/article/file?id=10.1371/journal.pone.0012345&type=printable": "10.1371/journal.pone.0012345",
		"https://www.frontiersin.org/articles/10.3389/fpsyg.2020.00001/pdf":                             "10.3389/fpsyg.2020.00001",
		"https://www.biorxiv.org/content/10.1101/2020.01.01.123456v2.full.pdf":                          "10.1101/2020.01.01.123456",
		"https://link.example/10.1016%2FS0140-6736%2820%2930183-5":                                      "10.1016/S0140-6736(20)30183-5",
		"https://doi.org/10.1000/a/full":                                                                "10.1000/a/full",
		"https://publisher.example/doi/10.5555/x/full/":                                                 "10.5555/x",
	}
	for in, want := range cases {
		if got := extractDOIFromURL(in); got != want {
			t.Errorf("extractDOIFromURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseHTMLMetaAndItem(t *testing.T) {
	metas, title := parseHTMLMeta(citationHTML)
	if title != "Publisher Page Title" {
		t.Errorf("title = %q", title)
	}
	if len(metas["citation_author"]) != 2 {
		t.Errorf("expected 2 authors, got %v", metas["citation_author"])
	}

	item := itemFromEmbeddedMeta(pageContent{metas: metas, title: title}, nil, "https://x/article", "2026-06-16")
	if item == nil {
		t.Fatal("expected an item")
	}
	if item["title"] != "Attention Is All You Need" {
		t.Errorf("title = %v", item["title"])
	}
	if item["itemType"] != "journalArticle" {
		t.Errorf("itemType = %v, want journalArticle", item["itemType"])
	}
	if item["DOI"] != "10.5555/attention" {
		t.Errorf("DOI = %v", item["DOI"])
	}
	if item["publicationTitle"] != "NeurIPS" {
		t.Errorf("publicationTitle = %v", item["publicationTitle"])
	}
	if item["abstractNote"] != "The dominant sequence models use recurrence." {
		t.Errorf("abstractNote = %v", item["abstractNote"])
	}
	creators, ok := item["creators"].([]map[string]any)
	if !ok || len(creators) != 2 {
		t.Fatalf("creators = %v, want 2", item["creators"])
	}
	if creators[0]["lastName"] != "Vaswani" || creators[0]["firstName"] != "Ashish" {
		t.Errorf("creator[0] = %v", creators[0])
	}
}

func TestItemFromEmbeddedMeta_NoTitleReturnsNil(t *testing.T) {
	if item := itemFromEmbeddedMeta(pageContent{metas: map[string][]string{"og:image": {"x"}}}, nil, "https://x", "2026-06-16"); item != nil {
		t.Errorf("expected nil for no usable title, got %v", item)
	}
}

func TestBuildImportItemFromURL_DOIInURL(t *testing.T) {
	crsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"type":"journal-article","title":["Resolved Title"],"DOI":"10.1234/abc","container-title":["Nature"],"abstract":"<jats:p>From CrossRef.</jats:p>"}}`))
	}))
	defer crsrv.Close()
	withBase(t, &enrichCrossRefBase, crsrv.URL)

	rawURL := "https://publisher.example/doi/10.1234/abc"
	item, source, err := buildImportItemFromURL(context.Background(), http.DefaultClient, rawURL)
	if err != nil {
		t.Fatalf("buildImportItemFromURL: %v", err)
	}
	if source == "" || item["title"] != "Resolved Title" {
		t.Fatalf("source=%q item=%v, want CrossRef title", source, item)
	}
	if item["url"] != rawURL {
		t.Errorf("url = %v, want original URL preserved", item["url"])
	}
	if item["abstractNote"] != "From CrossRef." {
		t.Errorf("abstractNote = %v", item["abstractNote"])
	}
}

func TestBuildImportItemFromURL_EmptyCrossRefFallsBack(t *testing.T) {
	crsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{}}`))
	}))
	defer crsrv.Close()
	withBase(t, &enrichCrossRefBase, crsrv.URL)
	// A DataCite record without a title is no usable record either.
	dcsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"attributes":{"doi":"10.1234/abc"}}}`))
	}))
	defer dcsrv.Close()
	withBase(t, &enrichDataCiteBase, dcsrv.URL)

	pagesrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(citationHTML))
	}))
	defer pagesrv.Close()

	rawURL := pagesrv.URL + "/doi/10.1234/abc"
	if _, err := crossRefItemFromDOI(context.Background(), http.DefaultClient, "10.1234/abc"); err == nil || err.Error() != `invalid CrossRef response for DOI "10.1234/abc": missing message title` {
		t.Fatalf("crossRefItemFromDOI error = %v, want missing-title error", err)
	}
	item, source, err := buildImportItemFromURL(context.Background(), http.DefaultClient, rawURL)
	if err != nil {
		t.Fatalf("buildImportItemFromURL: %v", err)
	}
	if source != "embedded metadata" {
		t.Fatalf("source = %q, want embedded metadata", source)
	}
	if item["title"] != "Attention Is All You Need" {
		t.Errorf("title = %v, want embedded metadata title", item["title"])
	}
}

func TestBuildImportItemFromURL_PrivateHostFallsBack(t *testing.T) {
	pagesrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(citationHTML))
	}))
	defer pagesrv.Close()

	item, source, err := buildImportItemFromURL(context.Background(), http.DefaultClient, pagesrv.URL+"/article")
	if err != nil {
		t.Fatalf("buildImportItemFromURL: %v", err)
	}
	if source != "fallback (no metadata)" {
		t.Fatalf("source = %q, want fallback for private test host", source)
	}
	if item["title"] != pagesrv.URL+"/article" || item["itemType"] != "webpage" {
		t.Errorf("item = %v", item)
	}
}

func TestExternalHTTPClientRejectsRedirectToPrivateHost(t *testing.T) {
	targetHit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHit = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/private", http.StatusFound)
	}))
	defer redirector.Close()

	req, err := http.NewRequest(http.MethodGet, redirector.URL+"/metadata", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := externalHTTPClient(redirector.Client(), false).Do(req)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Fatal("redirect to private host succeeded, want rejection")
	}
	if targetHit {
		t.Fatal("redirect target was reached; private redirect should be blocked before follow-up request")
	}
}

func TestBuildImportItemFromURL_Fallback(t *testing.T) {
	pdfsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte("%PDF-1.7 ..."))
	}))
	defer pdfsrv.Close()

	rawURL := pdfsrv.URL + "/file.pdf"
	item, source, err := buildImportItemFromURL(context.Background(), http.DefaultClient, rawURL)
	if err != nil {
		t.Fatalf("buildImportItemFromURL: %v", err)
	}
	if source != "fallback (no metadata)" {
		t.Errorf("source = %q, want fallback", source)
	}
	if item["itemType"] != "webpage" || item["title"] != rawURL {
		t.Errorf("fallback item = %v", item)
	}
}

// import url previews by default; --yes is what writes. --agent only changes
// formatting, so it must still preview.
func TestImportURLPreviewsWithoutWriting(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags rootFlags
	}{
		{name: "bare", flags: rootFlags{asJSON: true, timeout: 5 * time.Second, maxChanges: -1}},
		{name: "agent", flags: rootFlags{asJSON: true, agent: true, timeout: 5 * time.Second, maxChanges: -1}},
		{name: "dry-run", flags: rootFlags{asJSON: true, dryRun: true, timeout: 5 * time.Second, maxChanges: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pagesrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(citationHTML))
			}))
			defer pagesrv.Close()

			writes := 0
			zotero := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writes++
			}))
			defer zotero.Close()
			t.Setenv("ZOTERO_BASE_URL", zotero.URL+"/users/0")

			flags := tc.flags
			cmd := newImportUrlCmd(&flags)
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetArgs([]string{pagesrv.URL + "/article", "--to", "ABCD2345"})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("import url preview: %v", err)
			}
			if writes != 0 {
				t.Fatalf("preview issued %d write request(s); want none", writes)
			}

			var env struct {
				Mode   string `json:"mode"`
				Result *any   `json:"result"`
				Plan   struct {
					Operations []struct {
						Changes []struct {
							Field string `json:"field"`
							Add   any    `json:"add"`
						} `json:"changes"`
					} `json:"operations"`
				} `json:"plan"`
			}
			if err := json.Unmarshal(out.Bytes(), &env); err != nil {
				t.Fatalf("decode %q: %v", out.String(), err)
			}
			if env.Mode != "preview" || env.Result != nil {
				t.Fatalf("envelope = %s, want a preview with no result", out.String())
			}
			if len(env.Plan.Operations) != 1 {
				t.Fatalf("operations = %+v, want one create", env.Plan.Operations)
			}

			changes := map[string]any{}
			for _, c := range env.Plan.Operations[0].Changes {
				changes[c.Field] = c.Add
			}
			if changes["source"] != "fallback (no metadata)" {
				t.Errorf("previewed source = %v", changes["source"])
			}
			item, ok := changes["item"].(map[string]any)
			if !ok {
				t.Fatalf("previewed item missing: %s", out.String())
			}
			if item["title"] != pagesrv.URL+"/article" {
				t.Errorf("item title = %v", item["title"])
			}
			// --to assignment preserved in the previewed body.
			if _, ok := item["collections"]; !ok {
				t.Errorf("collections not preserved: %v", item)
			}
		})
	}
}

func TestImportDoiDryRun(t *testing.T) {
	crsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"type":"journal-article","title":["DOI Title"],"DOI":"10.1/x","abstract":"<jats:p>Abs.</jats:p>"}}`))
	}))
	defer crsrv.Close()
	withBase(t, &enrichCrossRefBase, crsrv.URL)

	flags := &rootFlags{asJSON: true, dryRun: true, timeout: 5 * time.Second, maxChanges: -1}
	cmd := newImportDoiCmd(flags)
	cmd.SetArgs([]string{"10.1/x"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("import doi --dry-run: %v", err)
	}
	var env struct {
		Mode          string `json:"mode"`
		PreviewReason string `json:"preview_reason"`
		Plan          struct {
			Operations []struct {
				Changes []struct {
					Field string          `json:"field"`
					Add   json.RawMessage `json:"add"`
				} `json:"changes"`
			} `json:"operations"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	if env.Mode != "preview" || env.PreviewReason != "dry_run" || len(env.Plan.Operations) != 1 {
		t.Fatalf("doi dry-run envelope = %+v", env)
	}
	var item map[string]any
	for _, change := range env.Plan.Operations[0].Changes {
		if change.Field == "item" {
			if err := json.Unmarshal(change.Add, &item); err != nil {
				t.Fatalf("decode planned item: %v", err)
			}
		}
	}
	if item["title"] != "DOI Title" || item["abstractNote"] != "Abs." {
		t.Errorf("doi dry-run item = %v", item)
	}
}

// TestCreatorsFromMetaSemicolonSeparatedAuthors pins the single-element
// citation_authors branch: publishers that ship one semicolon-separated tag
// must import as two creators, not one creator named "A; B".
func TestCreatorsFromMetaSemicolonSeparatedAuthors(t *testing.T) {
	metas := map[string][]string{
		"citation_authors": {"Vaswani, Ashish; Shazeer, Noam"},
	}
	creators := creatorsFromMeta(metas, nil)
	if len(creators) != 2 {
		t.Fatalf("creators = %v, want 2", creators)
	}
	if creators[0]["lastName"] != "Vaswani" || creators[0]["firstName"] != "Ashish" {
		t.Errorf("creator[0] = %v, want Vaswani, Ashish", creators[0])
	}
	if creators[1]["lastName"] != "Shazeer" || creators[1]["firstName"] != "Noam" {
		t.Errorf("creator[1] = %v, want Shazeer, Noam", creators[1])
	}
}

// A failed lookup is not proof of absent metadata: only real absence may fall
// back to a bare webpage item.
func TestBuildImportItemFromURL_LookupFailureIsNotAbsence(t *testing.T) {
	allowPrivateMetadataProviderServers(t)
	const bareHTML = `<!doctype html><html><body>no metadata here</body></html>`
	for _, tc := range []struct {
		name         string
		path         string
		crossRefCode int
		pageCode     int
		pageBody     string
		wantErr      string // substring; empty means success
		wantSource   string
	}{
		{"crossref 503 and page 403", "/doi/10.1234/abc", 503, 403, bareHTML, "HTTP 503", ""},
		{"crossref 429 and page ok without metadata", "/doi/10.1234/abc", 429, 200, bareHTML, "HTTP 429", ""},
		{"crossref 404 and page 403", "/doi/10.1234/abc", 404, 403, bareHTML, "HTTP 403", ""},
		{"no DOI and page 500", "/article", 0, 500, bareHTML, "HTTP 500", ""},
		{"crossref 404 and bare page", "/doi/10.1234/abc", 404, 200, bareHTML, "", "fallback (no metadata)"},
		{"crossref 410 and page 404", "/doi/10.1234/abc", 410, 404, bareHTML, "", "fallback (no metadata)"},
		{"crossref 503 but page has metadata", "/doi/10.1234/abc", 503, 200, citationHTML, "", "embedded metadata (CrossRef lookup failed)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			crsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.crossRefCode)
			}))
			defer crsrv.Close()
			withBase(t, &enrichCrossRefBase, crsrv.URL)
			withBase(t, &enrichDataCiteBase, crsrv.URL)
			pagesrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(tc.pageCode)
				_, _ = w.Write([]byte(tc.pageBody))
			}))
			defer pagesrv.Close()

			item, source, err := buildImportItemFromURL(context.Background(), http.DefaultClient, pagesrv.URL+tc.path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || ExitCode(err) != 5 {
					t.Fatalf("err = %v (exit %d), want API error containing %q", err, ExitCode(err), tc.wantErr)
				}
				if item != nil {
					t.Fatalf("item = %v, want none", item)
				}
				return
			}
			if err != nil || source != tc.wantSource {
				t.Fatalf("source = %q err = %v, want %q", source, err, tc.wantSource)
			}
		})
	}
}
