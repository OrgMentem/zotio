// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGetStartedBeforeMutationCannotRepopulateStaleCache(t *testing.T) {
	oldGetStarted := make(chan struct{}, 1)
	releaseOldGet := make(chan struct{})
	var getHits int32
	var version int32 = 1

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			responseVersion := atomic.LoadInt32(&version)
			if atomic.AddInt32(&getHits, 1) == 1 {
				oldGetStarted <- struct{}{}
				<-releaseOldGet
			}
			if responseVersion == 1 {
				_, _ = w.Write([]byte(`{"version":"old"}`))
				return
			}
			_, _ = w.Write([]byte(`{"version":"new"}`))
		case http.MethodPost:
			atomic.StoreInt32(&version, 2)
			_, _ = w.Write([]byte(`{"mutated":true}`))
		default:
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	c := clientTestNewClient(t, server.URL)
	c.cacheDir = t.TempDir()

	oldResult := make(chan struct {
		body []byte
		err  error
	}, 1)
	go func() {
		body, err := c.Get("/items", nil)
		oldResult <- struct {
			body []byte
			err  error
		}{body, err}
	}()

	select {
	case <-oldGetStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("old GET did not reach server")
	}
	if _, _, err := c.Post("/items", map[string]string{"title": "mutation"}); err != nil {
		t.Fatalf("Post returned error: %v", err)
	}
	close(releaseOldGet)

	select {
	case result := <-oldResult:
		if result.err != nil {
			t.Fatalf("old Get returned error: %v", result.err)
		}
		if !bytes.Equal(result.body, []byte(`{"version":"old"}`)) {
			t.Fatalf("old Get body = %s, want old response", result.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old GET did not finish")
	}

	fresh, err := c.Get("/items", nil)
	if err != nil {
		t.Fatalf("fresh Get returned error: %v", err)
	}
	if !bytes.Equal(fresh, []byte(`{"version":"new"}`)) {
		t.Fatalf("fresh Get body = %s, want new response", fresh)
	}
	if got := atomic.LoadInt32(&getHits); got != 2 {
		t.Fatalf("GET hits = %d, want 2 (fresh GET must not use stale cache)", got)
	}
}

func TestCacheGenerationMarkerPreventsCrossClientStalePublication(t *testing.T) {
	oldGetStarted := make(chan struct{}, 1)
	releaseOldGet := make(chan struct{})
	var getHits int32
	var version int32 = 1

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			responseVersion := atomic.LoadInt32(&version)
			if atomic.AddInt32(&getHits, 1) == 1 {
				oldGetStarted <- struct{}{}
				<-releaseOldGet
			}
			if responseVersion == 1 {
				_, _ = w.Write([]byte(`{"version":"old"}`))
				return
			}
			_, _ = w.Write([]byte(`{"version":"new"}`))
		case http.MethodPost:
			atomic.StoreInt32(&version, 2)
			_, _ = w.Write([]byte(`{"mutated":true}`))
		default:
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	cacheDir := t.TempDir()
	reader := clientTestNewClient(t, server.URL)
	reader.cacheDir = cacheDir
	mutator := clientTestNewClient(t, server.URL)
	mutator.cacheDir = cacheDir

	oldResult := make(chan error, 1)
	go func() {
		_, err := reader.Get("/items", nil)
		oldResult <- err
	}()
	select {
	case <-oldGetStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("old GET did not reach server")
	}
	if _, _, err := mutator.Post("/items", map[string]string{"title": "mutation"}); err != nil {
		t.Fatalf("mutating client Post returned error: %v", err)
	}
	close(releaseOldGet)
	select {
	case err := <-oldResult:
		if err != nil {
			t.Fatalf("old Get returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old GET did not finish")
	}

	fresh, err := reader.Get("/items", nil)
	if err != nil {
		t.Fatalf("fresh Get returned error: %v", err)
	}
	if !bytes.Equal(fresh, []byte(`{"version":"new"}`)) {
		t.Fatalf("fresh Get body = %s, want new response", fresh)
	}
	if got := atomic.LoadInt32(&getHits); got != 2 {
		t.Fatalf("GET hits = %d, want 2 (marker must reject stale cross-client publication)", got)
	}
}

func TestConcurrentGetsWithoutMutationCacheResponses(t *testing.T) {
	getStarted := make(chan struct{}, 2)
	releaseGets := make(chan struct{})
	var getHits int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		atomic.AddInt32(&getHits, 1)
		getStarted <- struct{}{}
		<-releaseGets
		_, _ = w.Write([]byte(`{"version":"cached"}`))
	}))
	defer server.Close()

	c := clientTestNewClient(t, server.URL)
	c.cacheDir = t.TempDir()

	results := make(chan error, 2)
	for range 2 {
		go func() {
			body, err := c.Get("/items", nil)
			if err == nil && !bytes.Equal(body, []byte(`{"version":"cached"}`)) {
				err = &unexpectedCacheBodyError{body: body}
			}
			results <- err
		}()
	}
	for range 2 {
		select {
		case <-getStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent GET did not reach server")
		}
	}
	close(releaseGets)
	for range 2 {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("concurrent Get returned error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent GET did not finish")
		}
	}

	cached, err := c.Get("/items", nil)
	if err != nil {
		t.Fatalf("cached Get returned error: %v", err)
	}
	if !bytes.Equal(cached, []byte(`{"version":"cached"}`)) {
		t.Fatalf("cached Get body = %s, want cached response", cached)
	}
	if got := atomic.LoadInt32(&getHits); got != 2 {
		t.Fatalf("GET hits = %d, want 2 (third GET must use cache)", got)
	}
}

func TestFailedMutationJoinsCacheInvalidationError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "ambiguous failure", http.StatusInternalServerError)
	}))
	defer server.Close()

	c := clientTestNewClient(t, server.URL)
	c.cacheDir = t.TempDir() + "/cache"
	if err := os.Mkdir(c.cacheGenerationMarkerPath(), 0o700); err != nil {
		t.Fatalf("make invalid generation marker: %v", err)
	}
	_, _, err := c.Post("/items", map[string]string{"title": "mutation"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("mutation error = %v, want APIError", err)
	}
	if !strings.Contains(err.Error(), "reading cache generation marker") {
		t.Fatalf("mutation error discarded cache invalidation failure: %v", err)
	}
}

func TestPublicationLockPreventsInvalidationBetweenCheckAndRename(t *testing.T) {
	previousWait := cacheInvalidationWait
	cacheInvalidationWait = time.Minute
	defer func() { cacheInvalidationWait = previousWait }()
	var version int32 = 1
	var getHits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		atomic.AddInt32(&getHits, 1)
		if atomic.LoadInt32(&version) == 1 {
			_, _ = w.Write([]byte(`{"version":"old"}`))
			return
		}
		_, _ = w.Write([]byte(`{"version":"new"}`))
	}))
	defer server.Close()

	cacheDir := t.TempDir() + "/cache"
	publisher := clientTestNewClient(t, server.URL)
	publisher.cacheDir = cacheDir
	invalidator := clientTestNewClient(t, server.URL)
	invalidator.cacheDir = cacheDir
	checkedMarker := make(chan struct{})
	releasePublication := make(chan struct{})
	publisher.cachePublishBeforeWrite = func() {
		close(checkedMarker)
		<-releasePublication
	}

	published := make(chan error, 1)
	go func() {
		_, err := publisher.Get("/items", nil)
		published <- err
	}()
	select {
	case <-checkedMarker:
	case <-time.After(5 * time.Second):
		t.Fatal("publisher did not reach marker check")
	}

	invalidated := make(chan error, 1)
	go func() {
		invalidated <- invalidator.invalidateCache("/items")
	}()
	select {
	case err := <-invalidated:
		t.Fatalf("invalidation advanced before publication released lock: %v", err)
	case <-time.After(75 * time.Millisecond):
	}

	atomic.StoreInt32(&version, 2)
	close(releasePublication)
	select {
	case err := <-published:
		if err != nil {
			t.Fatalf("publishing GET: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("publishing GET did not finish")
	}
	select {
	case err := <-invalidated:
		if err != nil {
			t.Fatalf("invalidation after publication: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("invalidation did not finish after publication released lock")
	}
	publisher.cachePublishBeforeWrite = nil

	fresh, err := publisher.Get("/items", nil)
	if err != nil {
		t.Fatalf("fresh GET: %v", err)
	}
	if !bytes.Equal(fresh, []byte(`{"version":"new"}`)) {
		t.Fatalf("fresh GET body = %s, want new response", fresh)
	}
	if got := atomic.LoadInt32(&getHits); got != 2 {
		t.Fatalf("GET hits = %d, want 2 after invalidation", got)
	}
}

// An entry that survives its namespace's invalidation must not be served. The
// marker advances before any file is removed and readers hold no publication
// lock, so a reader can legitimately observe the new generation next to a file
// written under the old one: inside the RemoveAll window, or permanently if the
// RemoveAll failed. This drives that state directly by advancing the marker
// while leaving the file in place.
func TestReadCacheRejectsEntryWrittenBeforeGenerationAdvanced(t *testing.T) {
	c := clientTestNewClient(t, "http://example.test")
	c.cacheDir = t.TempDir()
	params := map[string]string{"q": "stale"}
	body := []byte(`{"version":"pre-mutation"}`)

	written, err := c.cacheGenerationSnapshot("items")
	if err != nil {
		t.Fatalf("cacheGenerationSnapshot: %v", err)
	}
	if err := c.writeCacheAtGeneration(written, "/items", params, nil, body); err != nil {
		t.Fatalf("writeCacheAtGeneration: %v", err)
	}
	cacheFile := c.cacheFilePath("items", "/items", params, nil)
	if got, ok := c.readCache(written, "/items", params, nil); !ok || !bytes.Equal(got, body) {
		t.Fatalf("readCache at the writing generation = (%s, %v), want the written body", got, ok)
	}

	// Advance only the marker: the file stays exactly where it is, with a fresh
	// mtime and valid JSON, which is all the pre-generation reader checked.
	advanced := written
	advanced.marker = written.marker + 1
	if err := os.WriteFile(c.cacheGenerationMarkerPath(), []byte(`{"items":`+strconv.FormatUint(advanced.marker, 10)+`}`), 0o600); err != nil {
		t.Fatalf("advancing generation marker: %v", err)
	}
	if _, err := os.Stat(cacheFile); err != nil {
		t.Fatalf("cache file must still exist for this test to mean anything: %v", err)
	}
	if got, ok := c.readCache(advanced, "/items", params, nil); ok {
		t.Fatalf("readCache served a pre-mutation entry with body %s at generation %d", got, advanced.marker)
	}

	// The reverse must not fire: an entry another process published at a newer
	// generation is fresher than this reader's snapshot, not stale.
	if err := os.WriteFile(cacheFile, encodeCacheEntry(written.marker+5, body), 0o600); err != nil {
		t.Fatalf("writing newer-generation entry: %v", err)
	}
	if got, ok := c.readCache(written, "/items", params, nil); !ok || !bytes.Equal(got, body) {
		t.Fatalf("readCache at a newer entry generation = (%s, %v), want the entry served", got, ok)
	}
}

// A marker written by a pre-namespace zotio is a bare decimal counter. It has
// to be read as a floor for every namespace: rejecting it would disable the
// response cache for the whole install and make every mutation warn.
func TestLegacyGenerationMarkerBecomesFloorForEveryNamespace(t *testing.T) {
	c := clientTestNewClient(t, "http://example.test")
	c.cacheDir = t.TempDir() + "/cache"
	if err := os.WriteFile(c.cacheGenerationMarkerPath(), []byte("7\n"), 0o600); err != nil {
		t.Fatalf("writing legacy marker: %v", err)
	}

	for _, namespace := range []string{"items", "tags", "itemTypes"} {
		token, err := c.cacheGenerationSnapshot(namespace)
		if err != nil {
			t.Fatalf("cacheGenerationSnapshot(%q): %v", namespace, err)
		}
		if token.marker != 7 {
			t.Fatalf("namespace %q generation = %d, want the legacy counter 7", namespace, token.marker)
		}
	}
	// The next invalidation must climb above the legacy counter, or an entry
	// tagged at the legacy generation would survive it.
	if err := c.invalidateCache("/items"); err != nil {
		t.Fatalf("invalidateCache: %v", err)
	}
	token, err := c.cacheGenerationSnapshot("items")
	if err != nil {
		t.Fatalf("cacheGenerationSnapshot after invalidation: %v", err)
	}
	if token.marker <= 7 {
		t.Fatalf("items generation after invalidation = %d, want > 7", token.marker)
	}
}

// A cache hit skips HTTP and its bytes are returned to the caller AS the API
// response, so a frame whose header parses but whose body is damaged would make
// a command render a truncated library and report success. Every damaged frame
// must fail closed.
func TestDecodeCacheEntryRejectsDamagedFrames(t *testing.T) {
	body := json.RawMessage(`[{"key":"A"},{"key":"B"}]`)
	intact := encodeCacheEntry(3, body)
	if generation, got, ok := decodeCacheEntry(intact); !ok || generation != 3 || !bytes.Equal(got, body) {
		t.Fatalf("decodeCacheEntry(intact) = (%d, %s, %v), want (3, %s, true)", generation, got, ok, body)
	}

	header := string(intact[:bytes.IndexByte(intact, '\n')])
	for _, tc := range []struct {
		name  string
		frame []byte
	}{
		{name: "truncated body", frame: intact[:len(intact)-6]},
		{name: "extended body", frame: append(append([]byte{}, intact...), '!')},
		{name: "same-length corruption", frame: append(append([]byte{}, intact[:len(intact)-2]...), 'X', '}')},
		{name: "empty body", frame: []byte(header + "\n")},
		{name: "no newline", frame: []byte(header)},
		{name: "foreign format", frame: append([]byte("{\"key\":\"A\"}\n"), body...)},
		{name: "wrong version", frame: []byte("zotio-cache/9 3 25 0\n" + string(body))},
		{name: "missing checksum field", frame: []byte("zotio-cache/1 3 25\n" + string(body))},
		{name: "unparseable generation", frame: []byte("zotio-cache/1 x 25 0\n" + string(body))},
		{name: "unparseable length", frame: []byte("zotio-cache/1 3 x 0\n" + string(body))},
	} {
		if generation, got, ok := decodeCacheEntry(tc.frame); ok {
			t.Errorf("decodeCacheEntry(%s) = (%d, %s, true), want a rejection", tc.name, generation, got)
		}
	}
}

// End to end: a damaged cache file must send the GET to the server instead of
// handing the fragment back as the response.
func TestGetRefetchesInsteadOfServingATruncatedCacheEntry(t *testing.T) {
	var reads int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&reads, 1)
		_, _ = w.Write([]byte(`[{"key":"A"},{"key":"B"}]`))
	}))
	defer server.Close()

	c := clientTestNewClient(t, server.URL)
	c.cacheDir = t.TempDir()
	first, err := c.Get("/items", nil)
	if err != nil {
		t.Fatalf("first GET: %v", err)
	}
	if got := atomic.LoadInt32(&reads); got != 1 {
		t.Fatalf("server reads after the first GET = %d, want 1", got)
	}

	cacheFile := c.cacheFilePath("items", "/items", nil, nil)
	framed, err := os.ReadFile(cacheFile)
	if err != nil {
		t.Fatalf("reading cache entry: %v", err)
	}
	if err := os.WriteFile(cacheFile, framed[:len(framed)-8], 0o600); err != nil {
		t.Fatalf("truncating cache entry: %v", err)
	}

	second, err := c.Get("/items", nil)
	if err != nil {
		t.Fatalf("second GET: %v", err)
	}
	if !bytes.Equal(second, first) {
		t.Fatalf("second GET body = %s, want the full response %s", second, first)
	}
	if got := atomic.LoadInt32(&reads); got != 2 {
		t.Fatalf("server reads after a truncated cache entry = %d, want 2 (the fragment was served)", got)
	}
}

type unexpectedCacheBodyError struct {
	body []byte
}

func (e *unexpectedCacheBodyError) Error() string {
	return "unexpected cache body: " + string(e.body)
}

func TestGetRefetchesMalformedLegacyJSONCacheEntry(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = w.Write([]byte(`[{"key":"RECOVERED"}]`))
	}))
	defer server.Close()

	c := clientTestNewClient(t, server.URL)
	c.cacheDir = t.TempDir()
	params := map[string]string{"format": "versions"}
	token, err := c.cacheGenerationSnapshot("items")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.writeCacheAtGeneration(token, "/items", params, nil, json.RawMessage(`[{"key":"BROKEN"`)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		body, err := c.Get("/items", params)
		if err != nil || string(body) != `[{"key":"RECOVERED"}]` {
			t.Fatalf("GET = %s, %v; want recovered JSON from the server", body, err)
		}
	}
	if requests != 1 {
		t.Fatalf("server requests = %d, want one refetch followed by a valid cache hit", requests)
	}
}
