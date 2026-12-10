// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// openCitationsURLRecorder answers every request with body and records the
// URL, so a test can pin the exact request without any network.
type openCitationsURLRecorder struct {
	mu   sync.Mutex
	urls []string
	body string
}

func (r *openCitationsURLRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.urls = append(r.urls, req.URL.String())
	r.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(r.body)),
		Request:    req,
	}, nil
}

func (r *openCitationsURLRecorder) only(t *testing.T) string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.urls) != 1 {
		t.Fatalf("requests = %v, want exactly one", r.urls)
	}
	return r.urls[0]
}

// collections gaps and import discover call the OpenCitations Index API on
// its current host; the old one redirects across origins, which is refused.
func TestOpenCitationsIndexRequestURLs(t *testing.T) {
	withBase(t, &collectionGapsOpenCitationsBase, openCitationsIndexBase)
	const doi = "10.1186/1756-8722-6-59"

	refs := &openCitationsURLRecorder{body: `[{"oci":"x","citing":"10.1186/1756-8722-6-59","cited":"10.1/cited","creation":"2013","timespan":"P1Y","journal_sc":"no","author_sc":"no"}]`}
	got, err := fetchCOCIReferenceDOIs(context.Background(), &http.Client{Transport: refs}, doi, nil)
	if err != nil || len(got) != 1 || got[0] != "10.1/cited" {
		t.Fatalf("references = %v err = %v, want the cited DOI", got, err)
	}
	if want := "https://api.opencitations.net/index/v1/references/10.1186%2F1756-8722-6-59"; refs.only(t) != want {
		t.Fatalf("references URL = %q, want %q", refs.only(t), want)
	}

	cites := &openCitationsURLRecorder{body: `[{"oci":"y","citing":"10.1/citing","cited":"10.1186/1756-8722-6-59"}]`}
	got, err = fetchCOCICitationDOIs(context.Background(), &http.Client{Transport: cites}, doi, nil)
	if err != nil || len(got) != 1 || got[0] != "10.1/citing" {
		t.Fatalf("citations = %v err = %v, want the citing DOI", got, err)
	}
	if want := "https://api.opencitations.net/index/v1/citations/10.1186%2F1756-8722-6-59"; cites.only(t) != want {
		t.Fatalf("citations URL = %q, want %q", cites.only(t), want)
	}
}

// The enrich DOI-registration check calls /metadata on the same API.
func TestEnrichOpenCitationsRegistrationRequestURL(t *testing.T) {
	withBase(t, &enrichOpenCitationsBase, openCitationsIndexBase)
	rec := &openCitationsURLRecorder{body: `[{"doi":"10.1/x","title":"T"}]`}
	s := testEnrichSession(&http.Client{Transport: rec})
	registered, err := resolveDOIRegisteredViaOpenCitations(context.Background(), s, "10.1/x")
	if err != nil || !registered {
		t.Fatalf("registered = %v err = %v, want registered", registered, err)
	}
	if want := "https://api.opencitations.net/index/v1/metadata/10.1%2Fx"; rec.only(t) != want {
		t.Fatalf("metadata URL = %q, want %q", rec.only(t), want)
	}
}
