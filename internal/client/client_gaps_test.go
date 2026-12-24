// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// covers client do, retry, cache, sanitization, and cache-key behavior.

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zotio/internal/config"
)

type clientRoundTripFunc func(*http.Request) (*http.Response, error)

func (f clientRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func clientTestNewClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	c := New(&config.Config{BaseURL: baseURL}, 5*time.Second, 0)
	c.BaseURL = baseURL
	return c
}

func TestNewClientsReuseIdleConnection(t *testing.T) {
	var addresses []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addresses = append(addresses, r.RemoteAddr)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	for range 2 {
		c := clientTestNewClient(t, server.URL)
		c.NoCache = true
		if _, err := c.Get("/items", nil); err != nil {
			t.Fatalf("GET items: %v", err)
		}
	}
	if len(addresses) != 2 || addresses[0] != addresses[1] {
		t.Fatalf("request connections = %v, want one reused connection", addresses)
	}
}

func TestDoReturnsSuccessBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ok" {
			t.Errorf("path = %q, want /ok", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	c := clientTestNewClient(t, server.URL)
	got, status, err := c.do(context.Background(), http.MethodGet, "/ok", nil, nil, nil)
	if err != nil {
		t.Fatalf("do returned error: %v", err)
	}
	if status != http.StatusCreated {
		t.Fatalf("status = %d, want %d", status, http.StatusCreated)
	}
	if !bytes.Equal(got, []byte(`{"ok":true}`)) {
		t.Fatalf("body = %s, want %s", got, `{"ok":true}`)
	}
}

func TestDoClientErrorReturnsAPIErrorWithoutRetry(t *testing.T) {
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		http.Error(w, "missing", http.StatusNotFound)
	}))
	defer server.Close()

	c := clientTestNewClient(t, server.URL)
	_, status, err := c.do(context.Background(), http.MethodGet, "/missing", nil, nil, nil)
	if err == nil {
		t.Fatal("do returned nil error for 404")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error type = %T, want *APIError", err)
	}
	if status != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", status, http.StatusNotFound)
	}
	if apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("APIError.StatusCode = %d, want %d", apiErr.StatusCode, http.StatusNotFound)
	}
	if apiErr.Method != http.MethodGet || apiErr.Path != "/missing" {
		t.Fatalf("APIError request = %s %s, want GET /missing", apiErr.Method, apiErr.Path)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("server hits = %d, want 1", got)
	}
}

func TestDoRetriesServerErrorThenSucceeds(t *testing.T) {
	restore := SetRetryBackoffBaseForTest(time.Millisecond)
	t.Cleanup(restore)
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) == 1 {
			http.Error(w, "try again", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"retried":true}`))
	}))
	defer server.Close()

	c := clientTestNewClient(t, server.URL)
	got, status, err := c.do(context.Background(), http.MethodGet, "/retry", nil, nil, nil)
	if err != nil {
		t.Fatalf("do returned error after retry: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status = %d, want %d", status, http.StatusOK)
	}
	if !bytes.Equal(got, []byte(`{"retried":true}`)) {
		t.Fatalf("body = %s, want retry success body", got)
	}
	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Fatalf("server hits = %d, want 2", got)
	}
}

func TestGetCachesAndMutationInvalidatesCache(t *testing.T) {
	var getHits int32
	var mutationHits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			count := atomic.AddInt32(&getHits, 1)
			_, _ = w.Write([]byte(`{"version":` + strconv.Itoa(int(count)) + `}`))
		case http.MethodPost:
			atomic.AddInt32(&mutationHits, 1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"mutated":true}`))
		default:
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	c := clientTestNewClient(t, server.URL)
	c.cacheDir = t.TempDir()
	params := map[string]string{"q": "one"}

	first, err := c.Get("/items", params)
	if err != nil {
		t.Fatalf("first Get returned error: %v", err)
	}
	second, err := c.Get("/items", params)
	if err != nil {
		t.Fatalf("second Get returned error: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("cached body = %s, want first body %s", second, first)
	}
	if got := atomic.LoadInt32(&getHits); got != 1 {
		t.Fatalf("GET hits before mutation = %d, want 1", got)
	}

	if _, _, err := c.Post("/items", map[string]string{"title": "new"}); err != nil {
		t.Fatalf("Post returned error: %v", err)
	}
	if got := atomic.LoadInt32(&mutationHits); got != 1 {
		t.Fatalf("mutation hits = %d, want 1", got)
	}

	third, err := c.Get("/items", params)
	if err != nil {
		t.Fatalf("third Get returned error: %v", err)
	}
	if bytes.Equal(third, first) {
		t.Fatalf("third body = %s, want a refreshed response after mutation", third)
	}
	if got := atomic.LoadInt32(&getHits); got != 2 {
		t.Fatalf("GET hits after mutation = %d, want 2", got)
	}
}

func TestSanitizeJSONResponse(t *testing.T) {
	clean := []byte(`{"items":[1]}`)
	if got := sanitizeJSONResponse(clean); !bytes.Equal(got, clean) {
		t.Fatalf("clean JSON sanitized to %q, want unchanged %q", got, clean)
	}
	if got := sanitizeJSONResponse(sanitizeJSONResponse(clean)); !bytes.Equal(got, clean) {
		t.Fatalf("sanitize is not idempotent for clean JSON: got %q", got)
	}

	cases := []struct {
		name string
		in   []byte
		want []byte
	}{
		{name: "bom and xssi newline", in: []byte("\xEF\xBB\xBF)]}'\n \t\r\n{\"ok\":true}"), want: []byte(`{"ok":true}`)},
		{name: "xssi without newline", in: []byte(")]}'   {\"ok\":true}"), want: []byte(`{"ok":true}`)},
		{name: "angular prefix", in: []byte("{}&& \n[1]"), want: []byte(`[1]`)},
		{name: "for loop prefix", in: []byte("for(;;);\t{\"x\":1}"), want: []byte(`{"x":1}`)},
		{name: "while loop prefix", in: []byte("while(1);\r\nnull"), want: []byte(`null`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeJSONResponse(tc.in); !bytes.Equal(got, tc.want) {
				t.Fatalf("sanitizeJSONResponse(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestCacheKeyDeterministicAndVaries(t *testing.T) {
	c := clientTestNewClient(t, "http://example.test")
	params := map[string]string{"b": "2", "a": "1"}
	reordered := map[string]string{"a": "1", "b": "2"}

	first := c.cacheKey("/items", params, nil)
	if second := c.cacheKey("/items", params, nil); second != first {
		t.Fatalf("cacheKey is not deterministic: %q then %q", first, second)
	}
	if got := c.cacheKey("/items", reordered, nil); got != first {
		t.Fatalf("cacheKey depends on map iteration/order: %q vs %q", got, first)
	}
	if got := c.cacheKey("/other", params, nil); got == first {
		t.Fatal("cacheKey did not change when path changed")
	}
	if got := c.cacheKey("/items", map[string]string{"a": "1", "b": "3"}, nil); got == first {
		t.Fatal("cacheKey did not change when params changed")
	}
	headers := map[string]string{"X-B": "2", "X-A": "1"}
	reorderedHeaders := map[string]string{"X-A": "1", "X-B": "2"}
	withHeaders := c.cacheKey("/items", params, headers)
	if got := c.cacheKey("/items", params, reorderedHeaders); got != withHeaders {
		t.Fatalf("cacheKey depends on header map iteration/order: %q vs %q", got, withHeaders)
	}
	if withHeaders == first {
		t.Fatal("cacheKey did not change when headers were added")
	}
	if got := c.cacheKey("/items", params, map[string]string{"X-A": "changed", "X-B": "2"}); got == withHeaders {
		t.Fatal("cacheKey did not change when header value changed")
	}
}

func TestReadCacheHonorsFreshness(t *testing.T) {
	c := clientTestNewClient(t, "http://example.test")
	c.cacheDir = t.TempDir()
	params := map[string]string{"q": "cache"}
	want := []byte(`{"cached":true}`)

	// writeCache was a deleted wrapper around writeCacheAtGeneration; this
	// test now drives the live atom directly so the freshness assertions
	// defend real behavior.
	gen, err := c.cacheGenerationSnapshot("items")
	if err != nil {
		t.Fatalf("cacheGenerationSnapshot: %v", err)
	}
	if err := c.writeCacheAtGeneration(gen, "/items", params, nil, want); err != nil {
		t.Fatalf("writeCacheAtGeneration: %v", err)
	}
	got, ok := c.readCache(gen, "/items", params, nil)
	if !ok {
		t.Fatal("readCache missed immediately after writeCacheAtGeneration")
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("cached body = %s, want %s", got, want)
	}

	cacheFile := c.cacheFilePath("items", "/items", params, nil)
	old := time.Now().Add(-6 * time.Minute)
	if err := os.Chtimes(cacheFile, old, old); err != nil {
		t.Fatalf("aging cache file: %v", err)
	}
	if got, ok := c.readCache(gen, "/items", params, nil); ok {
		t.Fatalf("readCache hit expired cache with body %s", got)
	}
	// Expiry is a miss, not a delete: the refetch that follows a miss replaces
	// the stale entry atomically.
	refreshed := []byte(`{"cached":"again"}`)
	if err := c.writeCacheAtGeneration(gen, "/items", params, nil, refreshed); err != nil {
		t.Fatalf("rewrite expired entry: %v", err)
	}
	if got, ok := c.readCache(gen, "/items", params, nil); !ok || !bytes.Equal(got, refreshed) {
		t.Fatalf("readCache after rewrite = (%s, %v), want %s", got, ok, refreshed)
	}
}

func TestReadCacheTreatsFutureStampAsExpired(t *testing.T) {
	c := clientTestNewClient(t, "http://example.test")
	c.cacheDir = t.TempDir()
	params := map[string]string{"q": "cache"}
	gen, err := c.cacheGenerationSnapshot("items")
	if err != nil {
		t.Fatalf("cacheGenerationSnapshot: %v", err)
	}
	if err := c.writeCacheAtGeneration(gen, "/items", params, nil, []byte(`{"cached":true}`)); err != nil {
		t.Fatalf("writeCacheAtGeneration: %v", err)
	}
	// The clock stepped back after the write, so the entry is stamped ahead.
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(c.cacheFilePath("items", "/items", params, nil), future, future); err != nil {
		t.Fatalf("stamping cache file: %v", err)
	}
	if got, ok := c.readCache(gen, "/items", params, nil); ok {
		t.Fatalf("readCache hit a future-stamped entry with body %s", got)
	}
}

func TestCheckRedirectRequiresSameOrigin(t *testing.T) {
	initial := &http.Request{URL: &url.URL{Scheme: "https", Host: "example.test"}}
	tests := []struct {
		name    string
		target  *url.URL
		wantErr bool
	}{
		{name: "same origin", target: &url.URL{Scheme: "HTTPS", Host: "Example.test:443"}},
		{name: "scheme change", target: &url.URL{Scheme: "http", Host: "example.test:443"}, wantErr: true},
		{name: "hostname change", target: &url.URL{Scheme: "https", Host: "other.test"}, wantErr: true},
		{name: "effective port change", target: &url.URL{Scheme: "https", Host: "example.test:444"}, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := &http.Request{URL: tc.target, Header: make(http.Header)}
			req.Header.Set("Zotero-API-Key", "secret")
			req.Header.Set("Zotero-API-Version", "3")

			err := checkRedirect(req, []*http.Request{initial})
			if tc.wantErr && err == nil {
				t.Fatal("checkRedirect returned nil, want cross-origin rejection")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("checkRedirect returned error: %v", err)
			}
			if !tc.wantErr {
				if got := req.Header.Get("Zotero-API-Key"); got != "secret" {
					t.Fatalf("Zotero-API-Key = %q, want retained", got)
				}
				if got := req.Header.Get("Zotero-API-Version"); got != "3" {
					t.Fatalf("Zotero-API-Version = %q, want retained", got)
				}
			}
		})
	}
}

func TestSameOriginRedirectsRetainHeadersAndMutationBodies(t *testing.T) {
	tests := []struct {
		name   string
		method string
		status int
		body   any
	}{
		{name: "GET", method: http.MethodGet, status: http.StatusFound},
		{name: "POST 307", method: http.MethodPost, status: http.StatusTemporaryRedirect, body: map[string]string{"title": "redirect-safe"}},
		{name: "POST 308", method: http.MethodPost, status: http.StatusPermanentRedirect, body: map[string]string{"title": "redirect-safe"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var callerRedirects int32
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/start":
					http.Redirect(w, r, server.URL+"/target", tc.status)
				case "/target":
					if r.Method != tc.method {
						t.Errorf("redirected method = %s, want %s", r.Method, tc.method)
					}
					if got := r.Header.Get("Zotero-API-Version"); got != "3" {
						t.Errorf("redirected Zotero-API-Version = %q, want 3", got)
					}
					if tc.body != nil {
						var got map[string]string
						if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
							t.Errorf("decoding redirected body: %v", err)
						} else if got["title"] != "redirect-safe" {
							t.Errorf("redirected body title = %q, want redirect-safe", got["title"])
						}
					}
					_, _ = w.Write([]byte(`{"ok":true}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			c := clientTestNewClient(t, server.URL)
			c.HTTPClient = &http.Client{
				Timeout: 5 * time.Second,
				CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
					atomic.AddInt32(&callerRedirects, 1)
					return nil
				},
			}
			c.NoCache = true
			c.Config.Headers = map[string]string{"Zotero-API-Version": "3"}
			got, status, _, err := c.doRequest(context.Background(), tc.method, "/start", nil, tc.body, nil)
			if err != nil {
				t.Fatalf("doRequest returned error: %v", err)
			}
			if status != http.StatusOK {
				t.Fatalf("status = %d, want %d", status, http.StatusOK)
			}
			if !bytes.Equal(got, []byte(`{"ok":true}`)) {
				t.Fatalf("body = %s, want redirect success body", got)
			}
			if got := atomic.LoadInt32(&callerRedirects); got != 1 {
				t.Fatalf("caller redirect callback calls = %d, want 1", got)
			}
		})
	}
}

func TestCrossOriginRedirectsNeverReachTarget(t *testing.T) {
	t.Cleanup(SetRetryBackoffBaseForTest(time.Millisecond))
	tests := []struct {
		name   string
		method string
		status int
		body   any
	}{
		{name: "GET", method: http.MethodGet, status: http.StatusFound},
		{name: "POST 307", method: http.MethodPost, status: http.StatusTemporaryRedirect, body: map[string]string{"title": "must-not-leak"}},
		{name: "POST 308", method: http.MethodPost, status: http.StatusPermanentRedirect, body: map[string]string{"title": "must-not-leak"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var targetHits int32
			var callerRedirects int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&targetHits, 1)
				_, _ = w.Write([]byte(`{"leaked":true}`))
			}))
			defer target.Close()

			source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+"/connector", tc.status)
			}))
			defer source.Close()

			c := clientTestNewClient(t, source.URL)
			c.HTTPClient = &http.Client{
				CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
					atomic.AddInt32(&callerRedirects, 1)
					return nil
				},
			}
			c.NoCache = true
			_, _, _, err := c.doRequest(context.Background(), tc.method, "/start", nil, tc.body, nil)
			if err == nil {
				t.Fatal("doRequest returned nil, want cross-origin redirect rejection")
			}
			if got := atomic.LoadInt32(&targetHits); got != 0 {
				t.Fatalf("cross-origin target requests = %d, want 0", got)
			}
			if got := atomic.LoadInt32(&callerRedirects); got != 0 {
				t.Fatalf("caller redirect callback calls = %d, want 0 before mandatory rejection", got)
			}
		})
	}
}

func TestCallerRedirectURLMutationRechecksSameOrigin(t *testing.T) {
	t.Run("cross-origin mutation rejected", func(t *testing.T) {
		var targetHits int32
		var targetBody string
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&targetHits, 1)
			body, _ := io.ReadAll(r.Body)
			targetBody = string(body)
			_, _ = w.Write([]byte(`{"leaked":true}`))
		}))
		defer target.Close()

		var source *httptest.Server
		source = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, source.URL+"/original-target", http.StatusTemporaryRedirect)
		}))
		defer source.Close()

		mutatedURL, err := url.Parse(target.URL + "/escaped")
		if err != nil {
			t.Fatalf("parsing cross-origin mutation URL: %v", err)
		}
		var callerRedirects int32
		c := clientTestNewClient(t, source.URL)
		c.NoCache = true
		c.HTTPClient = &http.Client{
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				atomic.AddInt32(&callerRedirects, 1)
				req.URL = mutatedURL
				via[0].URL = mutatedURL
				return nil
			},
		}

		_, _, _, err = c.doRequest(context.Background(), http.MethodPost, "/start", nil, map[string]string{"title": "must-not-leave-origin"}, nil)
		if err == nil {
			t.Fatal("doRequest returned nil, want mutated cross-origin redirect rejection")
		}
		if got := atomic.LoadInt32(&callerRedirects); got == 0 {
			t.Fatal("caller redirect callback was not invoked")
		}
		if got := atomic.LoadInt32(&targetHits); got != 0 {
			t.Fatalf("mutated cross-origin target requests = %d, want 0", got)
		}
		if targetBody != "" {
			t.Fatalf("mutation body left origin: %q", targetBody)
		}
	})

	t.Run("same-origin mutation allowed", func(t *testing.T) {
		var targetHits int32
		var receivedTitle string
		var source *httptest.Server
		source = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/start":
				http.Redirect(w, r, source.URL+"/original-target", http.StatusTemporaryRedirect)
			case "/mutated-target":
				atomic.AddInt32(&targetHits, 1)
				var body map[string]string
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decoding same-origin mutation body: %v", err)
				}
				receivedTitle = body["title"]
				_, _ = w.Write([]byte(`{"ok":true}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer source.Close()

		mutatedURL, err := url.Parse(source.URL + "/mutated-target")
		if err != nil {
			t.Fatalf("parsing same-origin mutation URL: %v", err)
		}
		var callerRedirects int32
		c := clientTestNewClient(t, source.URL)
		c.NoCache = true
		c.HTTPClient = &http.Client{
			CheckRedirect: func(req *http.Request, _ []*http.Request) error {
				atomic.AddInt32(&callerRedirects, 1)
				req.URL = mutatedURL
				return nil
			},
		}

		got, status, _, err := c.doRequest(context.Background(), http.MethodPost, "/start", nil, map[string]string{"title": "same-origin-body"}, nil)
		if err != nil {
			t.Fatalf("doRequest returned error: %v", err)
		}
		if status != http.StatusOK {
			t.Fatalf("status = %d, want %d", status, http.StatusOK)
		}
		if !bytes.Equal(got, []byte(`{"ok":true}`)) {
			t.Fatalf("body = %s, want same-origin mutation response", got)
		}
		if got := atomic.LoadInt32(&callerRedirects); got != 1 {
			t.Fatalf("caller redirect callback calls = %d, want 1", got)
		}
		if got := atomic.LoadInt32(&targetHits); got != 1 {
			t.Fatalf("same-origin mutated target requests = %d, want 1", got)
		}
		if receivedTitle != "same-origin-body" {
			t.Fatalf("same-origin mutation body title = %q, want same-origin-body", receivedTitle)
		}
	})
}

func TestCallerErrUseLastResponseStillRejectsFinalRedirect(t *testing.T) {
	var targetHits int32
	var callerRedirects int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, server.URL+"/target", http.StatusTemporaryRedirect)
		case "/target":
			atomic.AddInt32(&targetHits, 1)
			_, _ = w.Write([]byte(`{"unexpected":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	c := clientTestNewClient(t, server.URL)
	c.NoCache = true
	c.HTTPClient = &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			atomic.AddInt32(&callerRedirects, 1)
			return http.ErrUseLastResponse
		},
	}

	_, status, _, err := c.doRequest(context.Background(), http.MethodPost, "/start", nil, map[string]string{"title": "stay"}, nil)
	if err == nil {
		t.Fatal("doRequest returned nil for final 307 response")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error type = %T, want *APIError", err)
	}
	if status != http.StatusTemporaryRedirect || apiErr.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("redirect status = %d (APIError %d), want 307", status, apiErr.StatusCode)
	}
	if got := atomic.LoadInt32(&callerRedirects); got != 1 {
		t.Fatalf("caller redirect callback calls = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&targetHits); got != 0 {
		t.Fatalf("redirect target requests = %d, want 0", got)
	}
}

func TestRequestBoundaryPreservesInjectedTransportTimeoutAndJar(t *testing.T) {
	baseURL, err := url.Parse("https://example.test")
	if err != nil {
		t.Fatalf("parsing base URL: %v", err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("creating cookie jar: %v", err)
	}
	jar.SetCookies(baseURL, []*http.Cookie{{
		Name:     "session",
		Value:    "preserved",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}})

	var transportCalls int32
	transport := clientRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		atomic.AddInt32(&transportCalls, 1)
		if got := req.Header.Get("Cookie"); got != "session=preserved" {
			t.Errorf("Cookie header = %q, want injected jar cookie", got)
		}
		deadline, ok := req.Context().Deadline()
		if !ok {
			t.Error("request context has no deadline from injected client timeout")
		} else if remaining := time.Until(deadline); remaining <= 0 || remaining > 2*time.Second {
			t.Errorf("request deadline remaining = %s, want within injected 2s timeout", remaining)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
			Request:    req,
		}, nil
	})

	injected := &http.Client{Transport: transport, Timeout: 2 * time.Second, Jar: jar}
	c := clientTestNewClient(t, baseURL.String())
	c.NoCache = true
	c.HTTPClient = injected
	got, status, _, err := c.doRequest(context.Background(), http.MethodGet, "/items", nil, nil, nil)
	if err != nil {
		t.Fatalf("doRequest returned error: %v", err)
	}
	if status != http.StatusOK || !bytes.Equal(got, []byte(`{"ok":true}`)) {
		t.Fatalf("response = status %d body %s, want 200 success", status, got)
	}
	if got := atomic.LoadInt32(&transportCalls); got != 1 {
		t.Fatalf("injected transport calls = %d, want 1", got)
	}
	if c.HTTPClient != injected || injected.Timeout != 2*time.Second || injected.Jar != jar {
		t.Fatal("request boundary mutated the injected HTTP client")
	}
}

func TestGetWithHeadersCacheKeyIncludesHeaders(t *testing.T) {
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit := atomic.AddInt32(&hits, 1)
		payload, _ := json.Marshal(map[string]any{"variant": r.Header.Get("X-Zotio-Variant"), "hit": hit})
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	c := clientTestNewClient(t, server.URL)
	c.cacheDir = t.TempDir()
	params := map[string]string{"q": "same"}

	first, err := c.GetWithHeaders("/items", params, map[string]string{"X-Zotio-Variant": "one"})
	if err != nil {
		t.Fatalf("first GetWithHeaders returned error: %v", err)
	}
	second, err := c.GetWithHeaders("/items", params, map[string]string{"X-Zotio-Variant": "two"})
	if err != nil {
		t.Fatalf("second GetWithHeaders returned error: %v", err)
	}
	if bytes.Equal(first, second) {
		t.Fatalf("second response = %s, want distinct response for different request headers", second)
	}
	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Fatalf("server hits = %d, want 2 for different request headers", got)
	}
}

func TestConditionalWritesDoNotRetryAmbiguousTransportFailures(t *testing.T) {
	for header, value := range map[string]string{
		"If-Unmodified-Since-Version": "42",
		"If-Match":                    `"item-etag"`,
		"If-None-Match":               "*",
	} {
		t.Run(header, func(t *testing.T) {
			var calls int32
			transport := clientRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if atomic.AddInt32(&calls, 1) == 1 {
					return nil, errors.New("response lost after commit")
				}
				return &http.Response{
					StatusCode: http.StatusPreconditionFailed,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("precondition failed")),
					Request:    req,
				}, nil
			})

			c := clientTestNewClient(t, "https://example.test")
			c.NoCache = true
			c.HTTPClient = &http.Client{Transport: transport}
			_, status, _, err := c.doRequest(
				context.Background(),
				http.MethodPatch,
				"/items/ITEM0001",
				nil,
				map[string]any{"title": "updated"},
				map[string]string{header: value},
			)
			if err == nil {
				t.Fatal("doRequest returned nil after the response was lost")
			}
			if status != 0 {
				t.Fatalf("status = %d, want 0 from the original transport failure", status)
			}
			var apiErr *APIError
			if errors.As(err, &apiErr) {
				t.Fatalf("error = %v, want the original ambiguous transport failure, not a replay conflict", err)
			}
			if !strings.Contains(err.Error(), "response lost after commit") {
				t.Fatalf("error = %q, want the original transport failure", err)
			}
			if got := atomic.LoadInt32(&calls); got != 1 {
				t.Fatalf("transport calls = %d, want 1; replaying the stale precondition can create a false conflict", got)
			}
		})
	}
}

func TestConditionalWriteDoesNotRetryAmbiguousServerError(t *testing.T) {
	restore := SetRetryBackoffBaseForTest(time.Millisecond)
	t.Cleanup(restore)

	var calls int32
	transport := clientRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		status := http.StatusInternalServerError
		body := "response lost after commit"
		if atomic.AddInt32(&calls, 1) > 1 {
			status = http.StatusPreconditionFailed
			body = "precondition failed"
		}
		return &http.Response{
			StatusCode: status,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})

	c := clientTestNewClient(t, "https://example.test")
	c.NoCache = true
	c.HTTPClient = &http.Client{Transport: transport}
	_, status, _, err := c.doRequest(
		context.Background(),
		http.MethodPatch,
		"/items/ITEM0001",
		nil,
		map[string]any{"title": "updated"},
		map[string]string{"If-Unmodified-Since-Version": "42"},
	)
	if err == nil {
		t.Fatal("doRequest returned nil for HTTP 500")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error type = %T, want *APIError", err)
	}
	if status != http.StatusInternalServerError || apiErr.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d (APIError %d), want the original HTTP 500", status, apiErr.StatusCode)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("transport calls = %d, want 1; replaying the stale precondition can create a false conflict", got)
	}
}

// A clone aimed at a base the original never validated must not carry the API
// key or any configured header to that host. CloneForRead runs the same
// trusted-base validation as New, so an untrusted base falls back to the
// default and the untrusted host observes no request at all.
func TestCloneForReadUntrustedBaseSendsNoCredentials(t *testing.T) {
	type seenRequest struct {
		host          string
		zoteroAPIKey  string
		authorization string
		customToken   string
		apiVersion    string
	}
	var seen []seenRequest
	transport := clientRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		seen = append(seen, seenRequest{
			host:          req.URL.Host,
			zoteroAPIKey:  req.Header.Get("Zotero-API-Key"),
			authorization: req.Header.Get("Authorization"),
			customToken:   req.Header.Get("X-Custom-Token"),
			apiVersion:    req.Header.Get("Zotero-API-Version"),
		})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		}, nil
	})
	cfg := &config.Config{
		BaseURL:      "http://localhost:23119/api/users/0",
		ZoteroApiKey: "secret-key",
		Headers: map[string]string{
			"Authorization":      "Bearer custom-secret",
			"X-Custom-Token":     "custom-secret",
			"Zotero-API-Version": "3",
		},
	}
	c := New(cfg, 5*time.Second, 0)
	clone := c.CloneForRead("http://evil.example/api")
	if clone.BaseURL != defaultZoteroBaseURL {
		t.Fatalf("clone BaseURL = %q, want sanitized default %q", clone.BaseURL, defaultZoteroBaseURL)
	}
	clone.HTTPClient = &http.Client{Transport: transport}
	clone.NoCache = true
	if _, err := clone.Get("/items", nil); err != nil {
		t.Fatalf("clone Get returned error: %v", err)
	}
	if len(seen) != 1 {
		t.Fatalf("clone issued %d requests, want 1", len(seen))
	}
	got := seen[0]
	wantHost := mustParseURLHost(t, defaultZoteroBaseURL)
	if got.host != wantHost {
		t.Errorf("clone request host = %q, want sanitized default base host %q", got.host, wantHost)
	}
	if got.zoteroAPIKey != "" {
		t.Errorf("untrusted-bound request carried Zotero-API-Key %q, want none", got.zoteroAPIKey)
	}
	if got.authorization != "" {
		t.Errorf("untrusted-bound request carried Authorization %q, want none", got.authorization)
	}
	if got.customToken != "" {
		t.Errorf("untrusted-bound request carried X-Custom-Token %q, want none", got.customToken)
	}
	// The non-secret protocol allowlist still merges on the loopback plane.
	if got.apiVersion != "3" {
		t.Errorf("loopback-bound request Zotero-API-Version = %q, want 3", got.apiVersion)
	}
}

// A base the sanitiser accepts but which is not the Web API (an http loopback
// server standing in for the local desktop plane) must receive no API key and
// no secret-bearing configured header. Only the non-secret protocol allowlist
// goes out there.
func TestLoopbackBaseReceivesNoCredentials(t *testing.T) {
	var gotKey, gotAuth, gotCustom, gotVersion string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("Zotero-API-Key")
		gotAuth = r.Header.Get("Authorization")
		gotCustom = r.Header.Get("X-Custom-Token")
		gotVersion = r.Header.Get("Zotero-API-Version")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	cfg := &config.Config{
		BaseURL:      server.URL,
		ZoteroApiKey: "secret-key",
		Headers: map[string]string{
			"Authorization":      "Bearer custom-secret",
			"X-Custom-Token":     "custom-secret",
			"Zotero-API-Version": "3",
		},
	}
	c := New(cfg, 5*time.Second, 0)
	if c.BaseURL != server.URL {
		t.Fatalf("client BaseURL = %q, want accepted loopback base %q", c.BaseURL, server.URL)
	}
	c.NoCache = true
	if _, err := c.Get("/items", nil); err != nil {
		t.Fatalf("loopback Get returned error: %v", err)
	}
	if gotKey != "" {
		t.Errorf("loopback-bound request carried Zotero-API-Key %q, want none", gotKey)
	}
	if gotAuth != "" {
		t.Errorf("loopback-bound request carried Authorization %q, want none", gotAuth)
	}
	if gotCustom != "" {
		t.Errorf("loopback-bound request carried X-Custom-Token %q, want none", gotCustom)
	}
	if gotVersion != "3" {
		t.Errorf("loopback-bound request Zotero-API-Version = %q, want 3", gotVersion)
	}
}

// A trailing-dot Web API base ("https://api.zotero.org.") is trusted by the
// sanitiser, so it must also be trusted by the per-request auth gate: the
// request has to carry the API key rather than 403 on a missing credential.
func TestTrailingDotWebAPIBaseReceivesAPIKey(t *testing.T) {
	u, err := url.Parse("https://api.zotero.org./users/0")
	if err != nil {
		t.Fatalf("parsing trailing-dot base: %v", err)
	}
	if !trustedZoteroBaseURL(u) {
		t.Fatalf("trailing-dot base not trusted by the sanitiser")
	}
	if !shouldSendZoteroAuth(u) {
		t.Fatalf("trailing-dot base trusted by the sanitiser but rejected by the auth gate")
	}
	var gotKey string
	transport := clientRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotKey = req.Header.Get("Zotero-API-Key")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		}, nil
	})
	cfg := &config.Config{
		BaseURL:      "https://api.zotero.org./users/0",
		ZoteroApiKey: "secret-key",
	}
	c := New(cfg, 5*time.Second, 0)
	if c.BaseURL != "https://api.zotero.org./users/0" {
		t.Fatalf("client BaseURL = %q, want the accepted trailing-dot base kept", c.BaseURL)
	}
	c.HTTPClient = &http.Client{Transport: transport}
	c.NoCache = true
	if _, err := c.Get("/items", nil); err != nil {
		t.Fatalf("trailing-dot Get returned error: %v", err)
	}
	if gotKey != "secret-key" {
		t.Errorf("trailing-dot request Zotero-API-Key = %q, want the configured key", gotKey)
	}
}

func mustParseURLHost(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parsing base URL %q: %v", raw, err)
	}
	return u.Host
}
