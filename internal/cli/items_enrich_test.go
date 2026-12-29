// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// work queue, and mutation-envelope preview of `items enrich`.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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

	"zotio/internal/client"
	"zotio/internal/config"
	"zotio/internal/mutation"
	"zotio/internal/store"
)

// crossRefSearchServer serves a CrossRef bibliographic search whose result set
// contains one wrong-title candidate and one exact-title match.
func crossRefSearchServer(t *testing.T, matchTitle, matchDOI string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := `{"message":{"items":[` +
			`{"title":["A Completely Unrelated Paper"],"DOI":"10.0/wrong"},` +
			`{"title":["` + matchTitle + `"],"DOI":"` + matchDOI + `"}` +
			`]}}`
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestGuardedClientReleasesClonedTransport(t *testing.T) {
	baseTransport := &http.Transport{}
	downloader := newEnrichPDFDownloader(&http.Client{Transport: baseTransport})

	client, release, err := downloader.guardedClient()
	if err != nil {
		t.Fatalf("guardedClient: %v", err)
	}
	if client.Transport == baseTransport {
		t.Fatal("guarded client reused the base transport, losing the dial guard")
	}
	cloned, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("guarded transport = %T, want *http.Transport", client.Transport)
	}
	// The clone owns a private connection pool, so release must actually close
	// it; a no-op strands idle sockets in long-running zotio-mcp/watch runs.
	if got, want := reflect.ValueOf(release).Pointer(), reflect.ValueOf(cloned.CloseIdleConnections).Pointer(); got != want {
		t.Fatal("release func does not close the cloned transport's idle connections")
	}
}

func TestGuardedClientSharesTransportWithoutDialGuard(t *testing.T) {
	baseTransport := &http.Transport{}
	downloader := newEnrichPDFDownloader(&http.Client{Transport: baseTransport})
	downloader.dialGuard = nil

	client, release, err := downloader.guardedClient()
	if err != nil {
		t.Fatalf("guardedClient: %v", err)
	}
	if client.Transport != baseTransport {
		t.Fatal("unguarded client cloned the transport, want the caller's transport shared")
	}
	if release == nil {
		t.Fatal("release func is nil, want a no-op for a shared transport")
	}
	release()
}

func withBase(t *testing.T, target *string, value string) {
	t.Helper()
	saved := *target
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	*target = value
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() {
		*target = saved
		allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound)
	})
}

func TestGetJSONRedirectPolicy(t *testing.T) {
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	t.Run("refuses cross-origin 307 before target request", func(t *testing.T) {
		targetContact := make(chan struct{}, 1)
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetContact <- struct{}{}
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(target.Close)
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/json", http.StatusTemporaryRedirect)
		}))
		t.Cleanup(source.Close)

		var decoded map[string]bool
		if err := getJSON(context.Background(), http.DefaultClient, source.URL, &decoded); err == nil {
			t.Fatal("expected cross-origin redirect error")
		}
		select {
		case <-targetContact:
			t.Fatal("cross-origin redirect target was contacted")
		default:
		}
	})

	t.Run("allows same-origin redirect", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/start" {
				http.Redirect(w, r, "/json", http.StatusFound)
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(srv.Close)

		var decoded map[string]bool
		if err := getJSON(context.Background(), http.DefaultClient, srv.URL+"/start", &decoded); err != nil {
			t.Fatalf("getJSON: %v", err)
		}
		if !decoded["ok"] {
			t.Fatalf("decoded = %#v, want ok", decoded)
		}
	})
}

func TestResolveDOIViaCrossRef_ExactTitleMatch(t *testing.T) {
	srv := crossRefSearchServer(t, "Attention Is All You Need", "10.1/attention")
	withBase(t, &enrichCrossRefBase, srv.URL)

	data := map[string]any{"title": "attention is all you need", "creators": []any{map[string]any{"lastName": "Vaswani"}}}
	m, _ := resolveDOIViaCrossRef(context.Background(), testEnrichSession(http.DefaultClient), data)
	doi, ok := m.DOI, m.DOI != ""
	if !ok {
		t.Fatal("expected a confident match")
	}
	if doi != "10.1/attention" {
		t.Errorf("doi = %q, want 10.1/attention", doi)
	}
}

func TestResolveDOIViaCrossRef_NoConfidentMatch(t *testing.T) {
	srv := crossRefSearchServer(t, "Some Other Title", "10.2/other")
	withBase(t, &enrichCrossRefBase, srv.URL)

	data := map[string]any{"title": "a title that matches nothing returned"}
	if m, _ := resolveDOIViaCrossRef(context.Background(), testEnrichSession(http.DefaultClient), data); m.DOI != "" {
		t.Error("expected no match for a non-matching title")
	}
}

func TestResolveAbstractViaCrossRef_StripsJATS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"abstract":"<jats:p>Hello <jats:italic>world</jats:italic> &amp; more.</jats:p>"}}`))
	}))
	defer srv.Close()
	withBase(t, &enrichCrossRefBase, srv.URL)

	abstract, ok, _ := resolveAbstractViaCrossRef(context.Background(), testEnrichSession(http.DefaultClient), "10.1/x")
	if !ok {
		t.Fatal("expected an abstract")
	}
	if abstract != "Hello world & more." {
		t.Errorf("abstract = %q, want stripped JATS", abstract)
	}
}

func TestResolvePDFViaUnpaywall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("email") == "" {
			t.Error("Unpaywall request missing email")
		}
		_, _ = w.Write([]byte(`{"best_oa_location":{"url_for_pdf":"https://oa.example/p.pdf","url":"https://oa.example/landing"}}`))
	}))
	defer srv.Close()
	withBase(t, &enrichUnpaywallBase, srv.URL)

	pdf, ok, _ := resolvePDFViaUnpaywall(context.Background(), testEnrichSession(http.DefaultClient), "10.1/x", "me@example.com")
	if !ok || pdf != "https://oa.example/p.pdf" {
		t.Errorf("pdf = %q ok=%v, want url_for_pdf", pdf, ok)
	}
}

// crossRefWorkServer serves one CrossRef work by DOI with the citation-core
// fields populated.
func crossRefWorkServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{` +
			`"title":["Provider Title"],` +
			`"author":[{"given":"Ada","family":"Lovelace"}],` +
			`"published":{"date-parts":[[1843]]},` +
			`"container-title":["Provider Venue"],` +
			`"publisher":"Provider Press"` +
			`}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestResolveEnrichmentCitationFillsOnlyBlankFields(t *testing.T) {
	withBase(t, &enrichCrossRefBase, crossRefWorkServer(t).URL)

	// The item lacks a date and a venue. It already carries a title and one
	// creator, and a Zotero PATCH replaces a whole field, so proposing either
	// would overwrite the operator's own data.
	data := map[string]any{
		"itemType": "journalArticle",
		"title":    "Operator Title",
		"DOI":      "10.1/x",
		"creators": []any{map[string]any{"lastName": "Babbage", "creatorType": "author"}},
	}
	p, skip, _ := resolveEnrichment(context.Background(), testEnrichSession(http.DefaultClient), "missing_citation", "K1", 7, data, "", true, true, "linked-url", "")
	if skip.Reason != "" {
		t.Fatalf("skip = %q, want a proposal", skip.Reason)
	}
	want := map[string]any{"date": "1843", "publicationTitle": "Provider Venue"}
	if !reflect.DeepEqual(p.Fields, want) {
		t.Fatalf("fields = %#v, want %#v", p.Fields, want)
	}
	if p.Action != enrichActionPatch || p.Source != "CrossRef" {
		t.Fatalf("action/source = %v/%v, want patch/CrossRef", p.Action, p.Source)
	}
}

func TestResolveEnrichmentCitationVenueFieldFollowsItemType(t *testing.T) {
	withBase(t, &enrichCrossRefBase, crossRefWorkServer(t).URL)

	// Only journalArticle has publicationTitle. Writing that field onto a
	// conferencePaper or a book would send Zotero a field its type never
	// defines, and a preprint's repository has no CrossRef counterpart at all.
	for _, tc := range []struct {
		itemType  string
		wantField string
		wantValue string
	}{
		{"journalArticle", "publicationTitle", "Provider Venue"},
		{"conferencePaper", "proceedingsTitle", "Provider Venue"},
		{"book", "publisher", "Provider Press"},
	} {
		t.Run(tc.itemType, func(t *testing.T) {
			data := map[string]any{
				"itemType": tc.itemType,
				"title":    "T",
				"date":     "2020",
				"DOI":      "10.1/x",
				"creators": []any{map[string]any{"lastName": "B", "creatorType": "author"}},
			}
			p, skip, _ := resolveEnrichment(context.Background(), testEnrichSession(http.DefaultClient), "missing_citation", "K1", 1, data, "", true, true, "linked-url", "")
			if skip.Reason != "" {
				t.Fatalf("skip = %q, want a proposal", skip.Reason)
			}
			if got := p.Fields[tc.wantField]; got != tc.wantValue {
				t.Fatalf("%s = %v, want %q (fields %#v)", tc.wantField, got, tc.wantValue, p.Fields)
			}
			if len(p.Fields) != 1 {
				t.Fatalf("fields = %#v, want only %s", p.Fields, tc.wantField)
			}
		})
	}

	series := crossRefWork{ContainerTitle: []string{"Lecture Notes", "The Volume"}}
	for field, want := range map[string]string{"bookTitle": "The Volume", "proceedingsTitle": "The Volume", "publicationTitle": "Lecture Notes"} {
		if got := citationVenueFromCrossRef(field, series); got != want {
			t.Errorf("%s = %q, want %q", field, got, want)
		}
	}

	// A preprint missing only its repository resolves to nothing, so it is
	// reported rather than filled with a guessed value.
	data := map[string]any{
		"itemType": "preprint",
		"title":    "T",
		"date":     "2020",
		"DOI":      "10.1/x",
		"creators": []any{map[string]any{"lastName": "B", "creatorType": "author"}},
	}
	if _, skip, _ := resolveEnrichment(context.Background(), testEnrichSession(http.DefaultClient), "missing_citation", "K1", 1, data, "", true, true, "linked-url", ""); skip.Reason == "" {
		t.Fatal("preprint repository resolved to a value, want a skip")
	}
}

func TestResolveEnrichmentCitationNeverProposesExtra(t *testing.T) {
	withBase(t, &enrichCrossRefBase, crossRefWorkServer(t).URL)

	// applyEnrichProposalWithContext overwrites body["extra"] with the
	// provenance line, so an `extra` field in a proposal is silently dropped.
	// A type with no container field must therefore skip, never route the
	// venue into Extra the way the import mapper does.
	data := map[string]any{
		"itemType": "videoRecording",
		"DOI":      "10.1/x",
		"title":    "T",
		"date":     "2020",
	}
	p, skip, _ := resolveEnrichment(context.Background(), testEnrichSession(http.DefaultClient), "missing_citation", "K1", 1, data, "", true, true, "linked-url", "")
	if skip.Reason != "" {
		t.Fatalf("skip = %q, want a creators-only proposal", skip.Reason)
	}
	if _, bad := p.Fields["extra"]; bad {
		t.Fatalf("proposal carries an extra field, which apply would drop: %#v", p.Fields)
	}
	if _, ok := p.Fields["creators"]; !ok || len(p.Fields) != 1 {
		t.Fatalf("fields = %#v, want creators only", p.Fields)
	}
}

func TestResolveEnrichmentCitationRequiresDOI(t *testing.T) {
	withBase(t, &enrichCrossRefBase, crossRefWorkServer(t).URL)

	// A citation-incomplete item may lack creators, date and venue at once, so
	// the title-match anchor used by --missing-doi has too little to confirm.
	data := map[string]any{"itemType": "journalArticle", "title": "Operator Title"}
	_, skip, _ := resolveEnrichment(context.Background(), testEnrichSession(http.DefaultClient), "missing_citation", "K1", 1, data, "", true, true, "linked-url", "")
	if !strings.Contains(skip.Reason, "--missing-doi") {
		t.Fatalf("skip = %q, want it to name --missing-doi as the prior step", skip.Reason)
	}
}

func TestResolveEnrichmentCitationSkipsWhenProviderAddsNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"title":["Provider Title"]}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)

	data := map[string]any{"itemType": "journalArticle", "title": "Operator Title", "DOI": "10.1/x", "date": "2020", "publicationTitle": "J"}
	_, skip, _ := resolveEnrichment(context.Background(), testEnrichSession(http.DefaultClient), "missing_citation", "K1", 1, data, "", true, true, "linked-url", "")
	if skip.Reason == "" {
		t.Fatal("expected a skip when CrossRef supplies none of the blank fields")
	}
}

func TestResolveEnrichmentCitationFillsRenderFieldsOnlyWhenProviderHasThem(t *testing.T) {
	full := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"container-title":["V"],"volume":"12","issue":"3","page":"45-67"}}`))
	}))
	t.Cleanup(full.Close)

	base := map[string]any{
		"itemType": "journalArticle",
		"title":    "T",
		"date":     "2020",
		"DOI":      "10.1/x",
		"creators": []any{map[string]any{"lastName": "A", "creatorType": "author"}},
	}
	clone := func(over map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range base {
			out[k] = v
		}
		for k, v := range over {
			out[k] = v
		}
		return out
	}

	withBase(t, &enrichCrossRefBase, full.URL)
	data := clone(map[string]any{"publicationTitle": "J"})
	p, skip, _ := resolveEnrichment(context.Background(), testEnrichSession(http.DefaultClient), "missing_citation", "K1", 1, data, "", true, true, "linked-url", "")
	if skip.Reason != "" {
		t.Fatalf("skip = %q, want a proposal", skip.Reason)
	}
	want := map[string]any{"volume": "12", "issue": "3", "pages": "45-67"}
	if !reflect.DeepEqual(p.Fields, want) {
		t.Fatalf("fields = %#v, want %#v (CrossRef `page` maps to Zotero `pages`)", p.Fields, want)
	}

	// An operator's own value is never replaced by the provider's.
	data = clone(map[string]any{"publicationTitle": "J", "volume": "99", "issue": "9", "pages": "1-2"})
	if _, skip, _ = resolveEnrichment(context.Background(), testEnrichSession(http.DefaultClient), "missing_citation", "K1", 1, data, "", true, true, "linked-url", ""); skip.Reason == "" {
		t.Fatal("proposed a change for an item whose render fields are all populated")
	}

	// An article-number journal has no volume and no page range. Blank locally
	// plus absent at the provider must produce nothing, which is exactly why
	// these fields are not asserted by citationIncompletePredicate.
	bare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"container-title":["V"]}}`))
	}))
	t.Cleanup(bare.Close)
	withBase(t, &enrichCrossRefBase, bare.URL)
	data = clone(map[string]any{"publicationTitle": "J"})
	if _, skip, _ = resolveEnrichment(context.Background(), testEnrichSession(http.DefaultClient), "missing_citation", "K1", 1, data, "", true, true, "linked-url", ""); skip.Reason == "" {
		t.Fatal("invented a volume the provider does not have")
	}
}

func TestResolveEnrichmentCitationRenderFieldsFollowTheSchema(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"volume":"12","issue":"3","page":"45-67"}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)

	// bookSection defines volume and pages but has no issue field; a preprint
	// defines none of the three. Writing a field the type does not define sends
	// Zotero a key it will not store.
	for itemType, want := range map[string][]string{
		"bookSection": {"pages", "volume"},
		"preprint":    nil,
	} {
		data := map[string]any{
			"itemType": itemType,
			"title":    "T",
			"date":     "2020",
			"DOI":      "10.1/x",
			"creators": []any{map[string]any{"lastName": "A", "creatorType": "author"}},
			"repository": func() string {
				if itemType == "preprint" {
					return "arXiv"
				}
				return ""
			}(),
		}
		p, skip, _ := resolveEnrichment(context.Background(), testEnrichSession(http.DefaultClient), "missing_citation", "K1", 1, data, "", true, true, "linked-url", "")
		if want == nil {
			if skip.Reason == "" {
				t.Fatalf("%s: proposed %#v, want a skip: the type defines no render field", itemType, p.Fields)
			}
			continue
		}
		if skip.Reason != "" {
			t.Fatalf("%s: skip = %q, want a proposal", itemType, skip.Reason)
		}
		if got := sortedFieldNames(p.Fields); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: fields = %v, want %v", itemType, got, want)
		}
	}
}

func TestValidateEnrichItemsReportsRenderGapsAndRoutesThemToTheFixer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "metadata") {
			_, _ = w.Write([]byte(`[{"doi":"10.1/v"}]`))
			return
		}
		_, _ = w.Write([]byte(`{"message":{"title":["Stored Title"],"published":{"date-parts":[[2020]]},"volume":"12","page":"45-67"}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	withBase(t, &enrichOpenCitationsBase, srv.URL)

	db := seedEnrichWorkQueueStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"VGAP","version":1,"data":{"key":"VGAP","itemType":"journalArticle","title":"Stored Title","creators":[{"lastName":"A","creatorType":"author"}],"date":"2020","publicationTitle":"J","DOI":"10.1/v"}}`),
	})

	report, err := validateEnrichItems(context.Background(), db, testEnrichSession(http.DefaultClient), 0, "", nil)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	byField := map[string]Finding{}
	for _, f := range report.Findings {
		byField[sqlStringValue(f.Evidence["field"])] = f
	}
	for _, field := range []string{"volume", "pages"} {
		f, ok := byField[field]
		if !ok {
			t.Fatalf("no %s discrepancy reported; got %v", field, byField)
		}
		// The gap is what justifies the fixer writing these fields at all: a
		// field no check measures must not be written.
		if f.RecommendedAction == nil || f.RecommendedAction.Command != "zotio items enrich --missing-citation --keys-from -" {
			t.Fatalf("%s action = %+v, want the fixer command", field, f.RecommendedAction)
		}
		if !f.Autofixable {
			t.Fatalf("%s finding autofixable = false, want true for a blank field", field)
		}
	}
	// CrossRef carried no issue, so no issue gap exists to report.
	if _, bad := byField["issue"]; bad {
		t.Fatalf("reported an issue gap the provider cannot fill: %v", byField)
	}
}

func TestResolveEnrichmentLinkedPDFDeclaresPDFContentType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"best_oa_location":{"url_for_pdf":"https://oa.example/p.pdf"}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichUnpaywallBase, srv.URL)

	proposal, reason, _ := resolveEnrichment(context.Background(), testEnrichSession(http.DefaultClient), "missing_pdf", "K1", nil, map[string]any{
		"title": "Paper",
		"DOI":   "10.1/x",
	}, "me@example.com", false, false, "linked-url", "")
	if reason.Reason != "" {
		t.Fatalf("resolveEnrichment skipped: %s", reason.Reason)
	}
	if proposal.Attachment["contentType"] != "application/pdf" {
		t.Fatalf("contentType = %#v, want application/pdf", proposal.Attachment["contentType"])
	}
}

func TestResolvePDFViaUnpaywall_NoOA(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"best_oa_location":{}}`))
	}))
	defer srv.Close()
	withBase(t, &enrichUnpaywallBase, srv.URL)
	if _, ok, _ := resolvePDFViaUnpaywall(context.Background(), testEnrichSession(http.DefaultClient), "10.1/x", "me@example.com"); ok {
		t.Error("expected no OA PDF")
	}
}

type enrichRoundTripFunc func(*http.Request) (*http.Response, error)

func (f enrichRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func withPDFSafety(t *testing.T, check func(context.Context, *url.URL) error) {
	t.Helper()
	oldCheck := enrichPDFURLSafetyCheck
	oldFactory := enrichPDFDownloaderFactory
	enrichPDFURLSafetyCheck = check
	enrichPDFDownloaderFactory = func(client *http.Client) enrichPDFDownloader {
		downloader := newEnrichPDFDownloader(client)
		downloader.dialGuard = nil
		return downloader
	}
	t.Cleanup(func() {
		enrichPDFURLSafetyCheck = oldCheck
		enrichPDFDownloaderFactory = oldFactory
	})
}

func TestDownloadEnrichPDFWritesMagicPDF(t *testing.T) {
	withPDFSafety(t, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte("%PDF-1.7\nbody"))
	}))
	t.Cleanup(srv.Close)

	dest := filepath.Join(t.TempDir(), "paper.pdf")
	if err := enrichPDFDownloaderFactory(srv.Client()).download(context.Background(), srv.URL+"/paper.pdf", dest, 1024); err != nil {
		t.Fatalf("downloadEnrichPDF: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read downloaded PDF: %v", err)
	}
	if string(got) != "%PDF-1.7\nbody" {
		t.Fatalf("downloaded body = %q", got)
	}
	assertFileMode(t, dest, 0o600)
}

func TestDownloadEnrichPDFRejectsNonPDFBody(t *testing.T) {
	withPDFSafety(t, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("not a PDF"))
	}))
	t.Cleanup(srv.Close)

	dest := filepath.Join(t.TempDir(), "paper.pdf")
	err := enrichPDFDownloaderFactory(srv.Client()).download(context.Background(), srv.URL+"/paper.pdf", dest, 1024)
	if err == nil || !strings.Contains(err.Error(), "not a PDF") {
		t.Fatalf("err = %v, want non-PDF rejection", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("dest exists after rejected download: %v", statErr)
	}
}

func TestDownloadEnrichPDFRejectsOversize(t *testing.T) {
	withPDFSafety(t, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("%PDF-1234567890"))
	}))
	t.Cleanup(srv.Close)

	dest := filepath.Join(t.TempDir(), "paper.pdf")
	err := enrichPDFDownloaderFactory(srv.Client()).download(context.Background(), srv.URL+"/paper.pdf", dest, 7)
	if err == nil || !strings.Contains(err.Error(), "exceeds size cap") {
		t.Fatalf("err = %v, want oversize rejection", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("dest exists after oversize download: %v", statErr)
	}
}

func TestDownloadEnrichPDFRejectsRedirectToLocalhost(t *testing.T) {
	withPDFSafety(t, func(_ context.Context, u *url.URL) error {
		if u.Hostname() == "localhost" {
			return fmt.Errorf("refusing localhost")
		}
		return nil
	})
	client := &http.Client{Transport: enrichRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "example.test" {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"http://localhost/paper.pdf"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("%PDF-1.7")),
			Request:    req,
		}, nil
	})}

	dest := filepath.Join(t.TempDir(), "paper.pdf")
	err := enrichPDFDownloaderFactory(client).download(context.Background(), "http://example.test/paper.pdf", dest, 1024)
	if err == nil || !strings.Contains(err.Error(), "localhost") {
		t.Fatalf("err = %v, want localhost redirect rejection", err)
	}
}

func TestDownloadEnrichPDFNoClobber(t *testing.T) {
	withPDFSafety(t, nil)
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = w.Write([]byte("%PDF-1.7"))
	}))
	t.Cleanup(srv.Close)

	dest := filepath.Join(t.TempDir(), "paper.pdf")
	if err := os.WriteFile(dest, []byte("existing"), 0o600); err != nil {
		t.Fatalf("seed existing file: %v", err)
	}
	err := enrichPDFDownloaderFactory(srv.Client()).download(context.Background(), srv.URL+"/paper.pdf", dest, 1024)
	if err == nil || !strings.Contains(err.Error(), "refusing to clobber") {
		t.Fatalf("err = %v, want no-clobber rejection", err)
	}
	if requests != 0 {
		t.Fatalf("download server saw %d request(s), want 0 before clobber refusal", requests)
	}
	got, _ := os.ReadFile(dest)
	if string(got) != "existing" {
		t.Fatalf("existing file changed to %q", got)
	}
}

type fakePDFResolver struct {
	addrs []net.IPAddr
}

func (r fakePDFResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return r.addrs, nil
}

func TestRejectLocalPDFURLRejectsNonPublicLiterals(t *testing.T) {
	for _, rawURL := range []string{
		"http://127.0.0.1/paper.pdf",
		"http://10.20.30.40/paper.pdf",
		"http://169.254.169.254/latest/meta-data",
	} {
		t.Run(rawURL, func(t *testing.T) {
			u, err := url.Parse(rawURL)
			if err != nil {
				t.Fatal(err)
			}
			err = rejectLocalPDFURL(context.Background(), u)
			if err == nil || !strings.Contains(err.Error(), "non-public") {
				t.Fatalf("rejectLocalPDFURL(%q) = %v, want non-public rejection", rawURL, err)
			}
		})
	}
}

func TestEnrichPDFDialRejectsHostnameResolvingToLoopback(t *testing.T) {
	downloader := newEnrichPDFDownloader(http.DefaultClient)
	downloader.resolver = fakePDFResolver{addrs: []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}}
	dest := filepath.Join(t.TempDir(), "paper.pdf")
	err := downloader.download(context.Background(), "http://papers.example:8080/paper.pdf", dest, 1024)
	if err == nil || !strings.Contains(err.Error(), "non-public address") {
		t.Fatalf("download error = %v, want dial-time loopback rejection", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("dest exists after dial rejection: %v", statErr)
	}
}

func TestDownloadEnrichPDFRejectsHTMLContentTypeBeforeCreatingFile(t *testing.T) {
	withPDFSafety(t, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("%PDF-1.7\nbody"))
	}))
	t.Cleanup(srv.Close)
	dest := filepath.Join(t.TempDir(), "paper.pdf")
	err := enrichPDFDownloaderFactory(srv.Client()).download(context.Background(), srv.URL, dest, 1024)
	if err == nil || !strings.Contains(err.Error(), `Content-Type "text/html"`) {
		t.Fatalf("download error = %v, want HTML Content-Type rejection", err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatalf("dest exists after Content-Type rejection: %v", statErr)
	}
}

func TestDownloadEnrichPDFAcceptsMissingContentType(t *testing.T) {
	withPDFSafety(t, nil)
	client := &http.Client{Transport: enrichRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("%PDF-1.7\nbody")),
			Request:    req,
		}, nil
	})}
	dest := filepath.Join(t.TempDir(), "paper.pdf")
	if err := enrichPDFDownloaderFactory(client).download(context.Background(), "https://papers.example/paper.pdf", dest, 1024); err != nil {
		t.Fatalf("download with missing Content-Type: %v", err)
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "%PDF-1.7\nbody" {
		t.Fatalf("downloaded body = %q, err = %v", got, err)
	}
}

type fakeMutator struct {
	patchPath    string
	patchBody    map[string]any
	patchHeaders map[string]string
	patchErr     error
	postPath     string
	postBody     any
	postErr      error
	// writeVersion is the version the fake's write plane reports; 0 models a
	// response that carries no usable version.
	writeVersion  int
	writeData     json.RawMessage
	writeVerErr   error
	writeVerPaths []string
	// children is the live children list the write plane reports (default
	// empty); childrenErr fails that read.
	children    json.RawMessage
	childrenErr error
	postHeaders map[string]string
}

func (f *fakeMutator) PostWithHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, error) {
	f.postHeaders = headers
	return f.Post(path, body)
}

func (f *fakeMutator) PatchWithHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, error) {
	f.patchHeaders = headers
	return f.Patch(path, body)
}

func (f *fakeMutator) GetFromWriteBaseWithVersionContext(_ context.Context, path string, _ map[string]string) (json.RawMessage, int, error) {
	f.writeVerPaths = append(f.writeVerPaths, path)
	if strings.HasSuffix(path, "/children") {
		// Linked-url reconcile reads the live children, not the item.
		if f.childrenErr != nil {
			return nil, 0, f.childrenErr
		}
		if f.children != nil {
			return f.children, f.writeVersion, nil
		}
		return json.RawMessage(`[]`), f.writeVersion, nil
	}
	if f.writeVerErr != nil {
		return nil, 0, f.writeVerErr
	}
	if f.writeData != nil {
		return f.writeData, f.writeVersion, nil
	}
	return json.RawMessage(`{}`), f.writeVersion, nil
}

func (f *fakeMutator) Patch(path string, body any) (json.RawMessage, int, error) {
	f.patchPath = path
	f.patchBody, _ = body.(map[string]any)
	if f.patchErr != nil {
		return nil, http.StatusPreconditionFailed, f.patchErr
	}
	return json.RawMessage(`{}`), 200, nil
}

func (f *fakeMutator) Post(path string, body any) (json.RawMessage, int, error) {
	f.postPath = path
	f.postBody = body
	if f.postErr != nil {
		return nil, http.StatusInternalServerError, f.postErr
	}
	// Zotero reports the per-element outcome of a batch create in the body,
	// so the fake answers the accepted shape: index 0 created key CHILD1.
	return json.RawMessage(`{"success":{"0":"CHILD1"}}`), 200, nil
}

func newEnrichWriteClient(t *testing.T, baseURL string) *client.Client {
	t.Helper()
	t.Setenv("ZOTERO_BASE_URL", baseURL)
	t.Setenv("ZOTERO_API_KEY", "")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	c, err := (&rootFlags{}).newClient()
	if err != nil {
		t.Fatalf("new write client: %v", err)
	}
	return c
}

func TestApplyEnrichProposalLinkedFileCreateFailureBoundary(t *testing.T) {
	cases := []struct {
		name       string
		postStatus int
		postBody   string
		wantFile   bool
		wantStatus string
	}{
		{
			// Ambiguous: a 500 may have created the attachment before the
			// response was lost, so the download is kept for retry.
			name:       "ambiguous_failure_keeps_download",
			postStatus: http.StatusInternalServerError,
			postBody:   `{"error":"temporary failure"}`,
			wantFile:   true,
			wantStatus: "conflict",
		},
		{
			// Confirmed: a 400 proves Zotero rejected the create before
			// creating anything, so the download is removed.
			name:       "confirmed_failure_removes_download",
			postStatus: http.StatusBadRequest,
			postBody:   `{"error":"invalid attachment"}`,
			wantFile:   false,
			wantStatus: "failed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fastRetryBackoff(t)
			withPDFSafety(t, nil)
			pdfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/pdf")
				_, _ = w.Write([]byte("%PDF-1.7\nbody"))
			}))
			t.Cleanup(pdfSrv.Close)
			zoteroSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/items/ABC/children":
					_, _ = w.Write([]byte(`[]`))
				case r.Method == http.MethodPost && r.URL.Path == "/items":
					http.Error(w, tc.postBody, tc.postStatus)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(zoteroSrv.Close)

			dest := filepath.Join(t.TempDir(), "paper.pdf")
			downloader := newEnrichPDFDownloader(pdfSrv.Client())
			downloader.dialGuard = nil
			p := enrichProposal{
				Key:         "ABC",
				Category:    "missing_pdf",
				Action:      enrichActionAttach,
				Source:      "Unpaywall",
				AttachMode:  "linked-file",
				DownloadURL: pdfSrv.URL + "/paper.pdf",
				PDFPath:     dest,
			}
			status, _, err := applyEnrichProposalWithContext(context.Background(), downloader, newEnrichWriteClient(t, zoteroSrv.URL), &p, &rootFlags{})
			if err == nil || status != tc.wantStatus {
				t.Fatalf("apply = status %q err %v, want %s", status, err, tc.wantStatus)
			}
			_, statErr := os.Stat(dest)
			if tc.wantFile && statErr != nil {
				t.Fatalf("download missing after ambiguous attachment create failure: %v", statErr)
			}
			if !tc.wantFile && !os.IsNotExist(statErr) {
				t.Fatalf("download remains after confirmed attachment create failure: %v", statErr)
			}
		})
	}
}

// TestEnrichPDFHasMagic pins the three rejection arms guarding retained-PDF
// reuse: a retried enrich must not trust a corrupt or HTML error-page file
// left by a prior proxy failure as a valid PDF.
func TestEnrichPDFHasMagic(t *testing.T) {
	dir := t.TempDir()
	shortPath := filepath.Join(dir, "short.pdf")
	if err := os.WriteFile(shortPath, []byte("ab"), 0o644); err != nil {
		t.Fatalf("write short file: %v", err)
	}
	htmlPath := filepath.Join(dir, "error.pdf")
	if err := os.WriteFile(htmlPath, []byte("<html><body>proxy error</body></html>"), 0o644); err != nil {
		t.Fatalf("write HTML file: %v", err)
	}
	validPath := filepath.Join(dir, "paper.pdf")
	if err := os.WriteFile(validPath, []byte("%PDF-1.7\nbody"), 0o644); err != nil {
		t.Fatalf("write PDF file: %v", err)
	}
	cases := []struct {
		name    string
		path    string
		wantErr string
	}{
		{name: "open_failure", path: filepath.Join(dir, "missing-dir", "paper.pdf"), wantErr: "reopening downloaded PDF"},
		{name: "short_read", path: shortPath, wantErr: "reading"},
		{name: "bad_magic", path: htmlPath, wantErr: "not a PDF"},
		{name: "valid_header", path: validPath, wantErr: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := enrichPDFHasMagic(tc.path)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("enrichPDFHasMagic(%q) = %v, want nil", tc.path, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("enrichPDFHasMagic(%q) = %v, want error containing %q", tc.path, err, tc.wantErr)
			}
		})
	}
}

// TestApplyEnrichProposalLinkedFileRejectsCorruptRetainedPDF frames the magic
// gate on the consumer: a retry finds an HTML error page where the prior
// attempt's download should be and must fail without ever sending the create,
// rather than attaching an untrusted file to the item.
func TestApplyEnrichProposalLinkedFileRejectsCorruptRetainedPDF(t *testing.T) {
	withPDFSafety(t, nil)
	dest := filepath.Join(t.TempDir(), "paper.pdf")
	if err := os.WriteFile(dest, []byte("<html><body>proxy error</body></html>"), 0o644); err != nil {
		t.Fatalf("write corrupt retained PDF: %v", err)
	}
	postCount := 0
	zoteroSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/items/ABC/children":
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && r.URL.Path == "/items":
			postCount++
			_, _ = w.Write([]byte(`{"success":{"0":"CHILD1"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(zoteroSrv.Close)

	downloader := newEnrichPDFDownloader(zoteroSrv.Client())
	downloader.dialGuard = nil
	p := enrichProposal{
		Key:         "ABC",
		Category:    "missing_pdf",
		Action:      enrichActionAttach,
		Source:      "Unpaywall",
		DownloadURL: "http://example.invalid/paper.pdf",
		AttachMode:  "linked-file",
		PDFPath:     dest,
	}
	status, _, err := applyEnrichProposalWithContext(context.Background(), downloader, newEnrichWriteClient(t, zoteroSrv.URL), &p, &rootFlags{})
	if err == nil || status != "failed" {
		t.Fatalf("apply = status %q err %v, want failed for a corrupt retained PDF", status, err)
	}
	if !strings.Contains(err.Error(), "not a PDF") {
		t.Fatalf("apply error = %q, want the magic-gate rejection", err.Error())
	}
	if postCount != 0 {
		t.Fatalf("attachment creates = %d, want 0: an untrusted file must never reach the library", postCount)
	}
}

func TestApplyEnrichProposalLinkedFileReconcilesLostCreateResponse(t *testing.T) {
	withPDFSafety(t, nil)
	pdfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte("%PDF-1.7\nbody"))
	}))
	t.Cleanup(pdfSrv.Close)

	var child map[string]any
	postCount := 0
	zoteroSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/items/ABC/children":
			if child == nil {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{"key": "ATTACH1", "data": child}})
		case r.Method == http.MethodPost && r.URL.Path == "/items":
			if r.Header.Get("Zotero-Write-Token") == "" {
				http.Error(w, `{"error":"missing write token"}`, http.StatusBadRequest)
				return
			}
			var items []map[string]any
			if err := json.NewDecoder(r.Body).Decode(&items); err != nil || len(items) != 1 {
				http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
				return
			}
			child = items[0] // Zotero committed the child before its response was lost.
			postCount++
			http.Error(w, `{"error":"write token already submitted"}`, http.StatusPreconditionFailed)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(zoteroSrv.Close)

	dest := filepath.Join(t.TempDir(), "paper.pdf")
	downloader := newEnrichPDFDownloader(pdfSrv.Client())
	downloader.dialGuard = nil
	p := enrichProposal{
		Key:         "ABC",
		Category:    "missing_pdf",
		Action:      enrichActionAttach,
		Source:      "Unpaywall",
		AttachMode:  "linked-file",
		DownloadURL: pdfSrv.URL + "/paper.pdf",
		PDFPath:     dest,
	}
	status, reason, err := applyEnrichProposalWithContext(context.Background(), downloader, newEnrichWriteClient(t, zoteroSrv.URL), &p, &rootFlags{})
	if err != nil || status != "applied" {
		t.Fatalf("apply = status %q reason %v err %v, want reconciled apply", status, reason, err)
	}
	if postCount != 1 {
		t.Fatalf("create requests = %d, want 1", postCount)
	}
	if _, statErr := os.Stat(dest); statErr != nil {
		t.Fatalf("download missing after reconciled create: %v", statErr)
	}
	if child["path"] != dest {
		t.Fatalf("reconciled child path = %v, want existing downloaded file %q", child["path"], dest)
	}
}

func TestApplyEnrichProposal_PatchIncludesVersionAndProvenance(t *testing.T) {
	f := &fakeMutator{writeVersion: 42}
	p := enrichProposal{
		Key: "ABC", Category: "missing_doi", Action: enrichActionPatch,
		Source: "CrossRef", Fields: map[string]any{"DOI": "10.1/x"}, version: float64(7), provenanceExtra: true,
	}
	status, reason, err := applyEnrichProposalWithContext(context.Background(), enrichPDFDownloaderFactory(http.DefaultClient), f, &p, &rootFlags{})
	if err != nil || reason != nil || status != "applied" {
		t.Fatalf("apply = status %q reason %v err %v, want applied without reason/error", status, reason, err)
	}
	if f.patchPath != "/items/ABC" {
		t.Errorf("patch path = %q", f.patchPath)
	}
	if f.patchBody["DOI"] != "10.1/x" {
		t.Errorf("patch body DOI = %v", f.patchBody["DOI"])
	}
	if _, hasVersion := f.patchBody["version"]; hasVersion {
		t.Errorf("patch body must not carry a version key; got %v", f.patchBody)
	}
	if got := f.patchHeaders["If-Unmodified-Since-Version"]; got != "42" {
		t.Errorf("If-Unmodified-Since-Version header = %q, want 42", got)
	}
	if len(f.writeVerPaths) != 1 || f.writeVerPaths[0] != "/items/ABC" {
		t.Errorf("write version paths = %v, want [/items/ABC]", f.writeVerPaths)
	}
	extra, _ := f.patchBody["extra"].(string)
	if !strings.Contains(extra, "DOI added via CrossRef") {
		t.Errorf("extra provenance missing: %q", extra)
	}
}

func TestApplyEnrichProposal_AttachPostsChild(t *testing.T) {
	f := &fakeMutator{}
	p := enrichProposal{
		Key: "ABC", Category: "missing_pdf", Action: enrichActionAttach, Source: "Unpaywall",
		Attachment: map[string]any{"itemType": "attachment", "linkMode": "linked_url", "url": "https://oa/p.pdf", "parentItem": "ABC"},
	}
	status, reason, err := applyEnrichProposalWithContext(context.Background(), enrichPDFDownloaderFactory(http.DefaultClient), f, &p, &rootFlags{})
	if err != nil || reason != nil || status != "applied" {
		t.Fatalf("apply = (%q, %v, %v), want (applied, nil, nil)", status, reason, err)
	}
	if f.postPath != "/items" {
		t.Errorf("post path = %q, want /items", f.postPath)
	}
	arr, ok := f.postBody.([]map[string]any)
	if !ok || len(arr) != 1 || arr[0]["linkMode"] != "linked_url" {
		t.Errorf("post body = %v, want one linked_url attachment", f.postBody)
	}
}

// fakeLinkedURLLibrary models the write plane for one parent: it lists the
// linked_url children created so far and commits a POST at most once per
// Zotero-Write-Token (a replayed token answers 412, as Zotero does). dropFirst
// makes the first commit answer 500 after committing, the lost-response case.
type fakeLinkedURLLibrary struct {
	mu        sync.Mutex
	children  []map[string]any
	tokens    map[string]bool
	posts     int
	dropFirst bool
}

func (l *fakeLinkedURLLibrary) handler(parent string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		defer l.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/items/"+parent+"/children":
			rows := make([]map[string]any, 0, len(l.children))
			for i, child := range l.children {
				rows = append(rows, map[string]any{"key": fmt.Sprintf("CHILD%d", i+1), "data": child})
			}
			_ = json.NewEncoder(w).Encode(rows)
		case r.Method == http.MethodPost && r.URL.Path == "/items":
			l.posts++
			token := r.Header.Get("Zotero-Write-Token")
			if token != "" && l.tokens[token] {
				http.Error(w, "token already submitted", http.StatusPreconditionFailed)
				return
			}
			var body []map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			if l.tokens == nil {
				l.tokens = map[string]bool{}
			}
			if token != "" {
				l.tokens[token] = true
			}
			l.children = append(l.children, body[0])
			if l.dropFirst {
				l.dropFirst = false
				http.Error(w, "gateway lost the response", http.StatusBadGateway)
				return
			}
			_, _ = fmt.Fprintf(w, `{"successful":{"0":{"key":"CHILD%d"}},"success":{"0":"CHILD%d"},"unchanged":{},"failed":{}}`, len(l.children), len(l.children))
		default:
			http.NotFound(w, r)
		}
	}
}

func missingPDFProposal() enrichProposal {
	return enrichProposal{
		Key: "ABC", Category: "missing_pdf", Action: enrichActionAttach, Source: "Unpaywall",
		AttachMode: "linked-url", DownloadURL: "https://oa/p.pdf",
		Attachment: map[string]any{
			"itemType": "attachment", "linkMode": "linked_url", "title": "Open-access PDF (Unpaywall)",
			"url": "https://oa/p.pdf", "parentItem": "ABC", "contentType": "application/pdf",
		},
	}
}

// The --missing-pdf queue is a mirror query, so a run repeated before a sync
// selects the same parent again. The second apply must find the child the
// first one created on the write plane and create nothing.
func TestApplyEnrichProposalMissingPDFRerunCreatesOneAttachment(t *testing.T) {
	lib := &fakeLinkedURLLibrary{}
	srv := httptest.NewServer(lib.handler("ABC"))
	t.Cleanup(srv.Close)

	for run, wantStatus := range []string{"applied", "no_op"} {
		p := missingPDFProposal()
		status, reason, err := applyEnrichProposalWithContext(context.Background(), enrichPDFDownloaderFactory(http.DefaultClient), newEnrichWriteClient(t, srv.URL), &p, &rootFlags{})
		if err != nil || status != wantStatus {
			t.Fatalf("run %d = (%q, %v, %v), want %q", run+1, status, reason, err, wantStatus)
		}
	}
	if len(lib.children) != 1 || lib.posts != 1 {
		t.Fatalf("children = %d, POSTs = %d, want exactly one of each across two runs", len(lib.children), lib.posts)
	}
}

// A response lost after Zotero committed must not become a second attachment
// on the rerun, and the lost write must be reconciled to a result.
func TestApplyEnrichProposalMissingPDFLostResponseDoesNotDuplicate(t *testing.T) {
	t.Cleanup(client.SetRetryBackoffBaseForTest(time.Millisecond))
	lib := &fakeLinkedURLLibrary{dropFirst: true}
	srv := httptest.NewServer(lib.handler("ABC"))
	t.Cleanup(srv.Close)

	for run, wantStatus := range []string{"applied", "no_op"} {
		p := missingPDFProposal()
		status, reason, err := applyEnrichProposalWithContext(context.Background(), enrichPDFDownloaderFactory(http.DefaultClient), newEnrichWriteClient(t, srv.URL), &p, &rootFlags{})
		if err != nil || status != wantStatus {
			t.Fatalf("run %d = (%q, %v, %v), want %q", run+1, status, reason, err, wantStatus)
		}
	}
	if len(lib.children) != 1 {
		t.Fatalf("children = %d, want the lost write and the rerun to leave exactly one attachment", len(lib.children))
	}
}

// Deleting the attachment an earlier run created makes the same parent and URL
// eligible again, but Zotero answers a replayed write token with 412 whether or
// not the object it created still exists. A deliberate re-add must advance to
// the next token instead of failing on the spent one.
func TestApplyEnrichProposalMissingPDFReattachesAfterDeletion(t *testing.T) {
	lib := &fakeLinkedURLLibrary{}
	srv := httptest.NewServer(lib.handler("ABC"))
	t.Cleanup(srv.Close)

	for run := 1; run <= 3; run++ {
		p := missingPDFProposal()
		status, reason, err := applyEnrichProposalWithContext(context.Background(), enrichPDFDownloaderFactory(http.DefaultClient), newEnrichWriteClient(t, srv.URL), &p, &rootFlags{})
		if err != nil || status != "applied" {
			t.Fatalf("run %d = (%q, %v, %v), want applied", run, status, reason, err)
		}
		if len(lib.children) != 1 {
			t.Fatalf("run %d: children = %d, want 1", run, len(lib.children))
		}
		lib.children = nil // the operator deletes the attachment
	}
	if len(lib.tokens) != 3 {
		t.Fatalf("distinct write tokens = %d, want one fresh token per re-add", len(lib.tokens))
	}
}

// A child that exists only on the write plane (trashed children excluded) is
// found; the same URL on a trashed child does not block a fresh attachment.
func TestApplyEnrichProposalMissingPDFIgnoresTrashedChild(t *testing.T) {
	f := &fakeMutator{children: json.RawMessage(`[{"key":"OLD1","data":{"itemType":"attachment","linkMode":"linked_url","url":"https://oa/p.pdf","deleted":1}}]`)}
	p := missingPDFProposal()
	status, reason, err := applyEnrichProposalWithContext(context.Background(), enrichPDFDownloaderFactory(http.DefaultClient), f, &p, &rootFlags{})
	if err != nil || status != "applied" {
		t.Fatalf("apply = (%q, %v, %v), want applied", status, reason, err)
	}
	if f.postHeaders["Zotero-Write-Token"] == "" {
		t.Fatalf("POST headers = %v, want a Zotero-Write-Token", f.postHeaders)
	}
}

// A failed children read must stop the write: posting without knowing what the
// item already owns is how the duplicate got made.
func TestApplyEnrichProposalMissingPDFFailsClosedOnChildrenReadError(t *testing.T) {
	f := &fakeMutator{childrenErr: errors.New("write plane unreachable")}
	p := missingPDFProposal()
	status, _, err := applyEnrichProposalWithContext(context.Background(), enrichPDFDownloaderFactory(http.DefaultClient), f, &p, &rootFlags{})
	if err == nil || status != "failed" {
		t.Fatalf("apply status %q err %v, want failed", status, err)
	}
	if f.postPath != "" {
		t.Fatalf("POSTed %q after the children read failed", f.postPath)
	}
}

// A Zotero batch write answers HTTP 200 and reports a rejected element only in
// the body, so the transport error is nil for a write that never landed. The
// linked-url attach must read that body instead of assuming success.
func TestApplyEnrichProposalLinkedURLReadsBatchOutcome(t *testing.T) {
	tests := []struct {
		name       string
		response   string
		wantStatus string
		wantErr    bool
		wantDetail string
	}{
		{
			name:       "per-element rejection",
			response:   `{"successful":{},"success":{},"unchanged":{},"failed":{"0":{"code":400,"message":"Invalid URL"}}}`,
			wantStatus: "failed",
			wantErr:    true,
			wantDetail: "Invalid URL",
		},
		{
			name:       "no outcome for the element",
			response:   `{}`,
			wantStatus: "failed",
			wantErr:    true,
			wantDetail: "could not read created linked-url attachment key",
		},
		{
			name:       "created",
			response:   `{"successful":{"0":{"key":"ATTACH1"}},"success":{"0":"ATTACH1"},"unchanged":{},"failed":{}}`,
			wantStatus: "applied",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			posts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/items/ABC/children" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`[]`))
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/items" {
					http.NotFound(w, r)
					return
				}
				posts++
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.response))
			}))
			t.Cleanup(srv.Close)

			p := enrichProposal{
				Key: "ABC", Category: "missing_pdf", Action: enrichActionAttach, Source: "Unpaywall",
				AttachMode: "linked-url",
				Attachment: map[string]any{"itemType": "attachment", "linkMode": "linked_url", "url": "https://oa/p.pdf", "parentItem": "ABC"},
			}
			status, reason, err := applyEnrichProposalWithContext(context.Background(), enrichPDFDownloaderFactory(http.DefaultClient), newEnrichWriteClient(t, srv.URL), &p, &rootFlags{})
			if posts != 1 {
				t.Fatalf("POST /items requests = %d, want 1", posts)
			}
			if status != tt.wantStatus {
				t.Fatalf("status = %q reason %v err %v, want %q", status, reason, err, tt.wantStatus)
			}
			if tt.wantErr {
				if err == nil {
					t.Fatalf("err = nil, want the batch rejection to reach the operator's exit code")
				}
				if !strings.Contains(fmt.Sprint(reason), tt.wantDetail) {
					t.Fatalf("reason = %v, want it to contain %q", reason, tt.wantDetail)
				}
				return
			}
			if err != nil || reason != nil {
				t.Fatalf("apply = (%q, %v, %v), want (applied, nil, nil)", status, reason, err)
			}
		})
	}
}

// TestEnrichProposalChangesAttachNeverNamesParentField guards against
// attributing the child-attachment POST to the parent item's own schema
// fields (e.g. "url") in the mirror-replayed Change: the linked-url attach
// path must record the child body under a synthetic field with a non-string
// Add, which a fail-closed mirror can never replay onto a real parent field.
func TestEnrichProposalChangesAttachNeverNamesParentField(t *testing.T) {
	p := enrichProposal{
		Key: "K1", Category: "missing_pdf", Action: enrichActionAttach,
		Source: "Unpaywall", AttachMode: "linked-url", DownloadURL: "https://oa.example/p.pdf",
		Attachment: map[string]any{
			"itemType": "attachment", "linkMode": "linked_url", "title": "Open-access PDF (Unpaywall)",
			"url": "https://oa.example/p.pdf", "parentItem": "K1", "contentType": "application/pdf",
		},
	}
	changes := enrichProposalChanges(p)
	if len(changes) != 1 {
		t.Fatalf("changes = %+v, want exactly one attach Change", changes)
	}
	c := changes[0]
	if c.Field == "url" {
		t.Fatalf("attach Change named the parent's real %q field with Add=%v; Zotero never writes the parent's url field for a linked-url attach", c.Field, c.Add)
	}
	if _, isString := c.Add.(string); isString {
		t.Fatalf("attach Change %+v carries a string Add on field %q; a fail-closed mirror could replay a string onto a matching real field name", c, c.Field)
	}
	body, ok := c.Add.(map[string]any)
	if !ok || body["url"] != "https://oa.example/p.pdf" || body["parentItem"] != "K1" {
		t.Fatalf("attach Change body = %v, want the full child attachment body", c.Add)
	}
}

func TestApplyEnrichProposal_ConflictStatusIsTyped(t *testing.T) {
	f := &fakeMutator{writeVersion: 9, patchErr: &client.APIError{Method: http.MethodPatch, Path: "/items/ABC", StatusCode: http.StatusPreconditionFailed, Body: "stale"}}
	p := enrichProposal{
		Key: "ABC", Category: "missing_doi", Action: enrichActionPatch,
		Source: "CrossRef", Fields: map[string]any{"DOI": "10.1/x"}, version: float64(7),
	}
	status, reason, err := applyEnrichProposalWithContext(context.Background(), enrichPDFDownloaderFactory(http.DefaultClient), f, &p, &rootFlags{})
	if err == nil || status != "conflict" || reason != "stale" {
		t.Fatalf("apply = status %q reason %v err %v, want typed conflict with API body reason", status, reason, err)
	}
}

// seedEnrichStore writes one missing-DOI item to the canonical dbPath under the
// test-isolated HOME.
func seedEnrichStore(t *testing.T, extra ...string) localQueryStore {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	k1Data := map[string]any{
		"key":      "K1",
		"itemType": "journalArticle",
		"title":    "Attention Is All You Need",
		"creators": []any{map[string]any{"lastName": "Vaswani"}},
	}
	if len(extra) > 0 {
		k1Data["extra"] = extra[0]
	}
	k1, err := json.Marshal(map[string]any{"key": "K1", "version": 9, "data": k1Data})
	if err != nil {
		t.Fatalf("marshal seed item: %v", err)
	}
	items := []json.RawMessage{
		json.RawMessage(k1),
		json.RawMessage(`{"key":"K2","version":3,"data":{"key":"K2","itemType":"journalArticle","title":"No Match In CrossRef Here"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_ = db.Close()

	rawDB, err := openStoreForRead(context.Background(), "zotio")
	if err != nil || rawDB == nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	return localQueryStore{rawDB}
}

func seedEnrichWorkQueueStore(t *testing.T, items []json.RawMessage) localQueryStore {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "work-queue.toml"))
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	rawDB, err := openStoreForRead(context.Background(), "zotio")
	if err != nil || rawDB == nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	return localQueryStore{rawDB}
}

func seedEnrichPDFStore(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	item := json.RawMessage(`{"key":"KPDFAAAA","version":4,"data":{"key":"KPDFAAAA","itemType":"journalArticle","title":"PDF Paper","DOI":"10.1/pdf"}}`)
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{item}); err != nil {
		t.Fatalf("seed PDF item: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

func TestBuildEnrichProposals_DOIFromStore(t *testing.T) {
	srv := crossRefSearchServer(t, "Attention Is All You Need", "10.1/attention")
	withBase(t, &enrichCrossRefBase, srv.URL)
	db := seedEnrichStore(t)

	proposals, skipped, err := buildEnrichProposals(context.Background(), db, testEnrichSession(http.DefaultClient), "missing_doi", 25, "", nil, "", false, false, "linked-url", "")
	if err != nil {
		t.Fatalf("build proposals: %v", err)
	}
	if len(proposals) != 1 {
		t.Fatalf("proposals = %d, want 1: %+v", len(proposals), proposals)
	}
	if proposals[0].Key != "K1" || proposals[0].Fields["DOI"] != "10.1/attention" {
		t.Errorf("proposal = %+v, want K1 with DOI", proposals[0])
	}
	if proposals[0].version != float64(9) {
		t.Errorf("proposal version = %v, want 9", proposals[0].version)
	}
	// K2's title has no CrossRef match -> skipped, not silently dropped.
	if len(skipped) != 1 || skipped[0].Key != "K2" {
		t.Errorf("skipped = %+v, want K2", skipped)
	}
}

func TestBuildEnrichProposals_CitationQueueRoutesAndScopes(t *testing.T) {
	withBase(t, &enrichCrossRefBase, crossRefWorkServer(t).URL)
	db := seedEnrichWorkQueueStore(t, []json.RawMessage{
		// CFIX lacks a venue and carries a DOI: the fixable case.
		json.RawMessage(`{"key":"CFIX","version":2,"data":{"key":"CFIX","itemType":"journalArticle","title":"Needs Venue","creators":[{"lastName":"A","creatorType":"author"}],"date":"2020","DOI":"10.1/fix"}}`),
		// CNODOI lacks a venue and a DOI: queued, but unresolvable.
		json.RawMessage(`{"key":"CNODOI","version":2,"data":{"key":"CNODOI","itemType":"journalArticle","title":"No DOI","creators":[{"lastName":"B","creatorType":"author"}],"date":"2020"}}`),
		// CDONE is complete and must never enter the queue.
		json.RawMessage(`{"key":"CDONE","version":2,"data":{"key":"CDONE","itemType":"journalArticle","title":"Done","creators":[{"lastName":"C","creatorType":"author"}],"date":"2020","publicationTitle":"J"}}`),
	})

	proposals, skipped, err := buildEnrichProposals(context.Background(), db, testEnrichSession(http.DefaultClient), "missing_citation", 25, "", nil, "", false, false, "linked-url", "")
	if err != nil {
		t.Fatalf("build proposals: %v", err)
	}
	if len(proposals) != 1 || proposals[0].Key != "CFIX" {
		t.Fatalf("proposals = %+v, want one for CFIX", proposals)
	}
	if proposals[0].Fields["publicationTitle"] != "Provider Venue" {
		t.Fatalf("fields = %#v, want the venue filled", proposals[0].Fields)
	}
	if len(skipped) != 1 || skipped[0].Key != "CNODOI" {
		t.Fatalf("skipped = %+v, want one skip for CNODOI", skipped)
	}

	// An exact key scope filters the queue in Go, so assert it narrows rather
	// than widening back to every queued candidate.
	proposals, _, err = buildEnrichProposals(context.Background(), db, testEnrichSession(http.DefaultClient), "missing_citation", 25, "", map[string]bool{"CNODOI": true}, "", false, false, "linked-url", "")
	if err != nil {
		t.Fatalf("build proposals with key scope: %v", err)
	}
	if len(proposals) != 0 {
		t.Fatalf("proposals = %+v, want none: the only selected key has no DOI", proposals)
	}
}

func TestEnrichWorkQueueForKeys_CitationDoesNotDuplicateRows(t *testing.T) {
	db := seedEnrichWorkQueueStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"CQ1","version":1,"data":{"key":"CQ1","itemType":"journalArticle","title":"One","creators":[{"lastName":"A","creatorType":"author"}],"date":"2020"}}`),
		json.RawMessage(`{"key":"CQ2","version":1,"data":{"key":"CQ2","itemType":"journalArticle","title":"Two","creators":[{"lastName":"B","creatorType":"author"}],"date":"2020"}}`),
	})

	rows, err := enrichWorkQueueForKeys(context.Background(), db, "missing_citation", 0, "", map[string]bool{"CQ1": true, "CQ2": true})
	if err != nil {
		t.Fatalf("work queue: %v", err)
	}
	seen := map[string]int{}
	for _, r := range rows {
		seen[sqlStringValue(r["key"])]++
	}
	if len(rows) != 2 || seen["CQ1"] != 1 || seen["CQ2"] != 1 {
		t.Fatalf("rows = %v, want CQ1 and CQ2 exactly once each", seen)
	}

	// The limit applies to the merged result, not to any one query.
	rows, err = enrichWorkQueueForKeys(context.Background(), db, "missing_citation", 1, "", map[string]bool{"CQ1": true, "CQ2": true})
	if err != nil {
		t.Fatalf("work queue with limit: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want the limit of 1 applied", len(rows))
	}
}

// Semantic Scholar is the final exact-title DOI fallback after CrossRef and OpenAlex miss.
func TestBuildEnrichProposals_DOIFromSemanticScholarFallback(t *testing.T) {
	cr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"items":[]}}`))
	}))
	t.Cleanup(cr.Close)
	withBase(t, &enrichCrossRefBase, cr.URL)
	oa := openAlexWorkServer(t, `{"results":[]}`)
	withBase(t, &enrichOpenAlexBase, oa.URL)
	ss := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("query") == "Attention Is All You Need" {
			_, _ = w.Write([]byte(`{"data":[{"title":"Attention Is All You Need","externalIds":{"DOI":"10.555/semantic"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(ss.Close)
	withBase(t, &enrichSemanticScholarBase, ss.URL)
	db := seedEnrichStore(t)

	proposals, skipped, err := buildEnrichProposals(context.Background(), db, testEnrichSession(http.DefaultClient), "missing_doi", 25, "", nil, "", true, true, "linked-url", "")
	if err != nil {
		t.Fatalf("build proposals: %v", err)
	}
	if len(proposals) != 1 {
		t.Fatalf("proposals = %d, want 1: %+v (skipped=%+v)", len(proposals), proposals, skipped)
	}
	if proposals[0].Source != "Semantic Scholar" {
		t.Fatalf("source = %q, want Semantic Scholar", proposals[0].Source)
	}
	if proposals[0].Fields["DOI"] != "10.555/semantic" {
		t.Errorf("DOI = %v, want Semantic Scholar DOI", proposals[0].Fields["DOI"])
	}
}

// Collection scoping should filter the local work queue
// before enrichment providers are asked to resolve candidates.
func TestItemsEnrichMissingDOICollectionScope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"items":[` +
			`{"title":["In Collection"],"DOI":"10.1/in"},` +
			`{"title":["Outside Collection"],"DOI":"10.1/out"}` +
			`]}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)

	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "collection.toml"))
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"KCOL","version":1,"data":{"key":"KCOL","itemType":"journalArticle","title":"In Collection","collections":["CXXXXXXX"]}}`),
		json.RawMessage(`{"key":"KOUT","version":2,"data":{"key":"KOUT","itemType":"journalArticle","title":"Outside Collection"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_ = db.Close()

	flags := &rootFlags{asJSON: true, maxChanges: -1}
	cmd := newItemsEnrichCmd(flags)
	cmd.SetArgs([]string{"--missing-doi", "--collection", "CXXXXXXX"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("enrich: %v", err)
	}

	var env mutation.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	if env.Plan.Summary.Planned != 1 || len(env.Plan.Operations) != 1 {
		t.Fatalf("expected one scoped proposal, got summary=%+v ops=%+v", env.Plan.Summary, env.Plan.Operations)
	}
	if env.Plan.Operations[0].Key != "KCOL" {
		t.Errorf("proposal key = %q, want KCOL", env.Plan.Operations[0].Key)
	}
	// The out-of-collection item is neither skipped nor looked up: the run's
	// outcomes name only the scoped item.
	journal, _ := env.Journal.(map[string]any)
	if journal["skipped"] != nil {
		t.Errorf("unexpected skipped journal from out-of-collection item: %+v", env.Journal)
	}
	if outcomes, _ := journal["outcomes"].([]any); len(outcomes) != 1 || !strings.Contains(fmt.Sprint(outcomes[0]), "KCOL") {
		t.Errorf("outcomes = %+v, want only KCOL", journal["outcomes"])
	}
}

// repair_pdf has no unkeyed queue. The legacy collection flag must therefore
// lower to an exact scope before the queue is built.
func TestItemsEnrichRepairPDFCollectionScope(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "repair-collection.toml"))
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"KPDFAAAA","version":4,"data":{"key":"KPDFAAAA","itemType":"journalArticle","title":"Broken","DOI":"10.1/pdf","collections":["CXXXXXXX"]}}`),
		json.RawMessage(`{"key":"ATBROKE","version":4,"data":{"key":"ATBROKE","itemType":"attachment","parentItem":"KPDFAAAA","contentType":"application/pdf","linkMode":"imported_file","filename":"gone.pdf"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	upw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"best_oa_location":{"url":"https://example.org/oa.pdf"}}`))
	}))
	t.Cleanup(upw.Close)
	withBase(t, &enrichUnpaywallBase, upw.URL)

	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SetArgs([]string{"--repair-pdf", "--collection", "CXXXXXXX", "--email", "me@example.com"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("repair with collection scope: %v; out=%s", err, out.String())
	}

	var env mutation.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	if env.Plan.Summary.Planned != 1 || len(env.Plan.Operations) != 1 || env.Plan.Operations[0].Key != "KPDFAAAA" {
		t.Fatalf("plan = %+v, want one repair for collection item KPDFAAAA", env.Plan)
	}
}

// A direct key scope keeps one-shot automation from creating a temporary
// --keys-from file and avoids widening into the general work queue.
func TestItemsEnrichMissingDOIKeys(t *testing.T) {
	var requested []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query.bibliographic")
		requested = append(requested, q)
		_, _ = w.Write([]byte(`{"message":{"items":[` +
			`{"title":["In Selection"],"DOI":"10.1/in"},` +
			`{"title":["Outside Selection"],"DOI":"10.1/out"}` +
			`]}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)

	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "keys-from.toml"))
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"KINAAAAA","version":1,"data":{"key":"KINAAAAA","itemType":"journalArticle","title":"In Selection"}}`),
		json.RawMessage(`{"key":"KOUT","version":2,"data":{"key":"KOUT","itemType":"journalArticle","title":"Outside Selection"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_ = db.Close()

	flags := &rootFlags{asJSON: true, maxChanges: -1}
	cmd := newItemsEnrichCmd(flags)
	cmd.SetArgs([]string{"--missing-doi", "--keys", "KINAAAAA"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("enrich: %v", err)
	}

	var env mutation.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	if env.Plan.Summary.Planned != 1 || len(env.Plan.Operations) != 1 {
		t.Fatalf("expected one exact-key proposal, got summary=%+v ops=%+v", env.Plan.Summary, env.Plan.Operations)
	}
	if env.Plan.Operations[0].Key != "KINAAAAA" {
		t.Errorf("proposal key = %q, want KINAAAAA", env.Plan.Operations[0].Key)
	}
	if len(requested) != 1 || !strings.Contains(requested[0], "In Selection") {
		t.Errorf("provider calls = %v, want only In Selection", requested)
	}
}

// The whole point of the fixer is that the diagnostic's own JSON drives it, so
// assert the health report pipes into enrich without a hand-built key list.
func TestItemsEnrichMissingCitationConsumesHealthReport(t *testing.T) {
	withBase(t, &enrichCrossRefBase, crossRefWorkServer(t).URL)

	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "citation-pipe.toml"))
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"CPIPEAAA","version":5,"data":{"key":"CPIPEAAA","itemType":"journalArticle","title":"Needs Venue","creators":[{"lastName":"A","creatorType":"author"}],"date":"2020","DOI":"10.1/pipe"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_ = db.Close()

	report := FindingsReport{Findings: []Finding{{
		Kind:        "missing_citation",
		Severity:    sevHigh,
		ItemKey:     "CPIPEAAA",
		Source:      FindingSource{Kind: "local"},
		Autofixable: true,
	}}}
	piped, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}

	flags := &rootFlags{asJSON: true, maxChanges: -1}
	cmd := newItemsEnrichCmd(flags)
	cmd.SetArgs([]string{"--missing-citation", "--keys-from", "-"})
	cmd.SetIn(bytes.NewReader(piped))
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("enrich --missing-citation: %v", err)
	}

	var env mutation.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	if env.Plan.Summary.Planned != 1 || len(env.Plan.Operations) != 1 {
		t.Fatalf("expected one proposal, got summary=%+v ops=%+v", env.Plan.Summary, env.Plan.Operations)
	}
	op := env.Plan.Operations[0]
	if op.Key != "CPIPEAAA" {
		t.Fatalf("proposal key = %q, want CPIPEAAA", op.Key)
	}
	var venue string
	for _, change := range op.Changes {
		if change.Field == "publicationTitle" {
			venue, _ = change.Add.(string)
		}
		if change.Field == "title" || change.Field == "creators" || change.Field == "date" {
			t.Errorf("proposal touches %q, which the item already has", change.Field)
		}
	}
	if venue != "Provider Venue" {
		t.Fatalf("planned changes = %+v, want publicationTitle filled", op.Changes)
	}
}

func TestEnrichProvenanceLineNamesCitationFields(t *testing.T) {
	// The default label is "DOI"; a citation patch that wrote a date and a
	// venue must not claim it added a DOI.
	p := enrichProposal{
		Category: "missing_citation",
		Source:   "CrossRef",
		Fields:   map[string]any{"publicationTitle": "J", "date": "2020"},
	}
	line := enrichProvenanceLine(&p)
	if !strings.Contains(line, "date+publicationTitle added via CrossRef") {
		t.Fatalf("provenance = %q, want it to name the fields written", line)
	}
	if strings.Contains(line, "DOI") {
		t.Fatalf("provenance = %q, must not claim a DOI was added", line)
	}
}

func TestItemsEnrichMissingDOIKeysFromOutsideDefaultLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		title := r.URL.Query().Get("query.bibliographic")
		_, _ = fmt.Fprintf(w, `{"message":{"items":[{"title":[%q],"DOI":"10.1/selected"}]}}`, title)
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)

	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "keys-from-limit.toml"))
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	items := make([]json.RawMessage, 0, 26)
	for i := range 26 {
		key := fmt.Sprintf("KEYAAAA%c", rune('A'+i))
		title := fmt.Sprintf("Candidate %02d", i)
		item, err := json.Marshal(map[string]any{
			"key":     key,
			"version": 1,
			"data": map[string]any{
				"key":       key,
				"itemType":  "journalArticle",
				"title":     title,
				"dateAdded": fmt.Sprintf("2026-01-%02dT00:00:00Z", i+1),
			},
		})
		if err != nil {
			t.Fatalf("marshal %s: %v", key, err)
		}
		items = append(items, item)
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	keysPath := filepath.Join(t.TempDir(), "keys.txt")
	if err := os.WriteFile(keysPath, []byte("KEYAAAAA\n"), 0o600); err != nil {
		t.Fatalf("write keys: %v", err)
	}
	flags := &rootFlags{asJSON: true, maxChanges: -1}
	cmd := newItemsEnrichCmd(flags)
	cmd.SetArgs([]string{"--missing-doi", "--no-openalex", "--no-semantic-scholar", "--keys-from", keysPath})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("enrich: %v", err)
	}

	var env mutation.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	if env.Plan.Summary.Planned != 1 || len(env.Plan.Operations) != 1 {
		t.Fatalf("expected oldest requested item in plan, got summary=%+v ops=%+v", env.Plan.Summary, env.Plan.Operations)
	}
	if env.Plan.Operations[0].Key != "KEYAAAAA" {
		t.Errorf("proposal key = %q, want oldest requested key KEYAAAAA", env.Plan.Operations[0].Key)
	}
}

func TestBuildEnrichProposalsKeysApplyLimit(t *testing.T) {
	var requested []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		title := r.URL.Query().Get("query.bibliographic")
		requested = append(requested, title)
		_, _ = fmt.Fprintf(w, `{"message":{"items":[{"title":[%q],"DOI":"10.1/selected"}]}}`, title)
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)

	db := seedEnrichWorkQueueStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"KOLD","version":1,"data":{"key":"KOLD","itemType":"journalArticle","title":"Selected Old","dateAdded":"2026-01-01T00:00:00Z"}}`),
		json.RawMessage(`{"key":"KNEW","version":1,"data":{"key":"KNEW","itemType":"journalArticle","title":"Selected New","dateAdded":"2026-01-03T00:00:00Z"}}`),
		json.RawMessage(`{"key":"KOUT","version":1,"data":{"key":"KOUT","itemType":"journalArticle","title":"Outside Selection","dateAdded":"2026-01-04T00:00:00Z"}}`),
	})

	proposals, skipped, err := buildEnrichProposals(context.Background(), db, testEnrichSession(http.DefaultClient), "missing_doi", 1, "", map[string]bool{"KOLD": true, "KNEW": true}, "", false, false, "linked-url", "")
	if err != nil {
		t.Fatalf("build proposals: %v", err)
	}
	if len(skipped) != 0 || len(proposals) != 1 {
		t.Fatalf("proposals=%+v skipped=%+v, want only the newest selected proposal", proposals, skipped)
	}
	if proposals[0].Key != "KNEW" {
		t.Errorf("proposal key = %q, want KNEW", proposals[0].Key)
	}
	if len(requested) != 1 || requested[0] != "Selected New" {
		t.Errorf("provider calls = %v, want only Selected New", requested)
	}
}

func TestEnrichWorkQueueForKeysChunks(t *testing.T) {
	items := make([]json.RawMessage, 0, enrichKeyChunkSize+2)
	keys := make(map[string]bool, enrichKeyChunkSize+1)
	for i := range enrichKeyChunkSize + 1 {
		key := fmt.Sprintf("K%04d", i)
		item, err := json.Marshal(map[string]any{
			"key":     key,
			"version": 1,
			"data": map[string]any{
				"key":       key,
				"itemType":  "journalArticle",
				"title":     key,
				"dateAdded": "2026-01-01T00:00:00Z",
			},
		})
		if err != nil {
			t.Fatalf("marshal %s: %v", key, err)
		}
		items = append(items, item)
		keys[key] = true
	}
	items = append(items, json.RawMessage(`{"key":"KOUT","version":1,"data":{"key":"KOUT","itemType":"journalArticle","title":"Outside Selection","dateAdded":"2026-01-02T00:00:00Z"}}`))

	db := seedEnrichWorkQueueStore(t, items)
	rows, err := enrichWorkQueueForKeys(context.Background(), db, "missing_doi", 0, "", keys)
	if err != nil {
		t.Fatalf("query key-scoped work queue: %v", err)
	}
	if len(rows) != len(keys) {
		t.Fatalf("rows = %d, want %d", len(rows), len(keys))
	}
	for _, row := range rows {
		if !keys[sqlStringValue(row["key"])] {
			t.Errorf("unrequested key returned: %q", sqlStringValue(row["key"]))
		}
	}
}

// A command cancelled before enrichment starts must not read its work queue:
// the queue query returns the cancellation instead of a queue to resolve.
func TestBuildEnrichProposalsStopsOnCancelledContext(t *testing.T) {
	db := seedEnrichStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	proposals, skipped, err := buildEnrichProposals(ctx, db, testEnrichSession(http.DefaultClient), "missing_doi", 25, "", nil, "", false, false, "linked-url", "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("build proposals error = %v, want context.Canceled", err)
	}
	if len(proposals) != 0 || len(skipped) != 0 {
		t.Fatalf("proposals = %+v, skipped = %+v, want none after cancellation", proposals, skipped)
	}
}

func TestItemsEnrichPreviewEnvelope(t *testing.T) {
	srv := crossRefSearchServer(t, "Attention Is All You Need", "10.1/attention")
	withBase(t, &enrichCrossRefBase, srv.URL)
	_ = seedEnrichStore(t) // sets HOME to the seeded store

	flags := &rootFlags{asJSON: true, maxChanges: -1} // no yes -> preview only
	cmd := newItemsEnrichCmd(flags)
	cmd.SetArgs([]string{"--missing-doi", "--no-openalex", "--no-semantic-scholar"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("enrich: %v", err)
	}

	var env mutation.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	if !env.OK || env.Mode != "preview" || env.PreviewReason != "default" || env.Result != nil {
		t.Errorf("expected ordinary preview envelope, got ok=%v mode=%q reason=%q result=%+v", env.OK, env.Mode, env.PreviewReason, env.Result)
	}
	if env.Plan.Summary.Planned != 1 || len(env.Plan.Operations) != 1 {
		t.Fatalf("expected 1 planned proposal, got summary=%+v ops=%+v", env.Plan.Summary, env.Plan.Operations)
	}
	got := env.Plan.Operations[0].Changes
	if len(got) != 1 || got[0].Field != "DOI" || got[0].Add != "10.1/attention" {
		t.Errorf("proposal changes = %+v, want only the DOI change that write-through can replay safely", got)
	}
}

func TestItemsEnrichAttachModeRequiresMissingPDF(t *testing.T) {
	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SetArgs([]string{"--missing-doi", "--attach-mode", "linked-file"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "--attach-mode is only valid with --missing-pdf") {
		t.Fatalf("err = %v, code=%d; want usage error for --attach-mode without --missing-pdf", err, ExitCode(err))
	}
}

func TestItemsEnrichLinkedFileRequiresPDFDir(t *testing.T) {
	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SetArgs([]string{"--missing-pdf", "--attach-mode", "linked-file"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "--pdf-dir is required") {
		t.Fatalf("err = %v, code=%d; want usage error for linked-file without --pdf-dir", err, ExitCode(err))
	}
}

// --repair-pdf must never infer its own cohort. Its queue is "named items that
// HAVE a PDF", so an unscoped apply would attach a second open-access copy to
// every healthy item in the library.
func TestItemsEnrichRepairPDFRefusesAnUnnamedCohort(t *testing.T) {
	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SetArgs([]string{"--repair-pdf"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "--repair-pdf requires --keys") {
		t.Fatalf("err = %v, code=%d; want a usage error demanding an explicit key set", err, ExitCode(err))
	}
}

// The attachment flags belong to the PDF path, and --repair-pdf is on it.
func TestItemsEnrichRepairPDFAcceptsAttachmentFlags(t *testing.T) {
	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SetArgs([]string{"--repair-pdf", "--keys", "P1", "--attach-mode", "linked-file"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--pdf-dir is required") {
		t.Fatalf("err = %v; want the linked-file --pdf-dir demand, not a rejection of --attach-mode", err)
	}
}

func TestItemsEnrichStoredModePointsAtAttachmentsAdd(t *testing.T) {
	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, via: "web", maxChanges: -1})
	cmd.SetArgs([]string{"--missing-pdf", "--attach-mode", "stored"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "not supported by items enrich") || !strings.Contains(err.Error(), "zotio attachments add") {
		t.Fatalf("err = %v, code=%d; want usage error routing stored mode to attachments add", err, ExitCode(err))
	}
}

func TestItemsEnrichLinkedFilePreviewDoesNotDownload(t *testing.T) {
	seedEnrichPDFStore(t)
	pdfRequests := 0
	pdfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pdfRequests++
		_, _ = w.Write([]byte("%PDF-1.7"))
	}))
	t.Cleanup(pdfSrv.Close)
	upw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"best_oa_location":{"url_for_pdf":"` + pdfSrv.URL + `/paper.pdf"}}`))
	}))
	t.Cleanup(upw.Close)
	withBase(t, &enrichUnpaywallBase, upw.URL)

	destDir := filepath.Join(t.TempDir(), "pdfs")
	flags := &rootFlags{asJSON: true, maxChanges: -1}
	cmd := newItemsEnrichCmd(flags)
	cmd.SetArgs([]string{"--missing-pdf", "--email", "me@example.com", "--attach-mode", "linked-file", "--pdf-dir", destDir})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("enrich preview: %v", err)
	}
	if pdfRequests != 0 {
		t.Fatalf("preview downloaded PDF %d time(s), want 0", pdfRequests)
	}
	var env mutation.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if env.Plan.Summary.Planned != 1 || len(env.Plan.Operations) != 1 {
		t.Fatalf("plan = %+v ops=%+v, want one PDF proposal", env.Plan.Summary, env.Plan.Operations)
	}
	got := fmt.Sprint(env.Plan.Operations[0].Changes[0].Add)
	if !strings.Contains(got, "linked-file ->") || !strings.Contains(got, filepath.Join(destDir, "KPDFAAAA.pdf")) || !strings.Contains(got, pdfSrv.URL+"/paper.pdf") {
		t.Fatalf("preview change = %q, want mode, destination, and download URL", got)
	}
}

// End to end: the item already owns a broken PDF child, which is exactly the
// shape --missing-pdf refuses. This is the whole handoff from
// broken_attachment_file to a runnable fixer, so it is asserted through the
// command, not the queue.
func TestItemsEnrichRepairPDFProposesForAnAlreadyAttachedItem(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"KPDFAAAA","version":4,"data":{"key":"KPDFAAAA","itemType":"journalArticle","title":"PDF Paper","DOI":"10.1/pdf"}}`),
		json.RawMessage(`{"key":"ATBROKE","version":4,"data":{"key":"ATBROKE","itemType":"attachment","parentItem":"KPDFAAAA","contentType":"application/pdf","linkMode":"imported_file","filename":"gone.pdf"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	upw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"best_oa_location":{"url":"https://example.org/oa.pdf"}}`))
	}))
	t.Cleanup(upw.Close)
	withBase(t, &enrichUnpaywallBase, upw.URL)

	run := func(flag string) mutation.Envelope {
		t.Helper()
		cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
		cmd.SetArgs([]string{flag, "--keys", "KPDFAAAA", "--email", "me@example.com"})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("enrich %s: %v; out=%s", flag, err, out.String())
		}
		var env mutation.Envelope
		if err := json.Unmarshal(out.Bytes(), &env); err != nil {
			t.Fatalf("decode %s envelope: %v", flag, err)
		}
		return env
	}

	if env := run("--missing-pdf"); env.Plan.Summary.Planned != 0 {
		t.Fatalf("--missing-pdf planned %d, want 0: the item already has a PDF child", env.Plan.Summary.Planned)
	}
	env := run("--repair-pdf")
	if env.Plan.Summary.Planned != 1 || len(env.Plan.Operations) != 1 {
		t.Fatalf("--repair-pdf plan = %+v ops=%+v, want one attachment proposal", env.Plan.Summary, env.Plan.Operations)
	}
	if got := fmt.Sprint(env.Plan.Operations[0].Changes[0].Add); !strings.Contains(got, "https://example.org/oa.pdf") {
		t.Fatalf("planned change = %q, want the resolved open-access URL", got)
	}
}

// Subject tags are written into the operator's library, so the selection rule
// is the contract: confident concepts only, strongest first, capped, and
// namespaced so a managed term never looks like a hand-typed tag.
func TestResolveSubjectsViaOpenAlexKeepsConfidentTermsOnly(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"results":[{"concepts":[
			{"display_name":"Weak","score":0.49},
			{"display_name":"Machine learning","score":0.62},
			{"display_name":"Computer science","score":0.98},
			{"display_name":"Attention","score":0.71},
			{"display_name":"","score":0.99},
			{"display_name":"Machine learning","score":0.55},
			{"display_name":"A","score":0.9},
			{"display_name":"B","score":0.9},
			{"display_name":"C","score":0.9},
			{"display_name":"D","score":0.9}
		]}]}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichOpenAlexBase, srv.URL)

	tags, ok, _ := resolveSubjectsViaOpenAlex(context.Background(), testEnrichSession(http.DefaultClient), "10.1/x", "me@example.com")
	if !ok {
		t.Fatal("want concepts resolved")
	}
	// Strongest first, and exactly the cap: the response deliberately offers
	// more qualifying concepts than the cap allows.
	want := []string{
		"concept/Computer science", "concept/A", "concept/B",
		"concept/C", "concept/D", "concept/Attention",
	}
	if len(tags) != len(want) {
		t.Fatalf("tags = %v, want %d capped entries", tags, len(want))
	}
	for _, tag := range tags {
		if !strings.HasPrefix(tag, "concept/") {
			t.Errorf("tag %q is not namespaced", tag)
		}
		if tag == "concept/Weak" || tag == "concept/" {
			t.Errorf("tag %q should have been filtered", tag)
		}
	}
	// "Machine learning" scores 0.62, above the threshold, yet loses its slot
	// to six stronger terms: proof the sort runs before the cap.
	if tags[0] != "concept/Computer science" {
		t.Errorf("tags[0] = %q, want the highest-scoring concept first", tags[0])
	}
	if !strings.Contains(gotQuery, "mailto=me%40example.com") {
		t.Errorf("query = %q, want the polite-pool mailto", gotQuery)
	}

	// An unscored or weakly scored work yields no proposal at all, which the
	// caller reports as a skip rather than writing empty tags.
	weak := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"concepts":[{"display_name":"Weak","score":0.1}]}]}`))
	}))
	t.Cleanup(weak.Close)
	withBase(t, &enrichOpenAlexBase, weak.URL)
	if tags, ok, _ := resolveSubjectsViaOpenAlex(context.Background(), testEnrichSession(http.DefaultClient), "10.1/x", ""); ok {
		t.Fatalf("tags = %v, want no proposal below the score threshold", tags)
	}
}

// The whole point of the finding: missing_tags had a nil RecommendedAction, so
// an untagged item was a dead-end report. Assert the plan an operator gets by
// piping that finding into the fixer.
func TestItemsEnrichMissingSubjectsPlansAutomaticConceptTags(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"KBARE","version":4,"data":{"key":"KBARE","itemType":"journalArticle","title":"Untagged","DOI":"10.1/bare","tags":[]}}`),
		json.RawMessage(`{"key":"KTAGGED","version":4,"data":{"key":"KTAGGED","itemType":"journalArticle","title":"Tagged","DOI":"10.1/tagged","tags":[{"tag":"mine"}]}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"concepts":[{"display_name":"Computer science","score":0.9}]}]}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichOpenAlexBase, srv.URL)

	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SetArgs([]string{"--missing-subjects"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("enrich --missing-subjects: %v; out=%s", err, out.String())
	}
	var env mutation.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	// Only the untagged item is a candidate: an item the operator already
	// tagged is not missing tags.
	if env.Plan.Summary.Planned != 1 || len(env.Plan.Operations) != 1 {
		t.Fatalf("plan = %+v ops=%+v, want one proposal for KBARE alone", env.Plan.Summary, env.Plan.Operations)
	}
	op := env.Plan.Operations[0]
	if op.Key != "KBARE" {
		t.Fatalf("planned key = %q, want KBARE", op.Key)
	}
	if len(op.Changes) != 1 {
		t.Fatalf("changes = %+v, want only the automatic tag addition that write-through can replay safely", op.Changes)
	}
	// A managed subject term must be automatic (type 1) so it stays
	// distinguishable from a tag the operator typed.
	if op.Changes[0].Field != "tags" || op.Changes[0].Add != "concept/Computer science" || op.Changes[0].TagType != 1 {
		t.Fatalf("change = %+v, want an automatic concept/ tag addition", op.Changes[0])
	}
}

// Applying a subject proposal must MERGE against the item's live tags. The
// Zotero tag array is replace-only, so a PATCH built from the local mirror
// would silently delete any tag added since the last sync.
func TestItemsEnrichMissingSubjectsApplyMergesLiveTags(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	// The mirror believes this item has no tags at all.
	item := json.RawMessage(`{"key":"KBARE","version":4,"data":{"key":"KBARE","itemType":"journalArticle","title":"Untagged","DOI":"10.1/bare","tags":[]}}`)
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{item}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	oa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"concepts":[{"display_name":"Computer science","score":0.9}]}]}`))
	}))
	t.Cleanup(oa.Close)
	withBase(t, &enrichOpenAlexBase, oa.URL)

	var patched map[string]any
	var patchPrecondition string
	zsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			// The live item carries a tag the mirror never saw.
			w.Header().Set("Last-Modified-Version", "11")
			_, _ = w.Write([]byte(`{"key":"KBARE","version":11,"data":{"key":"KBARE","itemType":"journalArticle","title":"Untagged","DOI":"10.1/bare","extra":"Citation Key: mine2020","tags":[{"tag":"typed-by-hand"}]}}`))
			return
		}
		if r.Method == http.MethodPatch {
			patchPrecondition = r.Header.Get("If-Unmodified-Since-Version")
			_ = json.NewDecoder(r.Body).Decode(&patched)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(zsrv.Close)
	t.Setenv("ZOTERO_BASE_URL", zsrv.URL)

	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, yes: true, maxChanges: -1})
	cmd.SetArgs([]string{"--missing-subjects", "--provenance", "extra"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("apply: %v; out=%s", err, out.String())
	}
	var env mutation.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	if env.Result == nil || env.Result.Summary.Applied != 1 {
		t.Fatalf("result = %+v, want one applied tag write", env.Result)
	}
	rawTags, ok := patched["tags"].([]any)
	if !ok {
		t.Fatalf("PATCH body = %+v, want a tags array", patched)
	}
	types := map[string]float64{}
	for _, raw := range rawTags {
		obj, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("tag entry = %#v, want an object", raw)
		}
		name, _ := obj["tag"].(string)
		typ, _ := obj["type"].(float64)
		types[name] = typ
	}
	if _, kept := types["typed-by-hand"]; !kept {
		t.Fatalf("PATCH tags = %v, want the live hand-typed tag preserved", types)
	}
	if got, present := types["concept/Computer science"]; !present || got != 1 {
		t.Fatalf("PATCH tags = %v, want the concept tag added with automatic type 1", types)
	}
	// The precondition must be the version the WRITE plane reported (11), not
	// the mirror's 4: enrich builds its client with newClient, so under
	// hybrid routing a plain GET would read the desktop plane while the PATCH
	// lands on the Web API, guarding a Web write with a local version.
	if patchPrecondition != "11" {
		t.Errorf("If-Unmodified-Since-Version = %q, want the write plane's 11", patchPrecondition)
	}
	// Tags and provenance go in ONE patch, so a partial apply cannot leave a
	// managed tag with no record of where it came from. Extra the operator
	// already had must survive.
	extra := fmt.Sprint(patched["extra"])
	if !strings.Contains(extra, "Citation Key: mine2020") {
		t.Errorf("PATCH extra = %q, want the pre-existing Extra preserved", extra)
	}
	if !strings.Contains(extra, "via OpenAlex") || !strings.Contains(extra, "concept/Computer science") {
		t.Errorf("PATCH extra = %q, want provenance naming OpenAlex and the term", extra)
	}
}

// Two planes, deliberately disagreeing. Under hybrid routing reads go to the
// Zotero desktop and writes to the Web API, and the two version spaces are
// independent. A tag write that read its current tags and version from the
// READ plane would guard a Web PATCH with a desktop version and merge against
// desktop tags. `items tags add` avoids this by holding a newWriteClient;
// enrich builds its client with newClient, so this path must pin the read.
func TestApplyEnrichSubjectTagsReadsFromTheWritePlane(t *testing.T) {
	readHits := 0
	readPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		readHits++
		w.Header().Set("Last-Modified-Version", "4")
		_, _ = w.Write([]byte(`{"key":"K1","version":4,"data":{"key":"K1","tags":[{"tag":"desktop-only"}]}}`))
	}))
	t.Cleanup(readPlane.Close)

	var precondition string
	var body map[string]any
	writePlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Last-Modified-Version", "77")
			_, _ = w.Write([]byte(`{"key":"K1","version":77,"data":{"key":"K1","extra":"Citation Key: web2020","tags":[{"tag":"web-only"}]}}`))
			return
		}
		precondition = r.Header.Get("If-Unmodified-Since-Version")
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(writePlane.Close)

	c := client.New(&config.Config{BaseURL: readPlane.URL}, time.Second, 0)
	c.NoCache = true
	c.WriteBaseURL = writePlane.URL

	p := enrichProposal{
		Key: "K1", Category: "missing_subjects", Action: enrichActionTag,
		Source: "OpenAlex", Tags: []string{"concept/Computer science"},
		extra: "stale mirror extra", provenanceExtra: true,
	}
	status, detail, err := applyEnrichSubjectTags(context.Background(), c, &p, &rootFlags{})
	if err != nil || status != "applied" {
		t.Fatalf("status=%q detail=%v err=%v, want applied", status, detail, err)
	}
	if readHits != 0 {
		t.Errorf("read plane received %d request(s); the tag read must be pinned to the write plane", readHits)
	}
	if precondition != "77" {
		t.Errorf("If-Unmodified-Since-Version = %q, want the write plane's 77", precondition)
	}
	tags, _ := body["tags"].([]any)
	names := map[string]bool{}
	for _, raw := range tags {
		if obj, ok := raw.(map[string]any); ok {
			name, _ := obj["tag"].(string)
			names[name] = true
		}
	}
	if !names["web-only"] || names["desktop-only"] {
		t.Errorf("merged tags = %v, want the write plane's tags merged, not the read plane's", names)
	}
	// Extra is a wholesale replace, so it must be appended to the LIVE value,
	// not the mirror's copy.
	if extra := fmt.Sprint(body["extra"]); !strings.Contains(extra, "Citation Key: web2020") || strings.Contains(extra, "stale mirror extra") {
		t.Errorf("extra = %q, want the write plane's Extra preserved and the mirror's discarded", extra)
	}
}

// The tags and Extra in the PATCH are derived from one write-plane read, so the
// precondition must be that read's version. If another Zotero client adds a tag
// or edits Extra after the read, the write has to conflict: pairing the newer
// version with the older payload would pass the guard and delete both edits.
func TestApplyEnrichSubjectTagsConflictsOnEditAfterRead(t *testing.T) {
	version := 10
	tags := `[{"tag":"A"}]`
	extra := "Citation Key: web2020"
	var gets, patches int
	var stored map[string]any
	writePlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			gets++
			w.Header().Set("Last-Modified-Version", strconv.Itoa(version))
			fmt.Fprintf(w, `{"key":"K1","version":%d,"data":{"key":"K1","extra":%q,"tags":%s}}`, version, extra, tags)
			// Another client adds tag B and edits Extra right after this read.
			version++
			tags = `[{"tag":"A"},{"tag":"B"}]`
			extra += "\nNote from desktop"
		case http.MethodPatch:
			patches++
			if r.Header.Get("If-Unmodified-Since-Version") != strconv.Itoa(version) {
				http.Error(w, "precondition failed", http.StatusPreconditionFailed)
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&stored)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(writePlane.Close)

	c := client.New(&config.Config{BaseURL: writePlane.URL}, time.Second, 0)
	c.NoCache = true
	c.WriteBaseURL = writePlane.URL

	p := enrichProposal{
		Key: "K1", Category: "missing_subjects", Action: enrichActionTag,
		Source: "OpenAlex", Tags: []string{"concept/Computer science"},
	}
	status, detail, err := applyEnrichSubjectTags(context.Background(), c, &p, &rootFlags{})
	if status != "conflict" || err == nil {
		t.Fatalf("status=%q detail=%v err=%v, want conflict", status, detail, err)
	}
	if gets != 1 || patches != 1 {
		t.Errorf("write plane saw %d GET and %d PATCH, want 1 and 1: the guard must be the version the payload was read at", gets, patches)
	}
	if stored != nil {
		t.Errorf("write plane stored %v, want the stale payload rejected", stored)
	}
}

// --collection is the older spelling of --scope collection:KEY. A queue that
// ignored it would write provider tags onto items outside the collection the
// operator named, which is the worst failure mode this command has.
func TestMissingTagsQueueHonorsCollectionScope(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	items := []json.RawMessage{
		json.RawMessage(`{"key":"KINAAAAA","version":1,"data":{"key":"KINAAAAA","itemType":"journalArticle","title":"In scope","tags":[],"collections":["CXXXXXXX"],"dateAdded":"2026-01-01T00:00:00Z"}}`),
		json.RawMessage(`{"key":"KOUT","version":1,"data":{"key":"KOUT","itemType":"journalArticle","title":"Out of scope","tags":[],"collections":["COLY"],"dateAdded":"2026-01-02T00:00:00Z"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	q := localQueryStore{db}

	// The library-wide report keeps both: audit and health are unscoped.
	all, err := queryMissingTagsItems(context.Background(), q, 0)
	if err != nil {
		t.Fatalf("queryMissingTagsItems: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("unscoped queue = %+v, want both untagged items", all)
	}

	// The enrich queue, which WRITES, must respect the collection.
	scoped, err := enrichWorkQueue(context.Background(), q, "missing_subjects", 0, "CXXXXXXX")
	if err != nil {
		t.Fatalf("enrichWorkQueue: %v", err)
	}
	if len(scoped) != 1 || sqlStringValue(scoped[0]["key"]) != "KINAAAAA" {
		t.Fatalf("collection-scoped queue = %+v, want only KINAAAAA", scoped)
	}
}

// The repair queue re-selects the same parent on every run, so without a
// reconcile the second run stacks another copy of the same link on the item.
func TestItemsEnrichRepairPDFIsIdempotent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"KPDFAAAA","version":4,"data":{"key":"KPDFAAAA","itemType":"journalArticle","title":"Broken","DOI":"10.1/pdf"}}`),
		json.RawMessage(`{"key":"ATBROKE","version":4,"data":{"key":"ATBROKE","itemType":"attachment","parentItem":"KPDFAAAA","contentType":"application/pdf","linkMode":"imported_file","filename":"gone.pdf"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	const oaURL = "https://example.org/oa.pdf"
	upw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"best_oa_location":{"url":"` + oaURL + `"}}`))
	}))
	t.Cleanup(upw.Close)
	withBase(t, &enrichUnpaywallBase, upw.URL)

	// The library starts with the broken child only, and gains the repaired
	// link once. The second run must see it and stop.
	children := []string{`{"key":"ATBROKE","data":{"itemType":"attachment","linkMode":"imported_file","filename":"gone.pdf"}}`}
	posts := 0
	zsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/items/KPDFAAAA" {
			_, _ = w.Write([]byte(`{"key":"KPDFAAAA","version":4,"data":{"key":"KPDFAAAA","itemType":"journalArticle","DOI":"10.1/pdf"}}`))
			return
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/children") {
			_, _ = w.Write([]byte("[" + strings.Join(children, ",") + "]"))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/items" {
			posts++
			children = append(children, `{"key":"ATFIXED","data":{"itemType":"attachment","linkMode":"linked_url","url":"`+oaURL+`"}}`)
			_, _ = w.Write([]byte(`{"success":{"0":"ATFIXED"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(zsrv.Close)
	t.Setenv("ZOTERO_BASE_URL", zsrv.URL)

	run := func() mutation.Envelope {
		t.Helper()
		cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, yes: true, maxChanges: -1})
		cmd.SetArgs([]string{"--repair-pdf", "--keys", "KPDFAAAA", "--email", "me@example.com"})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("repair: %v; out=%s", err, out.String())
		}
		var env mutation.Envelope
		if err := json.Unmarshal(out.Bytes(), &env); err != nil {
			t.Fatalf("decode envelope: %v", err)
		}
		return env
	}

	if env := run(); env.Result == nil || env.Result.Summary.Applied != 1 {
		t.Fatalf("first run result = %+v, want one applied attachment", env.Result)
	}
	second := run()
	if second.Result == nil || second.Result.Summary.NoOp != 1 {
		t.Fatalf("second run result = %+v, want a no-op: the repair already exists", second.Result)
	}
	if posts != 1 {
		t.Fatalf("POST /items count = %d, want 1: a repeated repair must not stack duplicate links", posts)
	}
}

func TestItemsEnrichLinkedFileApplyDownloadsAndPostsAttachment(t *testing.T) {
	withPDFSafety(t, nil)
	seedEnrichPDFStore(t)
	pdfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("%PDF-1.7\nbody"))
	}))
	t.Cleanup(pdfSrv.Close)
	upw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"best_oa_location":{"url_for_pdf":"` + pdfSrv.URL + `/paper.pdf"}}`))
	}))
	t.Cleanup(upw.Close)
	withBase(t, &enrichUnpaywallBase, upw.URL)

	var gotBody []map[string]any
	zsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/items/KPDFAAAA" {
			_, _ = w.Write([]byte(`{"key":"KPDFAAAA","version":4,"data":{"key":"KPDFAAAA","itemType":"journalArticle","DOI":"10.1/pdf"}}`))
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/items/KPDFAAAA/children" {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/items" {
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			_, _ = w.Write([]byte(`{"success":{"0":"ATTACH1"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(zsrv.Close)
	t.Setenv("ZOTERO_BASE_URL", zsrv.URL)

	destDir := filepath.Join(t.TempDir(), "pdfs")
	flags := &rootFlags{asJSON: true, yes: true, maxChanges: -1}
	cmd := newItemsEnrichCmd(flags)
	cmd.SetArgs([]string{"--missing-pdf", "--email", "me@example.com", "--attach-mode", "linked-file", "--pdf-dir", destDir})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("enrich linked-file apply: %v; out=%s", err, out.String())
	}

	wantPath := filepath.Join(destDir, "KPDFAAAA.pdf")
	gotPDF, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("read linked PDF: %v", err)
	}
	if string(gotPDF) != "%PDF-1.7\nbody" {
		t.Fatalf("downloaded PDF = %q", gotPDF)
	}
	if len(gotBody) != 1 {
		t.Fatalf("attachment POST body = %+v, want one item", gotBody)
	}
	att := gotBody[0]
	if att["linkMode"] != "linked_file" || att["parentItem"] != "KPDFAAAA" || att["path"] != wantPath || att["contentType"] != "application/pdf" {
		t.Fatalf("attachment = %+v, want linked_file child pointing at downloaded path", att)
	}
}

func TestItemsEnrichApplyViaAPI(t *testing.T) {
	crsrv := crossRefSearchServer(t, "Attention Is All You Need", "10.1/attention")
	withBase(t, &enrichCrossRefBase, crsrv.URL)
	_ = seedEnrichStore(t) // sets HOME + ZOTERO_CONFIG to the seeded store

	var gotBody map[string]any
	var gotHeader string
	zsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch && r.URL.Path == "/items/K1" {
			gotHeader = r.Header.Get("If-Unmodified-Since-Version")
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/items/K1" {
			w.Header().Set("Last-Modified-Version", "42")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"key":"K1","version":42,"data":{"key":"K1","title":"Attention Is All You Need"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	defer zsrv.Close()
	t.Setenv("ZOTERO_BASE_URL", zsrv.URL)

	flags := &rootFlags{asJSON: true, yes: true, maxChanges: -1} // apply mode
	cmd := newItemsEnrichCmd(flags)
	cmd.SetArgs([]string{"--missing-doi", "--no-openalex", "--no-semantic-scholar"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("enrich apply: %v", err)
	}

	if gotBody == nil {
		t.Fatal("Zotero server never received the PATCH")
	}
	if gotBody["DOI"] != "10.1/attention" {
		t.Errorf("patched DOI = %v, want 10.1/attention", gotBody["DOI"])
	}
	if gotHeader != "42" {
		t.Errorf("If-Unmodified-Since-Version = %q, want %q", gotHeader, "42")
	}
	if _, ok := gotBody["version"]; ok {
		t.Errorf("PATCH body must not contain version key; gotBody=%v", gotBody)
	}

	var env mutation.Envelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if !env.OK || env.Mode != "apply" || env.Result == nil {
		t.Fatalf("expected successful apply envelope, got %+v", env)
	}
	if env.Result.Summary.Applied != 1 || len(env.Result.Items) != 1 || env.Result.Items[0].Status != "applied" {
		t.Errorf("expected one applied result, got %+v", env.Result)
	}
}

func captureItemsEnrichApplyPatch(t *testing.T, localExtra, liveExtra string) (map[string]any, string) {
	t.Helper()
	crsrv := crossRefSearchServer(t, "Attention Is All You Need", "10.1/attention")
	withBase(t, &enrichCrossRefBase, crsrv.URL)
	_ = seedEnrichStore(t, localExtra)

	var gotBody map[string]any
	var gotHeader string
	zsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch && r.URL.Path == "/items/K1" {
			gotHeader = r.Header.Get("If-Unmodified-Since-Version")
			_ = json.NewDecoder(r.Body).Decode(&gotBody)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/items/K1" {
			w.Header().Set("Last-Modified-Version", "42")
			w.Header().Set("Content-Type", "application/json")
			data := map[string]any{"key": "K1", "title": "Attention Is All You Need"}
			if liveExtra != "" {
				data["extra"] = liveExtra
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"key": "K1", "version": 42, "data": data})
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(zsrv.Close)
	t.Setenv("ZOTERO_BASE_URL", zsrv.URL)

	flags := &rootFlags{asJSON: true, yes: true, maxChanges: -1}
	cmd := newItemsEnrichCmd(flags)
	cmd.SetArgs([]string{"--missing-doi", "--no-openalex", "--no-semantic-scholar", "--provenance", "extra"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("enrich apply: %v", err)
	}
	if gotBody == nil {
		t.Fatal("Zotero server never received the PATCH")
	}
	return gotBody, gotHeader
}

func TestItemsEnrichApplyPreservesWritePlaneExtra(t *testing.T) {
	localExtra := "stale mirror note"
	liveExtra := "Citation Key: smith2020\nlive user note"
	gotBody, gotHeader := captureItemsEnrichApplyPatch(t, localExtra, liveExtra)
	if gotHeader != "42" {
		t.Fatalf("If-Unmodified-Since-Version = %q, want the write plane's 42", gotHeader)
	}
	if _, ok := gotBody["version"]; ok {
		t.Fatalf("PATCH body must not contain version key; gotBody=%v", gotBody)
	}

	want := liveExtra + "\n" + enrichProvenanceLine(&enrichProposal{Category: "missing_doi", Source: "CrossRef"})
	if gotBody["extra"] != want {
		t.Fatalf("patched extra = %q, want %q", gotBody["extra"], want)
	}
	if strings.Contains(fmt.Sprint(gotBody["extra"]), localExtra) {
		t.Fatalf("patched extra = %q, must not use stale mirror content", gotBody["extra"])
	}
}

func TestItemsEnrichWriteThroughDoesNotReplayMirrorExtra(t *testing.T) {
	localExtra := "stale mirror note"
	liveExtra := "Citation Key: smith2020\nlive user note"
	crsrv := crossRefSearchServer(t, "Attention Is All You Need", "10.1/attention")
	withBase(t, &enrichCrossRefBase, crsrv.URL)
	db := seedEnrichStore(t, localExtra)

	var patchedExtra string
	zsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/items/K1":
			w.Header().Set("Last-Modified-Version", "42")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key":     "K1",
				"version": 42,
				"data": map[string]any{
					"key":   "K1",
					"title": "Attention Is All You Need",
					"extra": liveExtra,
				},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/items/K1":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode PATCH body: %v", err)
			}
			patchedExtra = fmt.Sprint(body["extra"])
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(zsrv.Close)
	t.Setenv("ZOTERO_BASE_URL", zsrv.URL)

	oldMirror := mirrorWriteThrough
	mirrorWriteThrough = applyMirrorWriteThrough
	t.Cleanup(func() { mirrorWriteThrough = oldMirror })

	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, yes: true, maxChanges: -1})
	cmd.SetArgs([]string{"--missing-doi", "--no-openalex", "--no-semantic-scholar", "--provenance", "extra"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("enrich apply: %v", err)
	}

	wantPatchedExtra := liveExtra + "\n" + enrichProvenanceLine(&enrichProposal{Category: "missing_doi", Source: "CrossRef"})
	if patchedExtra != wantPatchedExtra {
		t.Fatalf("patched extra = %q, want the live write-plane value %q", patchedExtra, wantPatchedExtra)
	}

	rows, err := db.QueryRaw("SELECT json_extract(data,'$.data.DOI') AS doi, json_extract(data,'$.data.extra') AS extra FROM resources WHERE resource_type='items' AND id='K1'")
	if err != nil || len(rows) != 1 {
		t.Fatalf("read mirror row: rows=%v err=%v", rows, err)
	}
	if got := sqlStringValue(rows[0]["doi"]); got != "10.1/attention" {
		t.Fatalf("mirror DOI = %q, want the applied DOI", got)
	}
	if got := sqlStringValue(rows[0]["extra"]); got != localExtra {
		t.Fatalf("mirror Extra = %q, want unchanged mirror value %q until sync supplies the authoritative value", got, localExtra)
	}

	pending, err := db.PendingWrites("items")
	if err != nil {
		t.Fatalf("read pending writes: %v", err)
	}
	mark, ok := pending["K1"]
	if !ok {
		t.Fatal("pending write for K1 was not recorded")
	}
	var changes []mutation.Change
	if err := json.Unmarshal(mark.Changes, &changes); err != nil {
		t.Fatalf("decode pending changes: %v", err)
	}
	foundDOI := false
	for _, change := range changes {
		if change.Field == "extra" {
			t.Fatalf("pending changes replay mirror-derived Extra: %+v", changes)
		}
		if change.Field == "DOI" && change.Add == "10.1/attention" {
			foundDOI = true
		}
	}
	if !foundDOI {
		t.Fatalf("pending changes = %+v, want the applied DOI change", changes)
	}
}

func TestItemsEnrichApplyEmptyExtraWritesOnlyProvenance(t *testing.T) {
	gotBody, gotHeader := captureItemsEnrichApplyPatch(t, "", "")
	if gotHeader != "42" {
		t.Fatalf("If-Unmodified-Since-Version = %q, want %q", gotHeader, "42")
	}
	if _, ok := gotBody["version"]; ok {
		t.Fatalf("PATCH body must not contain version key; gotBody=%v", gotBody)
	}

	want := enrichProvenanceLine(&enrichProposal{Category: "missing_doi", Source: "CrossRef"})
	if gotBody["extra"] != want {
		t.Fatalf("patched extra = %q, want %q", gotBody["extra"], want)
	}
}

func TestAppendEnrichProvenanceSameDayIdempotent(t *testing.T) {
	p := enrichProposal{Category: "missing_doi", Source: "CrossRef"}
	existing := "Citation Key: smith2020\n" + enrichProvenanceLine(&p)
	p.extra = existing

	got, _ := enrichProvenanceExtra(&p)
	if got != existing {
		t.Fatalf("enrichProvenanceExtra duplicated same-day provenance: got %q, want %q", got, existing)
	}
	if strings.Count(got, enrichProvenanceLine(&p)) != 1 {
		t.Fatalf("provenance count = %d, want 1 in %q", strings.Count(got, enrichProvenanceLine(&p)), got)
	}
}

func openAlexWorkServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestReconstructAbstract(t *testing.T) {
	if got := reconstructAbstract(map[string][]int{"Hello": {0}, "world": {1}, "again": {2}}); got != "Hello world again" {
		t.Errorf("got %q, want 'Hello world again'", got)
	}
	// A word repeated at multiple positions.
	if got := reconstructAbstract(map[string][]int{"the": {0, 2}, "cat": {1}, "sat": {3}}); got != "the cat the sat" {
		t.Errorf("got %q, want 'the cat the sat'", got)
	}
	if reconstructAbstract(nil) != "" {
		t.Error("nil index should reconstruct to empty")
	}
}

func TestReconstructAbstractRejectsHugePosition(t *testing.T) {
	if got := reconstructAbstract(map[string][]int{"x": {2_000_000_000}}); got != "" {
		t.Fatalf("got %q, want empty abstract", got)
	}
}

func TestReconstructAbstractIgnoresNegativePositions(t *testing.T) {
	if got := reconstructAbstract(map[string][]int{"drop": {-1}, "Hello": {0}, "world": {1}}); got != "Hello world" {
		t.Fatalf("got %q, want 'Hello world'", got)
	}
}

func TestReconstructAbstractRejectsTooManyPositions(t *testing.T) {
	positions := make([]int, maxOpenAlexAbstractPairs+1)
	if got := reconstructAbstract(map[string][]int{"x": positions}); got != "" {
		t.Fatalf("got %q, want empty abstract", got)
	}
}

func TestEnrichAbstractRejectsContradictoryDOI(t *testing.T) {
	srv := openAlexWorkServer(t, `{"message":{"DOI":"10.1/other","abstract":"Wrong"},"results":[{"doi":"10.1/other","abstract_inverted_index":{"Wrong":[0]}}]}`)
	withBase(t, &enrichCrossRefBase, srv.URL)
	withBase(t, &enrichOpenAlexBase, srv.URL)
	s := testEnrichSession(srv.Client())
	// The outcome report names the provider from the typed error.
	var lookup *enrichLookupError
	if text, found, err := resolveAbstractViaCrossRef(t.Context(), s, "10.1/x"); !errors.As(err, &lookup) || lookup.Provider != "CrossRef" || found || text != "" {
		t.Errorf("CrossRef mismatch: text=%q found=%v err=%v", text, found, err)
	}
	lookup = nil
	if text, found, err := resolveAbstractViaOpenAlex(t.Context(), s, "10.1/x", ""); !errors.As(err, &lookup) || lookup.Provider != "OpenAlex" || found || text != "" {
		t.Errorf("OpenAlex mismatch: text=%q found=%v err=%v", text, found, err)
	}
}

func TestEnrichOpenAlexSelectsMatchingDOI(t *testing.T) {
	srv := openAlexWorkServer(t, `{"results":[{"doi":"10.1/other","abstract_inverted_index":{"Wrong":[0]}},{"doi":"https://doi.org/10.1/X","abstract_inverted_index":{"Right":[0]}}]}`)
	withBase(t, &enrichOpenAlexBase, srv.URL)
	text, found, err := resolveAbstractViaOpenAlex(t.Context(), testEnrichSession(srv.Client()), "10.1/x", "")
	if err != nil || !found || text != "Right" {
		t.Fatalf("text=%q found=%v err=%v", text, found, err)
	}
}

func TestResolveAbstractViaOpenAlex(t *testing.T) {
	srv := openAlexWorkServer(t, `{"results":[{"doi":"https://doi.org/10.1/x","title":"T","abstract_inverted_index":{"We":[0],"propose":[1],"Transformer":[2]}}]}`)
	withBase(t, &enrichOpenAlexBase, srv.URL)
	abstract, ok, _ := resolveAbstractViaOpenAlex(context.Background(), testEnrichSession(http.DefaultClient), "10.1/x", "")
	if !ok || abstract != "We propose Transformer" {
		t.Errorf("abstract = %q ok=%v, want 'We propose Transformer'", abstract, ok)
	}
}

func TestResolveDOIViaOpenAlex(t *testing.T) {
	srv := openAlexWorkServer(t, `{"results":[{"doi":"https://doi.org/10.9/match","title":"Attention Is All You Need"}]}`)
	withBase(t, &enrichOpenAlexBase, srv.URL)
	data := map[string]any{"title": "attention is all you need"}
	m, _ := resolveDOIViaOpenAlex(context.Background(), testEnrichSession(http.DefaultClient), data, "")
	doi, ok := m.DOI, m.DOI != ""
	if !ok || doi != "10.9/match" {
		t.Errorf("doi = %q ok=%v, want 10.9/match", doi, ok)
	}
}

// TestEnrichOpenAlexAbstractFallback: CrossRef has no abstract, so the resolver
// falls back to OpenAlex and records the provider in Source; with the fallback
// disabled it skips.
func TestEnrichOpenAlexAbstractFallback(t *testing.T) {
	cr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{}}`))
	}))
	t.Cleanup(cr.Close)
	withBase(t, &enrichCrossRefBase, cr.URL)
	oa := openAlexWorkServer(t, `{"results":[{"doi":"10.1/x","abstract_inverted_index":{"From":[0],"OpenAlex":[1]}}]}`)
	withBase(t, &enrichOpenAlexBase, oa.URL)

	data := map[string]any{"title": "T", "DOI": "10.1/x"}
	prop, reason, _ := resolveEnrichment(context.Background(), testEnrichSession(http.DefaultClient), "missing_abstract", "K1", float64(1), data, "", true, false, "linked-url", "")
	if reason.Reason != "" {
		t.Fatalf("unexpected skip: %s", reason.Reason)
	}
	if prop.Source != "OpenAlex" {
		t.Errorf("source = %q, want OpenAlex", prop.Source)
	}
	if prop.Fields["abstractNote"] != "From OpenAlex" {
		t.Errorf("abstract = %v, want 'From OpenAlex'", prop.Fields["abstractNote"])
	}

	if _, reason, _ := resolveEnrichment(context.Background(), testEnrichSession(http.DefaultClient), "missing_abstract", "K1", float64(1), data, "", false, false, "linked-url", ""); reason.Reason == "" {
		t.Error("expected a skip when the OpenAlex fallback is disabled")
	}
}

// --validate is read-only and reports CrossRef discrepancies for DOI-bearing local items.
func TestItemsEnrichValidateReportsCrossRefTitleDiscrepancy(t *testing.T) {
	cr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"title":["Provider Title"],"DOI":"10.1/validate","published":{"date-parts":[[2024]]}}}`))
	}))
	t.Cleanup(cr.Close)
	withBase(t, &enrichCrossRefBase, cr.URL)
	oc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"doi":"10.1/validate"}]`))
	}))
	t.Cleanup(oc.Close)
	withBase(t, &enrichOpenCitationsBase, oc.URL)

	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "validate.toml"))
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"KVAL","version":1,"data":{"key":"KVAL","itemType":"journalArticle","title":"Stored Title","date":"2024","DOI":"10.1/validate"}}`),
		json.RawMessage(`{"key":"KNODOI","version":1,"data":{"key":"KNODOI","itemType":"journalArticle","title":"No DOI"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_ = db.Close()

	flags := &rootFlags{asJSON: true, maxChanges: -1}
	cmd := newItemsEnrichCmd(flags)
	cmd.SetArgs([]string{"--validate"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("validate: %v", err)
	}

	var report enrichValidationReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	if report.Validated != 1 {
		t.Fatalf("validated = %d, want 1", report.Validated)
	}
	if len(report.Findings) != 1 {
		t.Fatalf("findings = %+v, want one title discrepancy", report.Findings)
	}
	got := report.Findings[0]
	if got.ItemKey != "KVAL" || got.Evidence["field"] != "title" || got.Evidence["stored"] != "Stored Title" || got.Evidence["provider"] != "Provider Title" || got.Source.Kind != "crossref" {
		t.Errorf("finding = %+v, want CrossRef title mismatch", got)
	}
	if len(report.UnverifiedDOIs) != 0 {
		t.Errorf("unverified DOIs = %+v, want none", report.UnverifiedDOIs)
	}
}

func TestApplyEnrichProposal_PatchFailsClosedOnZeroWriteVersion(t *testing.T) {
	f := &fakeMutator{writeVersion: 0}
	p := enrichProposal{
		Key: "ABC", Category: "missing_doi", Action: enrichActionPatch,
		Source: "CrossRef", Fields: map[string]any{"DOI": "10.1/x"}, version: float64(7),
	}
	status, _, err := applyEnrichProposalWithContext(context.Background(), enrichPDFDownloaderFactory(http.DefaultClient), f, &p, &rootFlags{})
	if err == nil || status != "failed" {
		t.Fatalf("apply = status %q err %v, want failed when write-plane version is 0", status, err)
	}
	if f.patchPath != "" {
		t.Errorf("patch path = %q, want no PATCH dispatched on zero-version precondition", f.patchPath)
	}
}

func TestNormalizeTitleForMatch_UnicodeAware(t *testing.T) {
	// Non-Latin titles must normalize to non-empty, distinct content.
	a := normalizeTitleForMatch("机器学习导论")
	b := normalizeTitleForMatch("量子物理基础")
	if a == "" {
		t.Fatal("Chinese title normalized to empty, want meaningful content")
	}
	if a == b {
		t.Fatalf("distinct Chinese titles both normalized to %q", a)
	}
	if got := normalizeTitleForMatch("机器学习导论"); got != a {
		t.Errorf("identical Chinese title normalized to %q, want %q", got, a)
	}
	// Punctuation-only titles must normalize to empty so the empty guard fires.
	if got := normalizeTitleForMatch("...!!!"); got != "" {
		t.Errorf("punctuation-only title normalized to %q, want empty", got)
	}
}

func testResolveDOIViaWithServer(t *testing.T, base *string, body, title string, resolve func(context.Context, *http.Client, map[string]any) (string, bool), wantDOI string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	withBase(t, base, srv.URL)
	data := map[string]any{"title": title}
	doi, ok := resolve(context.Background(), http.DefaultClient, data)
	if wantDOI == "" {
		if ok {
			t.Fatal("expected no DOI match")
		}
		return
	}
	if !ok || doi != wantDOI {
		t.Fatalf("doi = %q ok=%v, want %q", doi, ok, wantDOI)
	}
}

func TestResolveDOIVia_NonLatinMismatchReturnsNoMatch(t *testing.T) {
	type resolveFn func(context.Context, *http.Client, map[string]any) (string, bool)
	tests := []struct {
		name    string
		base    *string
		body    string
		resolve resolveFn
	}{
		{
			name: "crossref", base: &enrichCrossRefBase,
			body: `{"message":{"items":[{"title":["量子物理基础"],"DOI":"10.9/wrong"}]}}`,
			resolve: func(ctx context.Context, c *http.Client, data map[string]any) (string, bool) {
				m, _ := resolveDOIViaCrossRef(ctx, testEnrichSession(c), data)
				ok := m.DOI != ""
				return "", ok
			},
		},
		{
			name: "semantic_scholar", base: &enrichSemanticScholarBase,
			body: `{"data":[{"title":"量子物理基础","externalIds":{"DOI":"10.9/wrong"}}]}`,
			resolve: func(ctx context.Context, c *http.Client, data map[string]any) (string, bool) {
				m, _ := resolveDOIViaSemanticScholar(ctx, testEnrichSession(c), data)
				ok := m.DOI != ""
				return "", ok
			},
		},
		{
			name: "openalex", base: &enrichOpenAlexBase,
			body: `{"results":[{"doi":"https://doi.org/10.9/wrong","title":"量子物理基础"}]}`,
			resolve: func(ctx context.Context, c *http.Client, data map[string]any) (string, bool) {
				m, _ := resolveDOIViaOpenAlex(ctx, testEnrichSession(c), data, "")
				ok := m.DOI != ""
				return "", ok
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testResolveDOIViaWithServer(t, tt.base, tt.body, "机器学习导论", tt.resolve, "")
		})
	}
}

func TestResolveDOIVia_NonLatinIdenticalMatches(t *testing.T) {
	type resolveFn func(context.Context, *http.Client, map[string]any) (string, bool)
	tests := []struct {
		name    string
		base    *string
		body    string
		wantDOI string
		resolve resolveFn
	}{
		{
			name: "crossref", base: &enrichCrossRefBase, wantDOI: "10.9/match",
			body: `{"message":{"items":[{"title":["机器学习导论"],"DOI":"10.9/match"}]}}`,
			resolve: func(ctx context.Context, c *http.Client, data map[string]any) (string, bool) {
				m, _ := resolveDOIViaCrossRef(ctx, testEnrichSession(c), data)
				doi, ok := m.DOI, m.DOI != ""
				return doi, ok
			},
		},
		{
			name: "semantic_scholar", base: &enrichSemanticScholarBase, wantDOI: "10.9/ssmatch",
			body: `{"data":[{"title":"机器学习导论","externalIds":{"DOI":"10.9/ssmatch"}}]}`,
			resolve: func(ctx context.Context, c *http.Client, data map[string]any) (string, bool) {
				m, _ := resolveDOIViaSemanticScholar(ctx, testEnrichSession(c), data)
				doi, ok := m.DOI, m.DOI != ""
				return doi, ok
			},
		},
		{
			name: "openalex", base: &enrichOpenAlexBase, wantDOI: "10.9/oamatch",
			body: `{"results":[{"doi":"https://doi.org/10.9/oamatch","title":"机器学习导论"}]}`,
			resolve: func(ctx context.Context, c *http.Client, data map[string]any) (string, bool) {
				m, _ := resolveDOIViaOpenAlex(ctx, testEnrichSession(c), data, "")
				doi, ok := m.DOI, m.DOI != ""
				return doi, ok
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testResolveDOIViaWithServer(t, tt.base, tt.body, "机器学习导论", tt.resolve, tt.wantDOI)
		})
	}
}

func TestResolveDOIVia_PunctuationOnlyLocalTitleReturnsNoMatch(t *testing.T) {
	type resolveFn func(context.Context, *http.Client, map[string]any) (string, bool)
	tests := []struct {
		name    string
		base    *string
		body    string
		resolve resolveFn
	}{
		{
			name: "crossref", base: &enrichCrossRefBase,
			body: `{"message":{"items":[{"title":["!!!"],"DOI":"10.9/wrong"}]}}`,
			resolve: func(ctx context.Context, c *http.Client, data map[string]any) (string, bool) {
				m, _ := resolveDOIViaCrossRef(ctx, testEnrichSession(c), data)
				ok := m.DOI != ""
				return "", ok
			},
		},
		{
			name: "semantic_scholar", base: &enrichSemanticScholarBase,
			body: `{"data":[{"title":"...!!!","externalIds":{"DOI":"10.9/wrong"}}]}`,
			resolve: func(ctx context.Context, c *http.Client, data map[string]any) (string, bool) {
				m, _ := resolveDOIViaSemanticScholar(ctx, testEnrichSession(c), data)
				ok := m.DOI != ""
				return "", ok
			},
		},
		{
			name: "openalex", base: &enrichOpenAlexBase,
			body: `{"results":[{"doi":"https://doi.org/10.9/wrong","title":"...!!!"}]}`,
			resolve: func(ctx context.Context, c *http.Client, data map[string]any) (string, bool) {
				m, _ := resolveDOIViaOpenAlex(ctx, testEnrichSession(c), data, "")
				ok := m.DOI != ""
				return "", ok
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testResolveDOIViaWithServer(t, tt.base, tt.body, "...!!!", tt.resolve, "")
		})
	}
}

// enrichScopeParityItems seeds one collection whose members exercise a
// different arm of every work queue, plus rows that must stay out of all of
// them: NOTEP and ATTP carry the collection but are not top-level items, and
// OUTP is a perfect candidate that simply is not in the collection.
func enrichScopeParityItems() []json.RawMessage {
	return []json.RawMessage{
		json.RawMessage(`{"key":"PA","version":1,"data":{"key":"PA","itemType":"journalArticle","title":"Alpha","dateAdded":"2020-01-01T00:00:00Z","collections":["CPPPPPPP"]}}`),
		json.RawMessage(`{"key":"PB","version":1,"data":{"key":"PB","itemType":"journalArticle","title":"Beta","DOI":"10.1/b","dateAdded":"2020-01-02T00:00:00Z","collections":["CPPPPPPP"],"creators":[{"lastName":"Doe","creatorType":"author"}],"date":"2020","publicationTitle":"J"}}`),
		json.RawMessage(`{"key":"NOTEP","version":1,"data":{"key":"NOTEP","itemType":"note","note":"standalone","dateAdded":"2020-01-03T00:00:00Z","collections":["CPPPPPPP"]}}`),
		json.RawMessage(`{"key":"ATTP","version":1,"data":{"key":"ATTP","itemType":"attachment","linkMode":"linked_url","url":"http://x","dateAdded":"2020-01-04T00:00:00Z","collections":["CPPPPPPP"]}}`),
		json.RawMessage(`{"key":"OUTP","version":1,"data":{"key":"OUTP","itemType":"journalArticle","title":"Gamma","dateAdded":"2030-01-01T00:00:00Z"}}`),
	}
}

func enrichQueueKeys(t *testing.T, rows []map[string]any) map[string]bool {
	t.Helper()
	keys := make(map[string]bool, len(rows))
	for _, row := range rows {
		keys[sqlStringValue(row["key"])] = true
	}
	return keys
}

// A cohort is a filter over the work queue, never a second definition of
// "missing". Every category must therefore select the same keys whether the
// collection arrives as the bespoke --collection predicate or as a resolved
// --scope key set. missing_abstract is the arm that used to disagree: the keyed
// chunk query omitted libraryTopLevelItemsPredicate, so a standalone note named
// in the key set joined the queue and enrichment proposed an abstract for it.
func TestEnrichWorkQueueScopeMatchesCollectionFlag(t *testing.T) {
	db := seedEnrichWorkQueueStore(t, enrichScopeParityItems())

	scope, err := resolveScope(db, scopeSpec{Type: "collection", Value: "CPPPPPPP"})
	if err != nil {
		t.Fatalf("resolveScope: %v", err)
	}
	keyFilter := make(map[string]bool, len(scope.Keys))
	for _, key := range scope.Keys {
		keyFilter[key] = true
	}
	if len(keyFilter) == 0 {
		t.Fatal("collection scope resolved no keys; the seed is wrong")
	}

	matched := 0
	for _, category := range []string{"missing_doi", "missing_abstract", "missing_pdf", "missing_citation"} {
		viaFlag, err := enrichWorkQueue(context.Background(), db, category, 0, "CPPPPPPP")
		if err != nil {
			t.Fatalf("%s via --collection: %v", category, err)
		}
		viaScope, err := enrichWorkQueueForKeys(context.Background(), db, category, 0, "", keyFilter)
		if err != nil {
			t.Fatalf("%s via --scope: %v", category, err)
		}
		flagKeys, scopeKeys := enrichQueueKeys(t, viaFlag), enrichQueueKeys(t, viaScope)
		if !reflect.DeepEqual(flagKeys, scopeKeys) {
			t.Errorf("%s: --collection selected %v, --scope selected %v", category, flagKeys, scopeKeys)
		}
		if flagKeys["NOTEP"] || flagKeys["ATTP"] || scopeKeys["NOTEP"] || scopeKeys["ATTP"] {
			t.Errorf("%s admitted a non-top-level row: --collection %v, --scope %v", category, flagKeys, scopeKeys)
		}
		if scopeKeys["OUTP"] {
			t.Errorf("%s leaked the out-of-cohort item: %v", category, scopeKeys)
		}
		if len(flagKeys) > 0 {
			matched++
		}
	}
	if matched == 0 {
		t.Fatal("every category selected nothing; the parity assertions proved nothing")
	}
}

// The acceptance case at the command boundary: --scope collection:KEY must
// target the same items as --collection KEY, asserted as set equality against
// the cohort rather than as a non-empty result.
func TestItemsEnrichScopeCollectionTargetsSameKeysAsCollectionFlag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"items":[` +
			`{"title":["Alpha"],"DOI":"10.1/alpha"},` +
			`{"title":["Beta"],"DOI":"10.1/beta"},` +
			`{"title":["Gamma"],"DOI":"10.1/gamma"}` +
			`]}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	seedEnrichWorkQueueStore(t, enrichScopeParityItems())

	plannedKeys := func(t *testing.T, args ...string) map[string]bool {
		t.Helper()
		cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("enrich %v: %v", args, err)
		}
		var env mutation.Envelope
		if err := json.Unmarshal(out.Bytes(), &env); err != nil {
			t.Fatalf("decode %q: %v", out.String(), err)
		}
		keys := make(map[string]bool, len(env.Plan.Operations))
		for _, op := range env.Plan.Operations {
			keys[op.Key] = true
		}
		return keys
	}

	viaFlag := plannedKeys(t, "--missing-doi", "--collection", "CPPPPPPP")
	viaScope := plannedKeys(t, "--missing-doi", "--scope", "collection:CPPPPPPP")
	if !reflect.DeepEqual(viaFlag, viaScope) {
		t.Fatalf("--collection targeted %v, --scope collection: targeted %v", viaFlag, viaScope)
	}
	// PA is the only cohort member missing a DOI; PB already has one and OUTP is
	// outside the cohort, so an equality that held over the empty set would not
	// prove anything.
	want := map[string]bool{"PA": true}
	if !reflect.DeepEqual(viaScope, want) {
		t.Fatalf("scoped target set = %v, want %v", viaScope, want)
	}
}

// --collection is sugar for --scope collection:KEY, so the two spellings may
// appear together only when they name the same cohort. Silently preferring one
// would enrich a set the caller never asked for.
func TestItemsEnrichScopeAndCollectionMustAgree(t *testing.T) {
	seedEnrichWorkQueueStore(t, enrichScopeParityItems())

	run := func(args ...string) error {
		cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(args)
		return cmd.Execute()
	}

	err := run("--missing-doi", "--scope", "collection:CPPPPPPP", "--collection", "OTHER")
	if err == nil {
		t.Fatal("disagreeing --scope/--collection was accepted")
	}
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "disagree") {
		t.Fatalf("error = %v (exit %d), want a usage refusal naming the disagreement", err, ExitCode(err))
	}

	// The agreeing spelling reaches the providers. Answer CrossRef with an empty
	// result so the run tests scope handling, not a provider outage.
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"items":[]}}`))
	}))
	t.Cleanup(empty.Close)
	withBase(t, &enrichCrossRefBase, empty.URL)
	if err := run("--missing-doi", "--no-openalex", "--no-semantic-scholar", "--scope", "collection:CPPPPPPP", "--collection", "CPPPPPPP"); err != nil {
		t.Fatalf("agreeing --scope/--collection was refused: %v", err)
	}

	err = run("--missing-doi", "--scope", "collection:CPPPPPPP", "--keys", "PA")
	if err == nil {
		t.Fatal("--scope with --keys was accepted")
	}
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "--keys") {
		t.Fatalf("error = %v (exit %d), want a usage refusal naming --keys", err, ExitCode(err))
	}
}

func TestItemsEnrichCollectionCannotCombineWithExplicitKeys(t *testing.T) {
	seedEnrichWorkQueueStore(t, enrichScopeParityItems())

	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--missing-doi", "--collection", "CPPPPPPP", "--keys", "KOUT"})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("--collection with --keys was accepted and could widen the explicit key filter to the whole collection")
	}
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "--collection cannot be combined with --keys/--keys-from") {
		t.Fatalf("error = %v (exit %d), want a usage refusal for --collection with explicit keys", err, ExitCode(err))
	}
}

// --validate consumes the same allow-set as the remediation queues, so a
// cohort has to reach it too. The SQL LIMIT has to come off when a selection is
// present: DOUT is the newest DOI-bearing row, so a LIMIT 1 applied before the
// filter would validate nothing at all.
func TestValidateEnrichItemsAppliesLimitAfterCohortFilter(t *testing.T) {
	db := seedEnrichWorkQueueStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"DIN","version":1,"data":{"key":"DIN","itemType":"journalArticle","title":"Alpha","DOI":"10.1/alpha","dateAdded":"2020-01-01T00:00:00Z","collections":["COLD"]}}`),
		json.RawMessage(`{"key":"DOUT","version":1,"data":{"key":"DOUT","itemType":"journalArticle","title":"Gamma","DOI":"10.1/gamma","dateAdded":"2030-01-01T00:00:00Z"}}`),
	})
	// CrossRef and OpenCitations answer in different shapes: one body for
	// every request would make the OpenCitations probe undecodable.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "metadata") {
			_, _ = w.Write([]byte(`[{"doi":"10.1/alpha"}]`))
			return
		}
		_, _ = w.Write([]byte(`{"message":{"DOI":"10.1/alpha","title":["Alpha"]}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	withBase(t, &enrichOpenCitationsBase, srv.URL)

	scope, err := resolveScope(db, scopeSpec{Type: "collection", Value: "COLD"})
	if err != nil {
		t.Fatalf("resolveScope: %v", err)
	}
	keyFilter := map[string]bool{}
	for _, key := range scope.Keys {
		keyFilter[key] = true
	}

	report, err := validateEnrichItems(context.Background(), db, testEnrichSession(srv.Client()), 1, "", keyFilter)
	if err != nil {
		t.Fatalf("validateEnrichItems: %v", err)
	}
	if report.Validated != 1 {
		t.Fatalf("validated = %d, want 1 (the cohort member, not the newest library row)", report.Validated)
	}
}

// enrichValidationAnswer is what a fake provider says next. hang holds the
// request open until the client gives up, which is how a timeout looks.
type enrichValidationAnswer struct {
	mu     sync.Mutex
	status int
	body   string
	hang   bool
}

func (a *enrichValidationAnswer) set(status int, body string, hang bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.status, a.body, a.hang = status, body, hang
}

func (a *enrichValidationAnswer) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	status, body, hang := a.status, a.body, a.hang
	a.mu.Unlock()
	if hang {
		<-r.Context().Done()
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// A provider that cannot answer is not a clean pass. Before, both failures
// collapsed to "no discrepancy" while the item was already counted as
// validated, so an outage printed the same report as a library with sound
// metadata.
func TestEnrichValidationProviderFailures(t *testing.T) {
	const (
		crossRefOK = `{"message":{"title":["Provider Title"],"DOI":"10.1/v","published":{"date-parts":[[2020]]}}}`
		ocOK       = `[{"doi":"10.1/v"}]`
	)
	type reply struct {
		status int
		body   string
		hang   bool
	}
	ok := func(body string) reply { return reply{status: http.StatusOK, body: body} }
	down := reply{status: http.StatusServiceUnavailable, body: "unavailable"}
	malformed := ok(`{"message":`)
	hung := reply{hang: true}

	cases := []struct {
		name           string
		crossRef       reply
		openCitations  reply
		wantValidated  int
		wantIncomplete []string
		wantFindings   []string
		wantUnverified int
	}{
		{name: "both answer", crossRef: ok(crossRefOK), openCitations: ok(ocOK), wantValidated: 1, wantFindings: []string{"title"}},
		{name: "crossref 503", crossRef: down, openCitations: ok(ocOK), wantIncomplete: []string{"crossref"}},
		{name: "crossref malformed", crossRef: malformed, openCitations: ok(ocOK), wantIncomplete: []string{"crossref"}},
		{name: "crossref timeout", crossRef: hung, openCitations: ok(ocOK), wantIncomplete: []string{"crossref"}},
		// The provider that did answer keeps its finding; only the count waits.
		{name: "opencitations 503", crossRef: ok(crossRefOK), openCitations: down, wantIncomplete: []string{"opencitations"}, wantFindings: []string{"title"}},
		{name: "opencitations malformed", crossRef: ok(crossRefOK), openCitations: malformed, wantIncomplete: []string{"opencitations"}, wantFindings: []string{"title"}},
		{name: "opencitations timeout", crossRef: ok(crossRefOK), openCitations: hung, wantIncomplete: []string{"opencitations"}, wantFindings: []string{"title"}},
		{name: "opencitations null body", crossRef: ok(crossRefOK), openCitations: ok(`null`), wantIncomplete: []string{"opencitations"}, wantFindings: []string{"title"}},
		{name: "both 503", crossRef: down, openCitations: down, wantIncomplete: []string{"crossref", "opencitations"}},
		{name: "both malformed", crossRef: malformed, openCitations: malformed, wantIncomplete: []string{"crossref", "opencitations"}},
		// "No such record" is an answer, not an outage.
		{name: "crossref has no record", crossRef: reply{status: http.StatusNotFound, body: "{}"}, openCitations: ok(ocOK), wantValidated: 1},
		{name: "opencitations empty list", crossRef: ok(crossRefOK), openCitations: ok(`[]`), wantValidated: 1, wantFindings: []string{"title", "doi_registration"}, wantUnverified: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := seedEnrichWorkQueueStore(t, []json.RawMessage{
				json.RawMessage(`{"key":"VITEM","version":1,"data":{"key":"VITEM","itemType":"journalArticle","title":"Stored Title","date":"2020","DOI":"10.1/v"}}`),
			})
			crossRef, openCitations := &enrichValidationAnswer{}, &enrichValidationAnswer{}
			crossRef.set(tc.crossRef.status, tc.crossRef.body, tc.crossRef.hang)
			openCitations.set(tc.openCitations.status, tc.openCitations.body, tc.openCitations.hang)
			crossRefSrv := httptest.NewServer(http.HandlerFunc(crossRef.serve))
			t.Cleanup(crossRefSrv.Close)
			openCitationsSrv := httptest.NewServer(http.HandlerFunc(openCitations.serve))
			t.Cleanup(openCitationsSrv.Close)
			withBase(t, &enrichCrossRefBase, crossRefSrv.URL)
			withBase(t, &enrichOpenCitationsBase, openCitationsSrv.URL)
			httpClient := &http.Client{Timeout: 200 * time.Millisecond}

			report, err := validateEnrichItems(context.Background(), db, testEnrichSession(httpClient), 0, "", nil)
			if err != nil {
				t.Fatalf("validateEnrichItems: %v", err)
			}
			if report.Validated != tc.wantValidated {
				t.Errorf("validated = %d, want %d", report.Validated, tc.wantValidated)
			}
			var gotIncomplete []string
			for _, gap := range report.Incomplete {
				if gap.Key != "VITEM" || gap.DOI != "10.1/v" || gap.Error == "" {
					t.Errorf("incomplete entry = %+v, want it to name the item, its DOI and the failure", gap)
				}
				gotIncomplete = append(gotIncomplete, gap.Provider)
			}
			if !reflect.DeepEqual(gotIncomplete, tc.wantIncomplete) {
				t.Errorf("incomplete providers = %v, want %v", gotIncomplete, tc.wantIncomplete)
			}
			var gotFindings []string
			for _, f := range report.Findings {
				gotFindings = append(gotFindings, sqlStringValue(f.Evidence["field"]))
			}
			if !reflect.DeepEqual(gotFindings, tc.wantFindings) {
				t.Errorf("finding fields = %v, want %v", gotFindings, tc.wantFindings)
			}
			if len(report.UnverifiedDOIs) != tc.wantUnverified {
				t.Errorf("unverified DOIs = %v, want %d", report.UnverifiedDOIs, tc.wantUnverified)
			}
		})
	}
}

// An incomplete validation is a partial result: the report is printed with the
// gaps in it and the exit code says so, so a script cannot take an outage for a
// clean pass. Once the providers recover, a rerun completes.
func TestItemsEnrichValidateExitsDegradedWhileProvidersAreDown(t *testing.T) {
	crossRef, openCitations := &enrichValidationAnswer{}, &enrichValidationAnswer{}
	crossRef.set(http.StatusServiceUnavailable, "unavailable", false)
	openCitations.set(http.StatusServiceUnavailable, "unavailable", false)
	crossRefSrv := httptest.NewServer(http.HandlerFunc(crossRef.serve))
	t.Cleanup(crossRefSrv.Close)
	openCitationsSrv := httptest.NewServer(http.HandlerFunc(openCitations.serve))
	t.Cleanup(openCitationsSrv.Close)
	withBase(t, &enrichCrossRefBase, crossRefSrv.URL)
	withBase(t, &enrichOpenCitationsBase, openCitationsSrv.URL)

	_ = seedEnrichWorkQueueStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"VITEM","version":1,"data":{"key":"VITEM","itemType":"journalArticle","title":"Stored Title","date":"2020","DOI":"10.1/v"}}`),
	})

	run := func() (enrichValidationReport, error) {
		t.Helper()
		cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs([]string{"--validate"})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		err := cmd.Execute()
		var report enrichValidationReport
		if decodeErr := json.Unmarshal(out.Bytes(), &report); decodeErr != nil {
			t.Fatalf("decode %q: %v (command err=%v)", out.String(), decodeErr, err)
		}
		return report, err
	}

	report, err := run()
	if ExitCode(err) != 5 {
		t.Fatalf("exit = %d (err %v), want 5: neither provider answered (503)", ExitCode(err), err)
	}
	if report.Validated != 0 || len(report.Incomplete) != 2 {
		t.Fatalf("report = %+v, want nothing validated and two incomplete checks", report)
	}

	crossRef.set(http.StatusOK, `{"message":{"title":["Stored Title"],"DOI":"10.1/v","published":{"date-parts":[[2020]]}}}`, false)
	openCitations.set(http.StatusOK, `[{"doi":"10.1/v"}]`, false)
	report, err = run()
	if err != nil {
		t.Fatalf("rerun after recovery: %v", err)
	}
	if report.Validated != 1 || len(report.Incomplete) != 0 {
		t.Fatalf("rerun report = %+v, want the item validated with no gaps", report)
	}
}

// enrichDirEntries lists a directory's entry names, so a test can prove that a
// failed download left neither a destination file nor a stray temporary file.
func enrichDirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// A download cut off mid-body (server closes before Content-Length is met)
// must never leave bytes at the final path: the retry would otherwise meet a
// truncated PDF and refuse to clobber it. The retry must then succeed.
func TestDownloadEnrichPDFTruncatedBodyLeavesNoFileAndRetrySucceeds(t *testing.T) {
	withPDFSafety(t, nil)
	truncated := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		if truncated {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte("%PDF-1.7\npartial"))
			return
		}
		_, _ = w.Write([]byte("%PDF-1.7\ncomplete"))
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	dest := filepath.Join(dir, "paper.pdf")
	downloader := enrichPDFDownloaderFactory(srv.Client())
	if err := downloader.download(context.Background(), srv.URL+"/paper.pdf", dest, 1024); err == nil {
		t.Fatal("truncated download succeeded, want an error")
	}
	if got := enrichDirEntries(t, dir); len(got) != 0 {
		t.Fatalf("directory after failed download = %v, want empty: no final file and no temp file", got)
	}

	truncated = false
	if err := downloader.download(context.Background(), srv.URL+"/paper.pdf", dest, 1024); err != nil {
		t.Fatalf("retry after failed download: %v", err)
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "%PDF-1.7\ncomplete" {
		t.Fatalf("retried body = %q, err = %v", got, err)
	}
	assertFileMode(t, dest, 0o600)
}

// A temporary file stranded by a killed process (SIGKILL skips every cleanup)
// must not block a later download into the same directory.
func TestDownloadEnrichPDFIgnoresStrandedTempFile(t *testing.T) {
	withPDFSafety(t, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte("%PDF-1.7\nbody"))
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	stranded := filepath.Join(dir, ".zotio-output-killed.tmp")
	if err := os.WriteFile(stranded, []byte("%PDF-1.7\npart"), 0o600); err != nil {
		t.Fatalf("seed stranded temp file: %v", err)
	}
	dest := filepath.Join(dir, "paper.pdf")
	if err := enrichPDFDownloaderFactory(srv.Client()).download(context.Background(), srv.URL+"/paper.pdf", dest, 1024); err != nil {
		t.Fatalf("download beside stranded temp file: %v", err)
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "%PDF-1.7\nbody" {
		t.Fatalf("downloaded body = %q, err = %v", got, err)
	}
}

// The no-clobber guarantee holds at publish time too, not only at the early
// existence check: a file that appears while the body streams is kept, and the
// staged temporary file is removed.
func TestWritePDFResponseKeepsFileCreatedDuringDownload(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "paper.pdf")
	body := io.MultiReader(strings.NewReader("%PDF-1.7\nnew"), readerFunc(func([]byte) (int, error) {
		if err := os.WriteFile(dest, []byte("existing"), 0o600); err != nil {
			t.Errorf("seed racing file: %v", err)
		}
		return 0, io.EOF
	}))
	err := writePDFResponse(body, dest, 1024)
	if err == nil || !strings.Contains(err.Error(), "refusing to clobber") {
		t.Fatalf("err = %v, want no-clobber rejection", err)
	}
	if got, _ := os.ReadFile(dest); string(got) != "existing" {
		t.Fatalf("racing file changed to %q", got)
	}
	if got := enrichDirEntries(t, dir); len(got) != 1 || got[0] != "paper.pdf" {
		t.Fatalf("directory = %v, want only paper.pdf (temp file removed)", got)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// providerStatusServer answers every request with one status and an empty JSON
// object body, so each resolver sees the same HTTP outcome.
func providerStatusServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func setEnrichProviderBases(t *testing.T, base string) {
	t.Helper()
	withBase(t, &enrichCrossRefBase, base)
	withBase(t, &enrichUnpaywallBase, base)
	withBase(t, &enrichOpenAlexBase, base)
	withBase(t, &enrichSemanticScholarBase, base)
}

// A provider that cannot answer (5xx, 429, refused connection) says nothing
// about whether the record exists, so every resolver must return an error for
// it. Only a 404 is the provider's authoritative "no such record".
func TestEnrichResolversDistinguishProviderErrorFromNoMatch(t *testing.T) {
	ctx := context.Background()
	data := map[string]any{"title": "Attention Is All You Need"}
	resolvers := map[string]func() (bool, error){
		"crossref doi": func() (bool, error) {
			m, err := resolveDOIViaCrossRef(ctx, testEnrichSession(http.DefaultClient), data)
			ok := m.DOI != ""
			return ok, err
		},
		"crossref abstract": func() (bool, error) {
			_, ok, err := resolveAbstractViaCrossRef(ctx, testEnrichSession(http.DefaultClient), "10.1/x")
			return ok, err
		},
		"unpaywall link": func() (bool, error) {
			_, ok, err := resolvePDFViaUnpaywall(ctx, testEnrichSession(http.DefaultClient), "10.1/x", "me@example.com")
			return ok, err
		},
		"unpaywall download": func() (bool, error) {
			_, ok, err := resolveDownloadPDFViaUnpaywall(ctx, testEnrichSession(http.DefaultClient), "10.1/x", "me@example.com")
			return ok, err
		},
		"openalex doi": func() (bool, error) {
			m, err := resolveDOIViaOpenAlex(ctx, testEnrichSession(http.DefaultClient), data, "")
			ok := m.DOI != ""
			return ok, err
		},
		"openalex abstract": func() (bool, error) {
			_, ok, err := resolveAbstractViaOpenAlex(ctx, testEnrichSession(http.DefaultClient), "10.1/x", "")
			return ok, err
		},
		"openalex subjects": func() (bool, error) {
			_, ok, err := resolveSubjectsViaOpenAlex(ctx, testEnrichSession(http.DefaultClient), "10.1/x", "")
			return ok, err
		},
		"semantic scholar doi": func() (bool, error) {
			m, err := resolveDOIViaSemanticScholar(ctx, testEnrichSession(http.DefaultClient), data)
			ok := m.DOI != ""
			return ok, err
		},
		"semantic scholar abstract": func() (bool, error) {
			_, ok, err := resolveAbstractViaSemanticScholar(ctx, testEnrichSession(http.DefaultClient), "10.1/x")
			return ok, err
		},
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	outcomes := []struct {
		name    string
		base    string
		wantErr bool
	}{
		{"500", providerStatusServer(t, http.StatusInternalServerError).URL, true},
		{"429", providerStatusServer(t, http.StatusTooManyRequests).URL, true},
		{"transport", closedURL, true},
		{"404", providerStatusServer(t, http.StatusNotFound).URL, false},
	}
	for _, outcome := range outcomes {
		t.Run(outcome.name, func(t *testing.T) {
			setEnrichProviderBases(t, outcome.base)
			for name, resolve := range resolvers {
				ok, err := resolve()
				if ok {
					t.Errorf("%s: reported a match for %s", name, outcome.name)
				}
				if outcome.wantErr && err == nil {
					t.Errorf("%s: %s was swallowed as a no-match, want an error", name, outcome.name)
				}
				if !outcome.wantErr && err != nil {
					t.Errorf("%s: 404 returned error %v, want a clean no-match", name, err)
				}
			}
		})
	}
}

func TestResolveEnrichmentReportsProviderErrorNotSkip(t *testing.T) {
	ctx := context.Background()
	data := map[string]any{"title": "Attention Is All You Need", "DOI": "10.1/x"}
	cases := []struct {
		name     string
		category string
	}{
		{"missing_doi", "missing_doi"},
		{"missing_abstract", "missing_abstract"},
		{"missing_citation", "missing_citation"},
		{"missing_subjects", "missing_subjects"},
		{"missing_pdf", "missing_pdf"},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/500", func(t *testing.T) {
			setEnrichProviderBases(t, providerStatusServer(t, http.StatusInternalServerError).URL)
			_, reason, err := resolveEnrichment(ctx, testEnrichSession(http.DefaultClient), tc.category, "K1", 1, data, "me@example.com", true, true, "linked-url", "")
			if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
				t.Fatalf("err = %v, want the provider's HTTP 500", err)
			}
			if reason.Reason != "" {
				t.Fatalf("reason = %q, want no skip reason alongside a provider error", reason.Reason)
			}
		})
		t.Run(tc.name+"/404", func(t *testing.T) {
			setEnrichProviderBases(t, providerStatusServer(t, http.StatusNotFound).URL)
			_, reason, err := resolveEnrichment(ctx, testEnrichSession(http.DefaultClient), tc.category, "K1", 1, data, "me@example.com", true, true, "linked-url", "")
			if err != nil {
				t.Fatalf("err = %v, want a clean no-match for 404", err)
			}
			if reason.Reason == "" {
				t.Fatal("404 produced neither a proposal nor a skip reason")
			}
		})
	}
}

// A fallback provider that does answer still wins over a failed primary, but a
// fallback that merely reports "no match" must not erase the primary's
// failure: the item is incomplete, not "not found".
func TestResolveEnrichmentFallbackAfterProviderError(t *testing.T) {
	ctx := context.Background()
	data := map[string]any{"title": "Attention Is All You Need"}
	withBase(t, &enrichCrossRefBase, providerStatusServer(t, http.StatusServiceUnavailable).URL)

	withBase(t, &enrichOpenAlexBase, openAlexWorkServer(t, `{"results":[{"doi":"https://doi.org/10.9/oa","title":"Attention Is All You Need"}]}`).URL)
	prop, reason, err := resolveEnrichment(ctx, testEnrichSession(http.DefaultClient), "missing_doi", "K1", 1, data, "", true, false, "linked-url", "")
	if err != nil || reason.Reason != "" {
		t.Fatalf("reason = %q, err = %v, want the OpenAlex proposal", reason.Reason, err)
	}
	if prop.Source != "OpenAlex" || prop.Fields["DOI"] != "10.9/oa" {
		t.Fatalf("proposal = %+v, want OpenAlex DOI 10.9/oa", prop)
	}

	withBase(t, &enrichOpenAlexBase, openAlexWorkServer(t, `{"results":[]}`).URL)
	_, reason, err = resolveEnrichment(ctx, testEnrichSession(http.DefaultClient), "missing_doi", "K1", 1, data, "", true, false, "linked-url", "")
	if err != nil {
		t.Fatalf("err = %v, want an incomplete answer, OpenAlex did answer", err)
	}
	if reason.Outcome != enrichOutcomeIncomplete || len(reason.AnsweredBy) != 1 || reason.AnsweredBy[0] != "OpenAlex" ||
		len(reason.NotConsulted) != 1 || reason.NotConsulted[0].Provider != "CrossRef" || !strings.Contains(reason.NotConsulted[0].Reason, "HTTP 503") {
		t.Fatalf("outcome = %+v, want incomplete: answered by OpenAlex, CrossRef not consulted (HTTP 503)", reason)
	}
}

// At the command seam a provider outage is an error, never a skip: every
// affected item is named in the returned error and none lands in the benign
// skip list. A 404 stays an ordinary skip with no error.
func TestBuildEnrichProposalsProviderOutageIsAnErrorNotASkip(t *testing.T) {
	db := seedEnrichStore(t)

	withBase(t, &enrichCrossRefBase, providerStatusServer(t, http.StatusInternalServerError).URL)
	proposals, skipped, err := buildEnrichProposals(context.Background(), db, testEnrichSession(http.DefaultClient), "missing_doi", 25, "", nil, "", false, false, "linked-url", "")
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("err = %v, want the CrossRef HTTP 500 reported", err)
	}
	if len(proposals) != 0 {
		t.Fatalf("proposals = %+v, want none during an outage", proposals)
	}
	if len(skipped) != 0 {
		t.Fatalf("skipped = %+v, want the failed lookups out of the benign skip list", skipped)
	}
	for _, key := range []string{"K1", "K2"} {
		if !strings.Contains(err.Error(), "enriching item "+key) {
			t.Errorf("err = %v, want item %s named", err, key)
		}
	}

	withBase(t, &enrichCrossRefBase, providerStatusServer(t, http.StatusNotFound).URL)
	proposals, skipped, err = buildEnrichProposals(context.Background(), db, testEnrichSession(http.DefaultClient), "missing_doi", 25, "", nil, "", false, false, "linked-url", "")
	if err != nil {
		t.Fatalf("404 build err = %v, want a clean no-match", err)
	}
	if len(proposals) != 0 || len(skipped) != 2 {
		t.Fatalf("proposals = %+v skipped = %+v, want two ordinary skips", proposals, skipped)
	}
	for _, skip := range skipped {
		if !strings.Contains(skip.Reason, "no confident") {
			t.Errorf("skip %s reason = %q, want the no-match reason", skip.Key, skip.Reason)
		}
	}
}

// Provider status decides the exit class: rate limits only 7, auth 4, client
// error 2, upstream 5.
func TestEnrichLookupExitCodeFollowsProviderStatus(t *testing.T) {
	lookup := func(msg string) error {
		return fmt.Errorf("enriching item K1 (missing_doi): %w", &enrichProviderError{err: errors.New(msg)})
	}
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"5xx", lookup("CrossRef: HTTP 503"), 5},
		{"429", lookup("CrossRef: HTTP 429: slow down"), 7},
		{"429 beside an outage", errors.Join(lookup("A: HTTP 429"), lookup("B: HTTP 503")), 5},
		{"transport", lookup("CrossRef: dial tcp: connection refused"), 5},
		{"400", lookup("CrossRef: HTTP 400: bad query"), 2},
		{"401", lookup("Unpaywall: HTTP 401"), 4},
		{"403", lookup("Unpaywall: HTTP 403"), 4},
		{"auth beats outage", errors.Join(lookup("A: HTTP 503"), lookup("B: HTTP 403")), 4},
		{"client beats outage", errors.Join(lookup("A: HTTP 503"), lookup("B: HTTP 400")), 2},
		{"local read", fmt.Errorf("loading enrichment item K1: %w", &enrichLocalReadError{err: errors.New("db")}), 1},
	} {
		if got := enrichLookupExitCode(tc.err); got != tc.want {
			t.Errorf("%s: exit class = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A failed apply keeps its own exit code with the lookup failure beside it; a
// gate refusal keeps its own error; a run that applied something exits 13.
func TestEnrichLookupFailureEnvelopeAndExit(t *testing.T) {
	lookupErrs := []error{fmt.Errorf("enriching item K1 (missing_doi): %w", &enrichProviderError{err: errors.New("CrossRef: HTTP 400")})}
	// answered: another item of the run resolved.
	answered := []enrichOutcome{{Key: "K2", Outcome: enrichOutcomeResolved}}

	env := mutation.Envelope{OK: true}
	err := enrichLookupFailure(&env, &cliError{code: 9, err: errors.New("no write key")}, lookupErrs, answered)
	if env.OK || env.Error == nil || env.Error.Code != "enrich_lookup_failed" || ExitCode(err) != 9 {
		t.Errorf("apply error: env ok=%v error=%+v exit=%d, want ok:false, lookup error entry, the apply's exit 9", env.OK, env.Error, ExitCode(err))
	}
	if len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "HTTP 400") {
		t.Errorf("warnings = %v, want the lookup failure on stderr", env.Warnings)
	}

	env = mutation.Envelope{OK: true}
	err = enrichLookupFailure(&env, nil, lookupErrs, nil)
	if env.OK || env.Error == nil || ExitCode(err) != 2 {
		t.Errorf("no answer: env ok=%v error=%+v exit=%d, want ok:false and the provider's exit 2", env.OK, env.Error, ExitCode(err))
	}

	gate := &mutation.Error{Code: "max_changes_exceeded", Message: "too many"}
	env = mutation.Envelope{Error: gate}
	err = enrichLookupFailure(&env, &cliError{code: 2, err: errors.New("gate")}, lookupErrs, nil)
	if env.Error != gate || ExitCode(err) != 2 {
		t.Errorf("gate refusal: env error = %+v exit = %d, want the gate error and its exit kept", env.Error, ExitCode(err))
	}

	env = mutation.Envelope{OK: true, Result: &mutation.Result{Summary: mutation.ResultSummary{Applied: 1}}}
	err = enrichLookupFailure(&env, nil, lookupErrs, nil)
	if ExitCode(err) != 13 || env.OK {
		t.Errorf("partial apply: exit=%d ok=%v, want 13 and ok:false", ExitCode(err), env.OK)
	}

	// Other items answered while this one failed: a partial read, exit 13,
	// whatever the failed provider said.
	env = mutation.Envelope{OK: true}
	err = enrichLookupFailure(&env, nil, lookupErrs, answered)
	if ExitCode(err) != 13 || env.OK || env.Error == nil {
		t.Errorf("partial read: exit=%d ok=%v error=%+v, want 13, ok:false and the lookup error", ExitCode(err), env.OK, env.Error)
	}
}

// A saved PDF is only durable once its directory entry is synced. A failed sync
// must fail the download and release the name, so the retry is not refused as a
// clobber of a file whose publication was never confirmed.
func TestWritePDFResponseSyncsDirectoryAndReleasesNameOnFailure(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "paper.pdf")
	old := enrichPDFSyncDir
	t.Cleanup(func() { enrichPDFSyncDir = old })

	var synced string
	var presentAtSync bool
	enrichPDFSyncDir = func(d string) error {
		synced = d
		_, err := os.Stat(dest)
		presentAtSync = err == nil
		return nil
	}
	if err := writePDFResponse(strings.NewReader("%PDF-1.7\nbody"), dest, 1024); err != nil {
		t.Fatalf("writePDFResponse: %v", err)
	}
	if synced != dir || !presentAtSync {
		t.Fatalf("synced %q (dest present: %v), want %q synced after publication", synced, presentAtSync, dir)
	}

	other := filepath.Join(dir, "other.pdf")
	boom := errors.New("fsync failed")
	enrichPDFSyncDir = func(string) error { return boom }
	if err := writePDFResponse(strings.NewReader("%PDF-1.7\nbody"), other, 1024); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the directory sync failure", err)
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Fatalf("unconfirmed destination left behind: %v", err)
	}
}

// RFC 6598 shared space (carrier-grade NAT, Tailscale) is not public. The dial
// gate must refuse it like the --deliver and import guards do.
func TestRejectNonPublicPDFIPRefusesCGNAT(t *testing.T) {
	for _, raw := range []string{"100.64.0.1", "100.100.100.100", "100.127.255.254", "::ffff:100.64.0.1"} {
		if err := rejectNonPublicPDFIP(net.ParseIP(raw)); err == nil {
			t.Errorf("%s accepted, want refusal", raw)
		}
	}
	for _, raw := range []string{"100.63.255.255", "100.128.0.0", "8.8.8.8"} {
		if err := rejectNonPublicPDFIP(net.ParseIP(raw)); err != nil {
			t.Errorf("%s refused: %v", raw, err)
		}
	}
	if err := rejectLocalPDFURL(context.Background(), &url.URL{Scheme: "http", Host: "100.64.0.1"}); err == nil {
		t.Error("rejectLocalPDFURL accepted a CGNAT literal")
	}
}

// A create with no response and no visible child may still be running or have
// committed, so it is an unknown outcome, never a plain failure.
func TestApplyEnrichProposalLinkedURLUnansweredCreateIsUnknown(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(srv.Close)

	p := missingPDFProposal()
	status, reason, err := applyEnrichProposalWithContext(context.Background(), enrichPDFDownloaderFactory(http.DefaultClient), newEnrichWriteClient(t, srv.URL), &p, &rootFlags{})
	detail, _ := reason.(map[string]any)
	if status != "conflict" || detail["outcome"] != "unknown" || !client.IsAmbiguousWriteError(err) || posts.Load() != 1 {
		t.Fatalf("apply = (%q, %v, %v) after %d POSTs, want one unknown-outcome conflict", status, reason, err, posts.Load())
	}
}

// A repeated linked-file run finds the child an earlier run created: nothing
// is posted, so it is a no_op, and the journal holds nothing for undo to trash.
func TestItemsEnrichLinkedFileExistingAttachmentIsNoOp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	dest := filepath.Join(t.TempDir(), "ABC.pdf")
	if err := os.WriteFile(dest, []byte("%PDF-1.7\nbody"), 0o600); err != nil {
		t.Fatal(err)
	}
	child, err := json.Marshal([]map[string]any{{"key": "OLD1", "data": map[string]any{"itemType": "attachment", "linkMode": "linked_file", "path": dest}}})
	if err != nil {
		t.Fatal(err)
	}
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
		}
		_, _ = w.Write(child)
	}))
	t.Cleanup(srv.Close)

	ops := enrichPlannedOps(context.Background(), []enrichProposal{{
		Key: "ABC", Category: "missing_pdf", Action: enrichActionAttach, Source: "Unpaywall",
		AttachMode: "linked-file", PDFPath: dest, DownloadURL: "http://example.invalid/p.pdf",
	}}, newEnrichWriteClient(t, srv.URL), &rootFlags{}, http.DefaultClient)
	env, err := runMutation(context.Background(), &rootFlags{yes: true, maxChanges: -1}, "items.enrich", ops)
	if err != nil || env.Result == nil || env.Result.Summary.NoOp != 1 || posts.Load() != 0 {
		t.Fatalf("err=%v result=%+v posts=%d, want one no_op and no POST", err, env.Result, posts.Load())
	}
	if detail, _ := env.Result.Items[0].Reason.(map[string]any); detail["existing_attachment"] != "OLD1" {
		t.Fatalf("reason = %v, want the existing key", env.Result.Items[0].Reason)
	}
	for _, op := range journaledOps(t) {
		if op.Status != "no_op" || op.Key != "ABC" || len(op.Revert) != 0 {
			t.Fatalf("journal op = %+v, want nothing for undo to reverse", op)
		}
	}
}

// Books, chapters and theses have no DOI field: their DOI stands in Extra.
func TestEnrichValidationQueueReadsDOIsInExtra(t *testing.T) {
	db := seedEnrichWorkQueueStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"BOOK","version":1,"data":{"key":"BOOK","itemType":"book","title":"B","extra":"tex.ids: x\nDOI: 10.1/book","dateAdded":"2026-01-01T00:00:00Z"}}`),
		json.RawMessage(`{"key":"NONE","version":1,"data":{"key":"NONE","itemType":"book","title":"N","extra":"no doi known","dateAdded":"2026-01-03T00:00:00Z"}}`),
		json.RawMessage(`{"key":"PAPER","version":1,"data":{"key":"PAPER","itemType":"journalArticle","title":"P","DOI":" 10.1/paper","dateAdded":"2025-01-01T00:00:00Z"}}`),
	})
	rows, err := queryEnrichValidationItems(context.Background(), db, 0, "")
	if err != nil || len(rows) != 2 || rows[0]["doi"] != "10.1/book" || rows[1]["doi"] != "10.1/paper" {
		t.Fatalf("rows = %v (err %v), want the book and the paper", rows, err)
	}
	if rows, err = queryEnrichValidationItems(context.Background(), db, 1, ""); err != nil || len(rows) != 1 || rows[0]["key"] != "BOOK" {
		t.Fatalf("limited rows = %v (err %v), want the book", rows, err)
	}
}

func TestEnrichValidationCommandKeepsTheGroup(t *testing.T) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	report := enrichValidationReport{Findings: []Finding{enrichValidationFinding("K", "T", "volume", "", "12", "crossref")}}
	if err := renderEnrichValidationReport(cmd, &rootFlags{asJSON: true, group: "123"}, report); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "--keys-from - --group 123") {
		t.Fatalf("output = %s, want the command to name the group", out.String())
	}
}

func TestValidateEnrichItemsChecksADOIInExtra(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "metadata") {
			_, _ = w.Write([]byte(`[{"doi":"10.1/chapter"}]`))
			return
		}
		_, _ = w.Write([]byte(`{"message":{"title":["Chapter"],"published":{"date-parts":[[2020]]},"page":"45-67"}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	withBase(t, &enrichOpenCitationsBase, srv.URL)
	db := seedEnrichWorkQueueStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"CHAP","version":1,"data":{"key":"CHAP","itemType":"bookSection","title":"Chapter","date":"","bookTitle":"B","extra":"DOI: 10.1/chapter"}}`),
	})
	report, err := validateEnrichItems(context.Background(), db, testEnrichSession(http.DefaultClient), 0, "", nil)
	if err != nil || report.Validated != 1 {
		t.Fatalf("report = %+v (err %v), want the chapter validated", report, err)
	}
	for _, finding := range report.Findings {
		if finding.Autofixable || finding.RecommendedAction.Command != "" {
			t.Errorf("finding %+v names a fixer that skips this item", finding)
		}
	}
}

// The DOI was corrected since the sync: the proposal holds the other work.
func TestApplyEnrichProposalRefusesAChangedIdentity(t *testing.T) {
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		w.Header().Set("Last-Modified-Version", "5")
		_, _ = io.WriteString(w, `{"key":"K1","version":5,"data":{"key":"K1","version":5,"itemType":"journalArticle","title":"T","DOI":"10.1/right","tags":[]}}`)
	}))
	t.Cleanup(srv.Close)
	planned := newEnrichIdentity("missing_abstract", map[string]any{"DOI": "10.1/wrong"})
	for _, p := range []enrichProposal{
		{Key: "K1", Action: enrichActionPatch, Fields: map[string]any{"abstractNote": "Other work"}, identity: planned},
		{Key: "K1", Action: enrichActionTag, Tags: []string{"concept/other"}, identity: planned},
		{Key: "K1", Action: enrichActionAttach, AttachMode: "linked-url", DownloadURL: "https://example.org/a.pdf", Attachment: map[string]any{"itemType": "attachment"}, identity: planned},
		{Key: "K1", Action: enrichActionPatch, Fields: map[string]any{"date": "2020"}, identity: newEnrichIdentity("missing_doi", map[string]any{"title": "Another title"})},
	} {
		status, reason, _ := applyEnrichProposalWithContext(context.Background(), enrichPDFDownloaderFactory(http.DefaultClient), newEnrichWriteClient(t, srv.URL), &p, &rootFlags{})
		if detail, _ := reason.(map[string]any); status != "conflict" || detail["code"] != "identity_changed" || writes.Load() != 0 {
			t.Errorf("%s %v = %q, %v after %d writes; want an identity conflict", p.Action, p.identity, status, reason, writes.Load())
		}
	}
	doi := enrichProposal{identity: newEnrichIdentity("missing_doi", map[string]any{"title": "Re-sign"})}
	if enrichIdentityConflict(nil, &doi, map[string]any{"title": "Resign"}) == nil {
		t.Error("changed title word boundaries did not block DOI apply")
	}
	mesh := enrichProposal{identity: newEnrichIdentity("missing_mesh", map[string]any{"extra": "PMID: 111"})}
	if enrichIdentityConflict(nil, &mesh, map[string]any{"PMID": "222"}) == nil {
		t.Error("another PMID = no conflict")
	}
	if conflict := enrichIdentityConflict(nil, &mesh, map[string]any{"PMID": "111", "DOI": "10.1/filled-meanwhile"}); conflict != nil {
		t.Errorf("same PMID with a DOI filled meanwhile = %v, want no conflict", conflict)
	}
	if conflict := enrichIdentityConflict(nil, &enrichProposal{identity: newEnrichIdentity("missing_abstract", map[string]any{"DOI": "https://doi.org/10.1/RIGHT"})}, map[string]any{"extra": "DOI: 10.1/right"}); conflict != nil {
		t.Errorf("same DOI in another form = %v, want no conflict", conflict)
	}
}

// A PDF that was there before the run may belong to an earlier attachment.
func TestApplyEnrichProposalKeepsAPDFItDidNotDownload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `[]`)
			return
		}
		http.Error(w, "read-only key", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	dest := filepath.Join(t.TempDir(), "K1.pdf")
	if err := os.WriteFile(dest, []byte("%PDF-1.7\nbody"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := enrichProposal{Key: "K1", Action: enrichActionAttach, AttachMode: "linked-file", PDFPath: dest, DownloadURL: "http://example.invalid/p.pdf"}
	status, _, err := applyEnrichProposalWithContext(context.Background(), enrichPDFDownloaderFactory(http.DefaultClient), newEnrichWriteClient(t, srv.URL), &p, &rootFlags{})
	if status != "failed" || err == nil || !strings.Contains(err.Error(), "there before this run") {
		t.Fatalf("apply = %q, %v", status, err)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("the earlier PDF is gone: %v", err)
	}
}

func TestUnpaywallLinkURLIsAPDF(t *testing.T) {
	for _, tc := range []struct{ pdf, url, want string }{
		{"https://repo.example/download/1", "https://repo.example/record/1", "https://repo.example/download/1"},
		{"", "https://repo.example/record/1", ""},
		{"", "https://repo.example/a.pdf", "https://repo.example/a.pdf"},
		{"", "https://arxiv.org/pdf/2301.08745", "https://arxiv.org/pdf/2301.08745"},
	} {
		var resp unpaywallResponse
		resp.BestOA.URLForPDF, resp.BestOA.URL = tc.pdf, tc.url
		if got := unpaywallLinkURL(resp); got != tc.want {
			t.Errorf("url_for_pdf %q, url %q = %q, want %q", tc.pdf, tc.url, got, tc.want)
		}
	}
}

func TestCrossRefCandidateNamesAnOrganisation(t *testing.T) {
	got := crossRefCandidates([]crossRefWork{{DOI: "10.1/a", Title: []string{"Global report"}, Author: []crossRefAuthor{{Name: "World Health Organization"}}}})
	if len(got) != 1 || got[0].AuthorName != "World Health Organization" {
		t.Fatalf("candidates = %+v, want the organisation as first author", got)
	}
}
