// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// connector client request-contract tests.

package connector

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type trackedReadCloser struct {
	io.Reader
	closed atomic.Bool
}

func (r *trackedReadCloser) Close() error {
	r.closed.Store(true)
	return nil
}

func TestConnectorSaveItemsRequest(t *testing.T) {
	t.Parallel()

	seen := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = true
		if r.URL.Path != "/connector/saveItems" {
			t.Errorf("path = %s", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
			http.Error(w, "unexpected method", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("X-Zotero-Connector-API-Version"); got != "3" {
			t.Errorf("api version = %q", got)
			http.Error(w, "unexpected api version", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("content-type = %q", got)
			http.Error(w, "unexpected content-type", http.StatusBadRequest)
			return
		}
		var body struct {
			SessionID string           `json:"sessionID"`
			URI       string           `json:"uri"`
			Items     []map[string]any `json:"items"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		if body.SessionID != "session" || body.URI != "https://doi.org/10.test/foo" {
			t.Errorf("unexpected body metadata: %+v", body)
			http.Error(w, "unexpected body metadata", http.StatusBadRequest)
			return
		}
		if len(body.Items) != 1 || body.Items[0]["id"] != "connector-key" {
			t.Errorf("items missing connector id: %+v", body.Items)
			http.Error(w, "items missing connector id", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	c := New(server.URL+"/connector", time.Second)
	if err := c.SaveItems(context.Background(), "session", "https://doi.org/10.test/foo", []map[string]any{{"id": "connector-key", "itemType": "journalArticle"}}); err != nil {
		t.Fatalf("SaveItems returned error: %v", err)
	}
	if !seen {
		t.Fatal("server did not receive request")
	}
}
func TestConnectorSaveItemsBareCreateUsesValidURI(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			URI   string           `json:"uri"`
			Items []map[string]any `json:"items"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		if body.URI != "https://zotero.org/" {
			t.Errorf("bare create uri = %q, want valid synthetic URI", body.URI)
			http.Error(w, "unexpected uri", http.StatusBadRequest)
			return
		}
		if len(body.Items) != 1 || body.Items[0]["id"] != "connector-key" ||
			body.Items[0]["itemType"] != "journalArticle" {
			t.Errorf("unexpected bare create item: %+v", body.Items)
			http.Error(w, "unexpected item", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	c := New(server.URL+"/connector", time.Second)
	if err := c.SaveItems(context.Background(), "session", "", []map[string]any{{
		"id": "connector-key", "itemType": "journalArticle",
	}}); err != nil {
		t.Fatalf("SaveItems returned error: %v", err)
	}
}

func TestConnectorRefusesRedirects(t *testing.T) {
	t.Parallel()

	var targetRequests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetRequests.Add(1)
	}))
	defer target.Close()

	connector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/connector/ping":
			if r.Method != http.MethodGet {
				t.Errorf("ping method = %s", r.Method)
			}
			http.Redirect(w, r, target.URL+"/get-target", http.StatusFound)
		case "/connector/saveItems":
			if r.Method != http.MethodPost {
				t.Errorf("saveItems method = %s", r.Method)
			}
			if got := r.Header.Get("X-Zotero-Connector-API-Version"); got != defaultAPIVersion {
				t.Errorf("api version = %q", got)
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read saveItems body: %v", err)
			} else if !strings.Contains(string(body), `"sessionID":"session"`) {
				t.Errorf("saveItems body = %q", body)
			}
			http.Redirect(w, r, target.URL+"/post-target", http.StatusTemporaryRedirect)
		default:
			t.Errorf("unexpected connector path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer connector.Close()

	timeout := 2 * time.Second
	client := New(connector.URL+"/connector", timeout)
	if client.HTTP.Timeout != timeout {
		t.Fatalf("client timeout = %s", client.HTTP.Timeout)
	}

	if err := client.Ping(context.Background()); err == nil || !strings.Contains(err.Error(), "redirects are disabled") {
		t.Fatalf("Ping redirect error = %v", err)
	}
	if got := targetRequests.Load(); got != 0 {
		t.Fatalf("target requests after GET redirect = %d", got)
	}

	err := client.SaveItems(context.Background(), "session", "https://example.test/item", []map[string]any{{"id": "connector-key"}})
	if err == nil || !strings.Contains(err.Error(), "redirects are disabled") {
		t.Fatalf("SaveItems redirect error = %v", err)
	}
	if got := targetRequests.Load(); got != 0 {
		t.Fatalf("target requests after 307 POST redirect = %d", got)
	}
}

func TestConnectorInjectedClientRefusesRedirects(t *testing.T) {
	t.Parallel()

	var targetRequests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetRequests.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer target.Close()

	connector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/connector/ping":
			http.Redirect(w, r, target.URL+"/get-target", http.StatusFound)
		case "/connector/saveItems", "/connector/getRecognizedItem":
			http.Redirect(w, r, target.URL+"/post-target", http.StatusTemporaryRedirect)
		default:
			http.NotFound(w, r)
		}
	}))
	defer connector.Close()

	var injectedRedirectChecks atomic.Int32
	injected := &http.Client{
		Timeout: 2 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			injectedRedirectChecks.Add(1)
			return nil
		},
	}
	client := New(connector.URL+"/connector", time.Second)
	client.HTTP = injected

	if err := client.Ping(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "connector ping") ||
		!strings.Contains(err.Error(), "redirects are disabled") {
		t.Fatalf("Ping redirect error = %v", err)
	}
	if got := targetRequests.Load(); got != 0 {
		t.Fatalf("target requests after injected-client GET redirect = %d", got)
	}

	err := client.SaveItems(context.Background(), "session", "https://example.test/item", []map[string]any{{"id": "connector-key"}})
	if err == nil ||
		!strings.Contains(err.Error(), "connector saveItems") ||
		!strings.Contains(err.Error(), "redirects are disabled") {
		t.Fatalf("SaveItems redirect error = %v", err)
	}
	if got := targetRequests.Load(); got != 0 {
		t.Fatalf("target requests after injected-client 307 POST redirect = %d", got)
	}

	_, _, err = client.GetRecognizedItem(context.Background(), "session")
	if err == nil ||
		!strings.Contains(err.Error(), "connector getRecognizedItem") ||
		!strings.Contains(err.Error(), "redirects are disabled") {
		t.Fatalf("GetRecognizedItem redirect error = %v", err)
	}
	if got := targetRequests.Load(); got != 0 {
		t.Fatalf("target requests after long-poll 307 redirect = %d", got)
	}
	if got := injectedRedirectChecks.Load(); got != 0 {
		t.Fatalf("injected redirect policy called %d times", got)
	}
}

func TestConnectorNilHTTPRefusesRedirects(t *testing.T) {
	t.Parallel()

	var targetRequests atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetRequests.Add(1)
	}))
	defer target.Close()

	connector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer connector.Close()

	client := &Client{BaseURL: connector.URL + "/connector"}
	err := client.Ping(context.Background())
	if err == nil || !strings.Contains(err.Error(), "redirects are disabled") {
		t.Fatalf("Ping redirect error with nil HTTP client = %v", err)
	}
	if got := targetRequests.Load(); got != 0 {
		t.Fatalf("target requests with nil HTTP client = %d", got)
	}
}

func TestConnectorHTTPClientClonesAndPreservesConfiguration(t *testing.T) {
	t.Parallel()

	transport := &http.Transport{}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("create cookie jar: %v", err)
	}
	var injectedRedirectChecks atomic.Int32
	injected := &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			injectedRedirectChecks.Add(1)
			return nil
		},
		Jar:     jar,
		Timeout: 17 * time.Second,
	}

	client := &Client{HTTP: injected}
	got := client.httpClient()
	if got == injected {
		t.Fatal("httpClient returned the injected client instead of a clone")
	}
	if got.Transport != injected.Transport {
		t.Fatal("httpClient did not preserve transport")
	}
	if got.Jar != injected.Jar {
		t.Fatal("httpClient did not preserve cookie jar")
	}
	if got.Timeout != injected.Timeout {
		t.Fatalf("httpClient timeout = %s, want %s", got.Timeout, injected.Timeout)
	}
	if err := got.CheckRedirect(nil, nil); err == nil || !strings.Contains(err.Error(), "redirects are disabled") {
		t.Fatalf("cloned redirect policy error = %v", err)
	}
	if got := injectedRedirectChecks.Load(); got != 0 {
		t.Fatalf("injected redirect policy called %d times", got)
	}
	got.Timeout = 0
	if injected.Timeout != 17*time.Second {
		t.Fatalf("mutating clone changed injected timeout to %s", injected.Timeout)
	}
	if err := injected.CheckRedirect(nil, nil); err != nil {
		t.Fatalf("injected redirect policy changed: %v", err)
	}

	client.HTTP = nil
	defaultClone := client.httpClient()
	if defaultClone == http.DefaultClient {
		t.Fatal("httpClient returned http.DefaultClient instead of a clone")
	}
	if defaultClone.Transport != http.DefaultClient.Transport ||
		defaultClone.Jar != http.DefaultClient.Jar ||
		defaultClone.Timeout != http.DefaultClient.Timeout {
		t.Fatal("httpClient did not preserve default client configuration")
	}
	if err := defaultClone.CheckRedirect(nil, nil); err == nil || !strings.Contains(err.Error(), "redirects are disabled") {
		t.Fatalf("default clone redirect policy error = %v", err)
	}
}

func TestConnectorSaveAttachmentRequest(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/connector/saveAttachment" {
			t.Errorf("path = %s", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("X-Zotero-Connector-API-Version"); got != "3" {
			t.Errorf("api version = %q", got)
			http.Error(w, "unexpected api version", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("Content-Type"); got != "application/pdf" {
			t.Errorf("content-type = %q", got)
			http.Error(w, "unexpected content-type", http.StatusBadRequest)
			return
		}
		var meta struct {
			SessionID    string `json:"sessionID"`
			ParentItemID string `json:"parentItemID"`
			Title        string `json:"title"`
			URL          string `json:"url"`
		}
		if strings.Contains(r.Header.Get("X-Metadata"), "é") {
			t.Errorf("metadata header contains non-ASCII: %q", r.Header.Get("X-Metadata"))
			http.Error(w, "invalid metadata header", http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal([]byte(r.Header.Get("X-Metadata")), &meta); err != nil {
			t.Errorf("metadata JSON: %v", err)
			http.Error(w, "invalid metadata", http.StatusBadRequest)
			return
		}
		if meta.SessionID != "session" || meta.ParentItemID != "connector-key" || meta.Title != "Café\x7f PDF" || meta.URL != "https://example.test/source.pdf" {
			t.Errorf("metadata = %+v", meta)
			http.Error(w, "unexpected metadata", http.StatusBadRequest)
			return
		}
		if r.ContentLength != int64(len("%PDF-1.4")) {
			t.Errorf("Content-Length = %d, want %d", r.ContentLength, len("%PDF-1.4"))
			http.Error(w, "unexpected content length", http.StatusBadRequest)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		if string(data) != "%PDF-1.4" {
			t.Errorf("raw body = %q", string(data))
			http.Error(w, "unexpected body", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	c := New(server.URL+"/connector", time.Second)
	body := &trackedReadCloser{Reader: strings.NewReader("%PDF-1.4")}
	if err := c.SaveAttachment(context.Background(), "session", "connector-key", "Café\x7f PDF", "https://example.test/source.pdf", "application/pdf", body, int64(len("%PDF-1.4"))); err != nil {
		t.Fatalf("SaveAttachment returned error: %v", err)
	}
	if !body.closed.Load() {
		t.Fatal("SaveAttachment did not close the owned body")
	}
}

func TestConnectorSaveStandaloneAttachmentRequest(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/connector/saveStandaloneAttachment" {
			t.Errorf("path = %s", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("X-Zotero-Connector-API-Version"); got != "3" {
			t.Errorf("api version = %q", got)
			http.Error(w, "unexpected api version", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("Content-Type"); got != "application/pdf" {
			t.Errorf("content-type = %q", got)
			http.Error(w, "unexpected content-type", http.StatusBadRequest)
			return
		}
		var meta struct {
			SessionID string `json:"sessionID"`
			Title     string `json:"title"`
			URL       string `json:"url"`
		}
		if strings.Contains(r.Header.Get("X-Metadata"), "é") {
			t.Errorf("metadata header contains non-ASCII: %q", r.Header.Get("X-Metadata"))
			http.Error(w, "invalid metadata header", http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal([]byte(r.Header.Get("X-Metadata")), &meta); err != nil {
			t.Errorf("metadata JSON: %v", err)
			http.Error(w, "invalid metadata", http.StatusBadRequest)
			return
		}
		if meta.SessionID != "session" || meta.Title != "Café.pdf" || meta.URL != "https://example.test/paper.pdf" {
			t.Errorf("metadata = %+v", meta)
			http.Error(w, "unexpected metadata", http.StatusBadRequest)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		if string(data) != "%PDF-1.4" {
			t.Errorf("raw body = %q", string(data))
			http.Error(w, "unexpected body", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"canRecognize":true}`))
	}))
	defer server.Close()

	c := New(server.URL+"/connector", time.Second)
	canRecognize, err := c.SaveStandaloneAttachment(context.Background(), "session", "Café.pdf", "https://example.test/paper.pdf", "application/pdf", []byte("%PDF-1.4"))
	if err != nil {
		t.Fatalf("SaveStandaloneAttachment returned error: %v", err)
	}
	if !canRecognize {
		t.Fatal("SaveStandaloneAttachment did not report canRecognize")
	}
}

func TestConnectorGetRecognizedItem(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/connector/getRecognizedItem" {
			t.Errorf("path = %s", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		var body struct {
			SessionID string `json:"sessionID"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		if body.SessionID != "session" {
			t.Errorf("sessionID = %q", body.SessionID)
			http.Error(w, "unexpected sessionID", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"title":"Attention Is All You Need","itemType":"preprint"}`))
	}))
	defer server.Close()

	timeout := time.Second
	c := New(server.URL+"/connector", timeout)
	item, recognized, err := c.GetRecognizedItem(context.Background(), "session")
	if err != nil {
		t.Fatalf("GetRecognizedItem returned error: %v", err)
	}
	if !recognized || item.Title != "Attention Is All You Need" || item.ItemType != "preprint" {
		t.Fatalf("recognized item = %+v recognized=%v", item, recognized)
	}
	if c.HTTP.Timeout != timeout {
		t.Fatalf("client timeout changed to %s", c.HTTP.Timeout)
	}
}

func TestConnectorRecognitionRequiresCompleteEvidence(t *testing.T) {
	reply := func(body io.ReadCloser) *Client {
		c := New("http://connector.test", time.Second)
		c.HTTP.Transport = stubRoundTripper{resp: &http.Response{StatusCode: http.StatusOK, Body: body}}
		return c
	}
	const valid = `{"title":"Paper","itemType":"book"}`
	for _, body := range []string{"null", "{}", valid + ` {}`, valid + strings.Repeat(" ", 8192)} {
		c := reply(io.NopCloser(strings.NewReader(body)))
		if _, ok, err := c.GetRecognizedItem(t.Context(), "s"); ok || err == nil {
			t.Errorf("recognized reply %.50q: got %v, %v; want unknown recognition", body, ok, err)
		}
	}
	c := reply(&errAfterPartialReadCloser{data: []byte(valid), err: io.ErrUnexpectedEOF})
	if _, ok, err := c.GetRecognizedItem(t.Context(), "s"); ok || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("truncated transfer: got %v, %v; want the read error", ok, err)
	}
}

func TestConnectorReadsRejectMalformedListingsWithoutClaimingAWrite(t *testing.T) {
	client := func(body io.ReadCloser) *Client {
		c := New("http://connector.test", time.Second)
		c.HTTP.Transport = stubRoundTripper{resp: &http.Response{StatusCode: http.StatusOK, Body: body}}
		return c
	}
	for _, body := range []string{
		"null",
		`{"targets":[{"id":"L1"},null,{"id":"C7"}]}`,
		`{"libraryID":1,"targets":[{"id":"L1"},{"id":" L5"},{"id":"C7","name":"Reading","level":1}]}`,
	} {
		if _, err := client(io.NopCloser(strings.NewReader(body))).SelectedCollection(t.Context()); err == nil {
			t.Errorf("accepted an incomplete target tree: %s", body)
		}
	}
	for _, body := range []string{"null", `[null]`} {
		if _, err := client(io.NopCloser(strings.NewReader(body))).DetectTranslators(t.Context(), "https://example.test", ""); err == nil {
			t.Errorf("accepted a malformed translator listing: %s", body)
		}
	}
	c := client(&errAfterPartialReadCloser{data: []byte("{"), err: io.ErrUnexpectedEOF})
	if _, err := c.SelectedCollection(t.Context()); !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, ErrCommitted) {
		t.Errorf("target read = %v; want a read error without a committed write", err)
	}
}

func TestConnectorGetRecognizedItemNoContent(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	c := New(server.URL+"/connector", time.Second)
	item, recognized, err := c.GetRecognizedItem(context.Background(), "session")
	if err != nil {
		t.Fatalf("GetRecognizedItem returned error: %v", err)
	}
	if recognized || item != (RecognizedItem{}) {
		t.Fatalf("recognized item = %+v recognized=%v", item, recognized)
	}
}

func TestConnectorAttachmentResolvers(t *testing.T) {
	t.Parallel()

	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		var body struct {
			SessionID string `json:"sessionID"`
			ItemID    string `json:"itemID"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		if body.SessionID != "session" || body.ItemID != "connector-key" {
			t.Errorf("body = %+v", body)
			http.Error(w, "unexpected body", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/connector/hasAttachmentResolvers":
			_, _ = w.Write([]byte("true"))
		case "/connector/saveAttachmentFromResolver":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("Full Text"))
		default:
			t.Errorf("path = %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
	}))
	defer server.Close()

	c := New(server.URL+"/connector", time.Second)
	ok, err := c.HasAttachmentResolvers(context.Background(), "session", "connector-key")
	if err != nil {
		t.Fatalf("HasAttachmentResolvers returned error: %v", err)
	}
	if !ok {
		t.Fatal("HasAttachmentResolvers returned false")
	}
	title, err := c.SaveAttachmentFromResolver(context.Background(), "session", "connector-key")
	if err != nil {
		t.Fatalf("SaveAttachmentFromResolver returned error: %v", err)
	}
	if title != "Full Text" {
		t.Fatalf("title = %q", title)
	}
	if len(paths) != 2 {
		t.Fatalf("paths = %v", paths)
	}
}

func TestConnectorMalformedResolverReplyIsNotAbsence(t *testing.T) {
	for _, reply := range []string{"null", "", "tru"} {
		c := New("http://connector.test", time.Second)
		c.HTTP.Transport = stubRoundTripper{resp: &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(reply)),
		}}
		if ok, err := c.HasAttachmentResolvers(context.Background(), "s", "k"); ok || err == nil {
			t.Errorf("reply %q: got %v, %v; want a resolver error", reply, ok, err)
		}
	}
}

// The updateSession reply holds nothing a caller needs, so its success status
// settles the outcome. Only an answer that proves nothing leaves it unknown.
func TestUpdateSessionOutcomes(t *testing.T) {
	short := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, "short")
		}
	}
	answer := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
	}
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		filed   bool
		unknown bool
	}{
		{name: "empty success", handler: answer(http.StatusOK), filed: true},
		{name: "success with a truncated body", handler: short(http.StatusOK), filed: true},
		{name: "other 2xx", handler: answer(http.StatusAccepted), unknown: true},
		{name: "server error", handler: answer(http.StatusInternalServerError), unknown: true},
		{name: "server error with a truncated body", handler: short(http.StatusInternalServerError), unknown: true},
		{name: "dropped connection", handler: func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, unknown: true},
		{name: "refused", handler: answer(http.StatusBadRequest)},
		{name: "refused with a truncated body", handler: short(http.StatusBadRequest)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			err := New(srv.URL+"/connector", 5*time.Second).UpdateSession(t.Context(), "s", "C1", nil, "")
			if (err == nil) != tc.filed || errors.Is(err, ErrOutcomeUnknown) != tc.unknown || errors.Is(err, ErrCommitted) {
				t.Fatalf("err = %v, want filed %v, unknown %v", err, tc.filed, tc.unknown)
			}
		})
	}
}

func TestConnectorSelectedCollectionAndUpdateSession(t *testing.T) {
	t.Parallel()

	var sawUpdate bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/connector/getSelectedCollection":
			_, _ = w.Write([]byte(`{"libraryID":1,"libraryName":"My Library","editable":true,"filesEditable":true,"id":null,"name":"My Library","targets":[{"id":"L1","name":"My Library","level":0,"filesEditable":true},{"id":"C78","name":"Tech","level":1,"filesEditable":true}]}`))
		case "/connector/updateSession":
			sawUpdate = true
			var body struct {
				SessionID string   `json:"sessionID"`
				Target    string   `json:"target"`
				Tags      []string `json:"tags"`
				Note      string   `json:"note"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode update body: %v", err)
				http.Error(w, "invalid body", http.StatusBadRequest)
				return
			}
			if body.SessionID != "session" || body.Target != "C78" || len(body.Tags) != 1 || body.Tags[0] != "tag" || body.Note != "note" {
				t.Errorf("update body = %+v", body)
				http.Error(w, "unexpected body", http.StatusBadRequest)
				return
			}
		default:
			t.Errorf("path = %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
	}))
	defer server.Close()

	c := New(server.URL+"/connector", time.Second)
	selected, err := c.SelectedCollection(context.Background())
	if err != nil {
		t.Fatalf("SelectedCollection returned error: %v", err)
	}
	if selected.LibraryName != "My Library" || len(selected.Targets) != 2 || selected.Targets[1].ID != "C78" {
		t.Fatalf("selected = %+v", selected)
	}
	if err := c.UpdateSession(context.Background(), "session", "C78", []string{"tag"}, "note"); err != nil {
		t.Fatalf("UpdateSession returned error: %v", err)
	}
	if !sawUpdate {
		t.Fatal("updateSession was not called")
	}
}

func TestConnectorImportRequest(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/connector/import" {
			t.Errorf("path = %s", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		if got := r.URL.Query().Get("session"); got != "session 1" {
			t.Errorf("session = %q", got)
			http.Error(w, "unexpected session", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("Content-Type"); got != "text/plain" {
			t.Errorf("content-type = %q", got)
			http.Error(w, "unexpected content-type", http.StatusBadRequest)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		if string(data) != "TY  - JOUR" {
			t.Errorf("body = %q", string(data))
			http.Error(w, "unexpected body", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`[{"key":"ABC123","data":{"title":"Imported"}}]`))
	}))
	defer server.Close()

	c := New(server.URL+"/connector", time.Second)
	items, err := c.Import(context.Background(), "session 1", []byte("TY  - JOUR"), "text/plain")
	if err != nil {
		t.Fatalf("Import returned error: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d", len(items))
	}
}

func TestConnectorDetectTranslators(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/connector/detect" {
			t.Errorf("path = %s", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		var body struct {
			URI  string `json:"uri"`
			HTML string `json:"html"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode detect body: %v", err)
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		if body.URI != "https://arxiv.org/abs/1706.03762" || !strings.Contains(body.HTML, "Attention") {
			t.Errorf("detect body = %+v", body)
			http.Error(w, "unexpected body", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`[{"label":"arXiv.org","translatorID":"abc","priority":100}]`))
	}))
	defer server.Close()

	c := New(server.URL+"/connector", time.Second)
	matches, err := c.DetectTranslators(context.Background(), "https://arxiv.org/abs/1706.03762", "<title>Attention</title>")
	if err != nil {
		t.Fatalf("DetectTranslators returned error: %v", err)
	}
	if len(matches) != 1 || matches[0].TranslatorID != "abc" {
		t.Fatalf("matches = %+v", matches)
	}
}

func TestConnectorNonCreatedErrors(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusBadRequest)
	}))
	defer server.Close()

	c := New(server.URL+"/connector", time.Second)
	if err := c.SaveItems(context.Background(), "session", "", []map[string]any{{"id": "id"}}); err == nil {
		t.Fatal("SaveItems returned nil error for HTTP 400")
	}
	// A real source URL keeps this exercising the HTTP 400 path; an empty one
	// is now rejected before the request is sent.
	if err := c.SaveAttachment(context.Background(), "session", "id", "PDF", "https://example.test/p.pdf", "application/pdf", nil, 0); err == nil {
		t.Fatal("SaveAttachment returned nil error for HTTP 400")
	}
}

// Zotero's Attachments.importFromNetworkStream throws "'url' not provided" on
// an empty url, and the connector reports it as a bare HTTP 500 AFTER the
// parent item was created. Reject it locally so the caller gets a reason.
func TestConnectorSaveAttachmentRejectsEmptySourceURL(t *testing.T) {
	t.Parallel()

	var called bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	c := New(server.URL+"/connector", time.Second)
	body := &trackedReadCloser{Reader: strings.NewReader("%PDF-1.4")}
	err := c.SaveAttachment(context.Background(), "session", "id", "PDF", "   ", "application/pdf", body, int64(len("%PDF-1.4")))
	if err == nil || !strings.Contains(err.Error(), "requires a source URL") {
		t.Fatalf("err = %v, want a named empty-source-URL refusal", err)
	}
	if called {
		t.Fatal("SaveAttachment sent a request Zotero would have rejected with HTTP 500")
	}
	if !body.closed.Load() {
		t.Fatal("SaveAttachment did not close the body after local validation failed")
	}
}

func TestConnectorSuccessBodyLimitExceeded(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.CopyN(w, repeatedByteReader('x'), connectorSuccessBodyLimit+1)
	}))
	defer server.Close()

	// The server streams 32 MiB past the limit. The timeout only has to
	// outlast that transfer; a one-second budget raced it under -race when
	// the package shared the machine with the rest of the suite.
	c := New(server.URL+"/connector", 30*time.Second)
	err := c.SaveItems(context.Background(), "session", "", []map[string]any{{"id": "id"}})
	if err == nil {
		t.Fatal("SaveItems returned nil error for oversized success body")
	}
	if !strings.Contains(err.Error(), "response body exceeds") {
		t.Fatalf("SaveItems error = %v", err)
	}
}

type repeatedByteReader byte

func (r repeatedByteReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(r)
	}
	return len(p), nil
}

type stubRoundTripper struct{ resp *http.Response }

func (s stubRoundTripper) RoundTrip(*http.Request) (*http.Response, error) { return s.resp, nil }

type errAfterPartialReadCloser struct {
	data []byte
	off  int
	err  error
}

func (e *errAfterPartialReadCloser) Read(p []byte) (int, error) {
	if e.off < len(e.data) {
		n := copy(p, e.data[e.off:])
		e.off += n
		return n, nil
	}
	return 0, e.err
}

func (e *errAfterPartialReadCloser) Close() error { return nil }

func TestConnectorNonOKBodyReadFailurePreservesDetail(t *testing.T) {
	t.Parallel()

	errBoom := errors.New("boom-read-failure")
	newClient := func() *Client {
		return &Client{
			BaseURL: "http://example.invalid/connector",
			HTTP: &http.Client{
				Transport: stubRoundTripper{resp: &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     make(http.Header),
					Body:       &errAfterPartialReadCloser{data: []byte("partial"), err: errBoom},
				}},
			},
			APIVersion: defaultAPIVersion,
		}
	}

	// expectStatus path (SaveItems -> expectCreated -> expectStatus).
	err := newClient().SaveItems(context.Background(), "session", "", []map[string]any{{"id": "id"}})
	if err == nil {
		t.Fatal("SaveItems returned nil error for HTTP 400 with unreadable body")
	}
	if !errors.Is(err, errBoom) {
		t.Fatalf("SaveItems error chain lost read failure: %v", err)
	}
	if !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("SaveItems error missing status code: %v", err)
	}

	// Ping path.
	perr := newClient().Ping(context.Background())
	if perr == nil {
		t.Fatal("Ping returned nil error for HTTP 400 with unreadable body")
	}
	if !errors.Is(perr, errBoom) {
		t.Fatalf("Ping error chain lost read failure: %v", perr)
	}
	if !strings.Contains(perr.Error(), "HTTP 400") {
		t.Fatalf("Ping error missing status code: %v", perr)
	}
}

// Zotero's ItemSaver answers HTTP 500 for a creator whose name fields are all
// empty, so SaveItems strips those entries first. It must strip ONLY those: a
// dropped real creator loses metadata the save cannot recover, and an entry
// kept by mistake fails the whole save. The caller's map is shared with the
// import manifest, so the filter copies before it edits.
func TestWithoutPlaceholderCreators(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// creators is the value stored under "creators"; nil omits the key.
		creators any
		// want is the expected surviving list; nil means the key must be gone.
		want []any
		// wantKey reports whether "creators" must still be present.
		wantKey bool
	}{
		{
			name:     "every entry is blank",
			creators: []any{map[string]any{"firstName": "", "lastName": ""}, map[string]any{"name": "   "}},
		},
		{
			name: "blank entry dropped, named entry kept",
			creators: []any{
				map[string]any{"creatorType": "author", "firstName": "", "lastName": ""},
				map[string]any{"creatorType": "author", "firstName": "Ada", "lastName": "Lovelace"},
			},
			want:    []any{map[string]any{"creatorType": "author", "firstName": "Ada", "lastName": "Lovelace"}},
			wantKey: true,
		},
		{
			name:     "single-field name is a name",
			creators: []any{map[string]any{"creatorType": "author", "name": "The Zotero Project"}},
			want:     []any{map[string]any{"creatorType": "author", "name": "The Zotero Project"}},
			wantKey:  true,
		},
		{
			name:     "surname alone is a name",
			creators: []any{map[string]any{"creatorType": "author", "firstName": "", "lastName": "Lovelace"}},
			want:     []any{map[string]any{"creatorType": "author", "firstName": "", "lastName": "Lovelace"}},
			wantKey:  true,
		},
		{
			// A non-string name carries no name Zotero can save, and reading it
			// as one would send back the entry that produces the 500.
			name:     "non-string name is not a name",
			creators: []any{map[string]any{"creatorType": "author", "name": float64(42)}},
		},
		{
			name:    "item without creators is untouched",
			wantKey: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			item := map[string]any{"id": "connector-key", "itemType": "journalArticle"}
			if tc.creators != nil {
				item["creators"] = tc.creators
			}
			// Snapshot by value, not by reference: originalCreators would
			// alias the same slice and the same nested creator maps, so an
			// in-place compaction or edit would mutate the "before" copy too
			// and the comparison below could never fail.
			before := mustMarshalJSON(t, item)

			cleaned := WithoutPlaceholderCreators([]map[string]any{item})
			if len(cleaned) != 1 {
				t.Fatalf("cleaned %d items, want 1", len(cleaned))
			}
			got, present := cleaned[0]["creators"]
			if present != tc.wantKey {
				t.Fatalf("creators present = %v (%#v), want %v", present, got, tc.wantKey)
			}
			if tc.wantKey && !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("creators = %#v, want %#v", got, tc.want)
			}
			if cleaned[0]["itemType"] != "journalArticle" {
				t.Errorf("itemType = %v, want the unrelated fields carried over", cleaned[0]["itemType"])
			}
			// Copy-on-write: the manifest entry the caller still holds must
			// read exactly as it did before the save.
			if after := mustMarshalJSON(t, item); after != before {
				t.Fatalf("input mutated:\n before %s\n after  %s", before, after)
			}
		})
	}
}

// mustMarshalJSON snapshots a value by content so an aliased slice or nested
// map cannot make a mutation check vacuously pass.
func mustMarshalJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	return string(data)
}

// A write that was dispatched without a usable answer must be distinguishable
// from one that provably never happened: callers replay only the latter.
func TestImportClassifiesWhetherTheWriteMayHaveCommitted(t *testing.T) {
	cases := []struct {
		name        string
		handler     http.HandlerFunc
		wantCommit  bool
		wantUnknown bool
	}{
		{"201 with an undecodable body", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("not json"))
		}, true, false},
		{"201 with a null list", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "null")
		}, true, false},
		{"accepted is not a rejection", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		}, false, true},
		{"connection dropped before any response", func(w http.ResponseWriter, r *http.Request) {
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			_ = conn.Close()
		}, false, true},
		{"5xx can follow a committed write", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}, false, true},
		{"5xx whose body cannot be read", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("short"))
		}, false, true},
		{"4xx whose body cannot be read", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("short"))
		}, false, false},
		{"4xx rejected before any write", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "no translator", http.StatusBadRequest)
		}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			_, err := New(srv.URL+"/connector", 5*time.Second).Import(context.Background(), "s", []byte("x"), "text/plain")
			if err == nil {
				t.Fatal("Import error = nil")
			}
			if got := errors.Is(err, ErrCommitted); got != tc.wantCommit {
				t.Fatalf("Is(ErrCommitted) = %t, want %t (%v)", got, tc.wantCommit, err)
			}
			if got := errors.Is(err, ErrOutcomeUnknown); got != tc.wantUnknown {
				t.Fatalf("Is(ErrOutcomeUnknown) = %t, want %t (%v)", got, tc.wantUnknown, err)
			}
		})
	}

	// A refused dial never reached Zotero.
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()
	_, err := New(base+"/connector", 5*time.Second).Import(context.Background(), "s", []byte("x"), "text/plain")
	if err == nil || errors.Is(err, ErrOutcomeUnknown) || errors.Is(err, ErrCommitted) {
		t.Fatalf("refused dial err = %v, want a plain error that proves nothing was written", err)
	}
}
