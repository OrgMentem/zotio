// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingCrossRefSearch answers every search with one exact-title hit for
// "Cached Paper" and counts the requests it served.
func countingCrossRefSearch(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"message":{"items":[{"title":["Cached Paper"],"DOI":"10.1/cached"}]}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func enrichCacheTestDir(t *testing.T) string {
	t.Helper()
	dir, err := enrichCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// A rerun answers found and not-found lookups from the cache and sends no
// provider request; --refresh asks again.
func TestItemsEnrichRerunUsesTheLookupCache(t *testing.T) {
	srv, requests := countingCrossRefSearch(t)
	withBase(t, &enrichCrossRefBase, srv.URL)
	seedEnrichDOIQueue(t, map[string]string{"HITA2345": "Cached Paper", "MISS2345": "Nobody Has This"})
	args := []string{"--missing-doi", "--no-openalex", "--no-semantic-scholar"}

	env, _, err := runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1}, args...)
	if err != nil || len(env.Plan.Operations) != 1 {
		t.Fatalf("first run: err=%v plan=%+v", err, env.Plan.Operations)
	}
	first := requests.Load()
	if first != 2 {
		t.Fatalf("first run requests = %d, want 2", first)
	}

	env, journal, err := runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1}, args...)
	if err != nil || len(env.Plan.Operations) != 1 || env.Plan.Operations[0].Key != "HITA2345" {
		t.Fatalf("second run: err=%v plan=%+v", err, env.Plan.Operations)
	}
	if got := requests.Load(); got != first {
		t.Fatalf("second run sent %d provider request(s), want 0", got-first)
	}
	var cache enrichCacheSummary
	if err := json.Unmarshal(journal["lookup_cache"], &cache); err != nil {
		t.Fatal(err)
	}
	if cache.Mode != enrichCacheModeOn || cache.Hits != 2 {
		t.Fatalf("lookup_cache = %+v, want two hits", cache)
	}
	if o := decodeEnrichOutcomes(t, journal)["MISS2345"]; o.Outcome != enrichOutcomeNotFound {
		t.Fatalf("cached miss outcome = %+v, want not_found", o)
	}

	_, journal, err = runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1}, append(args, "--refresh")...)
	if err != nil {
		t.Fatal(err)
	}
	if got := requests.Load(); got != first+2 {
		t.Fatalf("--refresh sent %d request(s), want 2", got-first)
	}
	if err := json.Unmarshal(journal["lookup_cache"], &cache); err != nil {
		t.Fatal(err)
	}
	if cache.Mode != enrichCacheModeRefresh || cache.Hits != 0 || cache.Writes != 2 {
		t.Fatalf("lookup_cache = %+v, want refresh mode with fresh writes", cache)
	}
}

// The global --no-cache neither reads nor writes the lookup cache.
func TestItemsEnrichNoCacheWritesNothing(t *testing.T) {
	srv, requests := countingCrossRefSearch(t)
	withBase(t, &enrichCrossRefBase, srv.URL)
	seedEnrichDOIQueue(t, map[string]string{"HITA2345": "Cached Paper"})
	args := []string{"--missing-doi", "--no-openalex", "--no-semantic-scholar"}

	for range 2 {
		if _, _, err := runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1, noCache: true}, args...); err != nil {
			t.Fatal(err)
		}
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want one per run", got)
	}
	if _, err := os.Stat(enrichCacheTestDir(t)); !os.IsNotExist(err) {
		t.Fatalf("cache dir stat err = %v, want it never created", err)
	}
}

// Errors and rate limits are never cached: the next run asks again.
func TestEnrichLookupCacheNeverStoresFailures(t *testing.T) {
	t.Setenv("ZOTERO_HOME", t.TempDir())
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	cache, err := newEnrichLookupCache(enrichCacheModeOn)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s := testEnrichSession(http.DefaultClient)
		s.cache = cache
		if _, _, err := lookupCrossRefWork(t.Context(), s, "10.1/x", "abstract", nil); err == nil {
			t.Fatal("want the 429 reported")
		}
	}
	if got := requests.Load(); got != 2*enrichMaxAttempts {
		t.Fatalf("requests = %d, want every run to ask again", got)
	}
	if summary := cache.summary(); summary.Writes != 0 {
		t.Fatalf("summary = %+v, want nothing written", summary)
	}
}

// A corrupt entry, an entry for another key, and an entry written by a
// newer format are misses, and the next answer overwrites them.
func TestEnrichLookupCacheIgnoresCorruptEntry(t *testing.T) {
	t.Setenv("ZOTERO_HOME", t.TempDir())
	cache, err := newEnrichLookupCache(enrichCacheModeOn)
	if err != nil {
		t.Fatal(err)
	}
	key := enrichQueryKey(providerCrossRef, "work/test", "https://api.crossref.org/works/10.1/x")
	path := cache.path(key)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	entry := func(format int, key string) string {
		return fmt.Sprintf(`{"format":%d,"key":%q,"found":true,"positive":true,"stored_at":%q,"body":{"DOI":"10.1/x"}}`, format, key, now.UTC().Format(time.RFC3339))
	}
	for _, corrupt := range []string{
		`{"format":2,"key":`,
		`not json`,
		entry(enrichCacheFormat, "crossref|work/test|https://api.crossref.org/works/10.1/other"),
		entry(enrichCacheFormat+97, key.String()),
	} {
		if err := os.WriteFile(path, []byte(corrupt), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := cache.get(key, now); ok {
			t.Fatalf("entry %q was read as an answer", corrupt)
		}
	}
	// The same bytes with this build's format are an answer: the cases
	// above failed for the reason they name.
	if err := os.WriteFile(path, []byte(entry(enrichCacheFormat, key.String())), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.get(key, now); !ok {
		t.Fatal("a well-formed entry was not read")
	}
	cache.put(key, true, true, crossRefWork{DOI: "10.1/x"}, now)
	got, ok := cache.get(key, now)
	if !ok || !strings.Contains(string(got.Body), "10.1/x") {
		t.Fatalf("entry = %+v ok=%v, want the corrupt file overwritten", got, ok)
	}
}

// Positive and negative answers keep separate lifetimes.
func TestEnrichLookupCacheLifetimes(t *testing.T) {
	t.Setenv("ZOTERO_HOME", t.TempDir())
	cache, err := newEnrichLookupCache(enrichCacheModeOn)
	if err != nil {
		t.Fatal(err)
	}
	stored := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	found := enrichQueryKey(providerCrossRef, "work/test", "https://api.crossref.org/works/10.1/found")
	missing := enrichQueryKey(providerCrossRef, "work/test", "https://api.crossref.org/works/10.1/missing")
	cache.put(found, true, true, crossRefWork{DOI: "10.1/found"}, stored)
	cache.put(missing, false, false, nil, stored)

	tenDays := stored.Add(10 * 24 * time.Hour)
	if _, ok := cache.get(found, tenDays); !ok {
		t.Error("positive answer expired before its 30 days")
	}
	if _, ok := cache.get(missing, tenDays); ok {
		t.Error("negative answer outlived its 7 days")
	}
	if _, ok := cache.get(found, stored.Add(31*24*time.Hour)); ok {
		t.Error("positive answer outlived its 30 days")
	}
}

// Concurrent writers of one entry leave a complete, readable entry.
func TestEnrichLookupCacheConcurrentWritersLeaveReadableEntry(t *testing.T) {
	t.Setenv("ZOTERO_HOME", t.TempDir())
	key := enrichQueryKey(providerCrossRef, "work/test", "https://api.crossref.org/works/10.1/race")
	now := time.Now()
	var wg sync.WaitGroup
	for writer := range 8 {
		wg.Add(1)
		go func(writer int) {
			defer wg.Done()
			// Each writer opens its own cache, as a separate process would.
			cache, err := newEnrichLookupCache(enrichCacheModeOn)
			if err != nil {
				t.Error(err)
				return
			}
			for i := range 20 {
				cache.put(key, true, true, crossRefWork{DOI: "10.1/race", Abstract: fmt.Sprintf("writer %d pass %d %s", writer, i, strings.Repeat("x", 4096))}, now)
			}
		}(writer)
	}
	wg.Wait()
	cache, err := newEnrichLookupCache(enrichCacheModeOn)
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := cache.get(key, now)
	if !ok {
		t.Fatal("no readable entry after concurrent writes")
	}
	var work crossRefWork
	if err := json.Unmarshal(entry.Body, &work); err != nil || work.DOI != "10.1/race" || !strings.HasPrefix(work.Abstract, "writer ") {
		t.Fatalf("entry body = %s (err %v), want one writer's complete answer", entry.Body, err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(cache.path(key)), ".*.tmp"))
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}
}

// The cache lives under the data directory and follows an isolated home.
func TestEnrichLookupCacheFollowsIsolatedHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ZOTERO_HOME", home)
	cache, err := newEnrichLookupCache(enrichCacheModeOn)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, "data", enrichCacheDirName)
	if cache.dir != want {
		t.Fatalf("cache dir = %q, want %q", cache.dir, want)
	}
	key := enrichQueryKey(providerCrossRef, "work/test", "https://api.crossref.org/works/10.1/home")
	cache.put(key, false, false, nil, time.Now())
	if rel, err := filepath.Rel(want, cache.path(key)); err != nil || strings.HasPrefix(rel, "..") {
		t.Fatalf("entry path %q is outside %q", cache.path(key), want)
	}
	if _, err := os.Stat(cache.path(key)); err != nil {
		t.Fatalf("entry not written under the isolated home: %v", err)
	}
}

// --no-cache does not read a warm cache: the run asks the provider again.
func TestItemsEnrichNoCacheIgnoresAWarmCache(t *testing.T) {
	srv, requests := countingCrossRefSearch(t)
	withBase(t, &enrichCrossRefBase, srv.URL)
	seedEnrichDOIQueue(t, map[string]string{"HITA2345": "Cached Paper"})
	args := []string{"--missing-doi", "--no-openalex", "--no-semantic-scholar"}

	if _, _, err := runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1}, args...); err != nil {
		t.Fatal(err)
	}
	_, journal, err := runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1, noCache: true}, args...)
	if err != nil {
		t.Fatal(err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want the --no-cache run to ask again", got)
	}
	var cache enrichCacheSummary
	if err := json.Unmarshal(journal["lookup_cache"], &cache); err != nil || cache.Mode != enrichCacheModeOff || cache.Hits != 0 {
		t.Fatalf("lookup_cache = %+v (err %v), want mode off with no hits", cache, err)
	}
}

// Cache files are private to the user.
func TestEnrichLookupCacheFileModes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ZOTERO_HOME", home)
	cache, err := newEnrichLookupCache(enrichCacheModeOn)
	if err != nil {
		t.Fatal(err)
	}
	key := enrichQueryKey(providerCrossRef, "work/test", "https://api.crossref.org/works/10.1/mode")
	cache.put(key, true, true, crossRefWork{DOI: "10.1/mode"}, time.Now())
	for path, want := range map[string]os.FileMode{
		cache.path(key):               0o600,
		filepath.Dir(cache.path(key)): 0o700,
		cache.dir:                     0o700,
	} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", path, got, want)
		}
	}
}

// A cache key is the query that was sent, without the contact address: two
// titles that differ only in a hyphen are two questions, and the operator's
// email does not split one question in two.
func TestEnrichQueryKeyIsTheQuerySent(t *testing.T) {
	search := func(title, email string) enrichCacheKey {
		q := url.Values{"query.bibliographic": {title}, "rows": {"5"}}
		if email != "" {
			q.Set("mailto", email)
		}
		return enrichQueryKey(providerCrossRef, "doi-search", "https://api.crossref.org/works?"+q.Encode())
	}
	if search("Re-sign the Petition", "") == search("Resign the Petition", "") {
		t.Fatal("hyphenated and closed titles share a cache key")
	}
	if search("A Title", "me@example.org") != search("A Title", "") {
		t.Fatal("the contact address is part of the cache key")
	}
	if strings.Contains(search("A Title", "me@example.org").String(), "example.org") {
		t.Fatal("the contact address is stored in the cache key")
	}
	unpaywall := enrichQueryKey(enrichProviderUnpaywall, "oa-location", "https://api.unpaywall.org/v2/10.1/x?email=me%40example.org")
	if strings.Contains(unpaywall.String(), "example.org") {
		t.Fatalf("unpaywall key %q carries the email", unpaywall)
	}
}

// Each requested field keeps its own lifetime: a record without the field the
// lookup asked for is a 7-day negative answer for that field.
func TestEnrichCacheLifetimeFollowsTheRequestedField(t *testing.T) {
	t.Setenv("ZOTERO_HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/works/") {
			_, _ = w.Write([]byte(`{"message":{"title":["No Abstract Here"],"DOI":"10.1/x"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"id":"W1","doi":"https://doi.org/10.1/x","title":"No Abstract Here","concepts":[{"display_name":"Weak","score":0.1}]}]}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	withBase(t, &enrichOpenAlexBase, srv.URL)
	cache, err := newEnrichLookupCache(enrichCacheModeOn)
	if err != nil {
		t.Fatal(err)
	}
	s := testEnrichSession(http.DefaultClient)
	s.cache = cache
	ctx := t.Context()
	if _, ok, err := resolveAbstractViaCrossRef(ctx, s, "10.1/x"); err != nil || ok {
		t.Fatalf("crossref abstract ok=%v err=%v, want none", ok, err)
	}
	if _, found, err := lookupCrossRefWork(ctx, s, "10.1/x", "citation", nil); err != nil || !found {
		t.Fatalf("crossref citation found=%v err=%v", found, err)
	}
	if _, ok, err := resolveAbstractViaOpenAlex(ctx, s, "10.1/x", ""); err != nil || ok {
		t.Fatalf("openalex abstract ok=%v err=%v, want none", ok, err)
	}
	if _, ok, err := resolveSubjectsViaOpenAlex(ctx, s, "10.1/x", ""); err != nil || ok {
		t.Fatalf("openalex subjects ok=%v err=%v, want none", ok, err)
	}
	now := s.now()
	positive := func(provider, kind, rawURL string) bool {
		t.Helper()
		entry, ok := cache.get(enrichQueryKey(provider, kind, rawURL), now)
		if !ok {
			t.Fatalf("no cache entry for %s %s", provider, kind)
		}
		return entry.Positive
	}
	crossRefURL := enrichCrossRefBase + "/works/10.1%2Fx"
	openAlexURL := openAlexWorksURL("doi:10.1/x", "")
	if positive(providerCrossRef, "work/abstract", crossRefURL) {
		t.Error("a CrossRef work without an abstract was cached as a positive abstract answer")
	}
	if !positive(providerCrossRef, "work/citation", crossRefURL) {
		t.Error("a CrossRef record was not a positive citation answer")
	}
	if positive(providerOpenAlex, "work/abstract", openAlexURL) || positive(providerOpenAlex, "work/subjects", openAlexURL) {
		t.Error("an OpenAlex work without abstract or confident concepts was cached as positive")
	}
}

// A plain preview fills the cache; an explicit --dry-run reads it and writes
// nothing; --dry-run with --refresh neither reads nor writes.
func TestItemsEnrichExplicitDryRunOnlyReadsTheCache(t *testing.T) {
	srv, requests := countingCrossRefSearch(t)
	withBase(t, &enrichCrossRefBase, srv.URL)
	seedEnrichDOIQueue(t, map[string]string{"HITA2345": "Cached Paper"})
	args := []string{"--missing-doi", "--no-openalex", "--no-semantic-scholar"}
	cacheOf := func(journal map[string]json.RawMessage) enrichCacheSummary {
		t.Helper()
		var cache enrichCacheSummary
		if err := json.Unmarshal(journal["lookup_cache"], &cache); err != nil {
			t.Fatal(err)
		}
		return cache
	}

	_, journal, err := runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1, dryRun: true}, args...)
	if err != nil {
		t.Fatal(err)
	}
	if got := cacheOf(journal); got.Mode != enrichCacheModeReadOnly || got.Writes != 0 {
		t.Fatalf("--dry-run lookup_cache = %+v, want read-only with no writes", got)
	}
	if _, err := os.Stat(enrichCacheTestDir(t)); !os.IsNotExist(err) {
		t.Fatalf("cache dir stat err = %v, want --dry-run to create nothing", err)
	}

	if _, journal, err = runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1}, args...); err != nil {
		t.Fatal(err)
	}
	if got := cacheOf(journal); got.Writes != 1 {
		t.Fatalf("plain preview lookup_cache = %+v, want one write", got)
	}
	before := requests.Load()
	if _, journal, err = runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1, dryRun: true}, args...); err != nil {
		t.Fatal(err)
	}
	if got := cacheOf(journal); got.Hits != 1 || requests.Load() != before {
		t.Fatalf("--dry-run after a preview: lookup_cache = %+v, requests %d, want a cache hit and no request", got, requests.Load()-before)
	}
	if _, journal, err = runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1, dryRun: true}, append(args, "--refresh")...); err != nil {
		t.Fatal(err)
	}
	if got := cacheOf(journal); got.Mode != enrichCacheModeOff || requests.Load() != before+1 {
		t.Fatalf("--dry-run --refresh: lookup_cache = %+v, requests %d, want the cache off and one request", got, requests.Load()-before)
	}
}

// A CrossRef record without any field the item lacks, and an Unpaywall
// record without a link the attach mode can use, are short-lived answers.
func TestEnrichCacheLifetimeFollowsWhatTheModeCanUse(t *testing.T) {
	t.Setenv("ZOTERO_HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/works/") {
			_, _ = w.Write([]byte(`{"message":{"title":["Operator Title"],"DOI":"10.1/x"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"best_oa_location":{"url_for_pdf":"http://repository.example/x.pdf"}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	withBase(t, &enrichUnpaywallBase, srv.URL)
	cache, err := newEnrichLookupCache(enrichCacheModeOn)
	if err != nil {
		t.Fatal(err)
	}
	s := testEnrichSession(http.DefaultClient)
	s.cache = cache
	ctx := t.Context()
	data := map[string]any{"itemType": "journalArticle", "title": "Operator Title", "DOI": "10.1/x"}
	if _, _, err := resolveEnrichment(ctx, s, "missing_citation", "CITE2345", 1, data, "", false, false, "linked-url", ""); err != nil {
		t.Fatal(err)
	}
	if link, ok, err := resolvePDFViaUnpaywall(ctx, s, "10.1/x", "me@example.org"); err != nil || ok {
		t.Fatalf("linked-url link=%q ok=%v err=%v, want no usable HTTPS link", link, ok, err)
	}
	if link, ok, err := resolveDownloadPDFViaUnpaywall(ctx, s, "10.1/x", "me@example.org"); err != nil || !ok {
		t.Fatalf("linked-file link=%q ok=%v err=%v, want the http link", link, ok, err)
	}
	now := s.now()
	positive := func(provider, kind, rawURL string) bool {
		t.Helper()
		entry, ok := cache.get(enrichQueryKey(provider, kind, rawURL), now)
		if !ok {
			t.Fatalf("no cache entry for %s %s", provider, kind)
		}
		return entry.Positive
	}
	if positive(providerCrossRef, "work/citation", enrichCrossRefBase+"/works/10.1%2Fx") {
		t.Error("a CrossRef record with none of the missing fields was cached for 30 days")
	}
	unpaywallURL := enrichUnpaywallBase + "/10.1%2Fx?email=me%40example.org"
	if positive(enrichProviderUnpaywall, "oa-location/linked-url", unpaywallURL) {
		t.Error("an http-only Unpaywall record was cached as a usable linked-url answer")
	}
	if !positive(enrichProviderUnpaywall, "oa-location/linked-file", unpaywallURL) {
		t.Error("an http Unpaywall link was not a usable linked-file answer")
	}
}

// A keyed OpenAlex answer is cached without the key.
func TestEnrichKeyedOpenAlexAnswerIsCachedWithoutTheKey(t *testing.T) {
	const key = "openalex-secret-key-value"
	t.Setenv("ZOTERO_HOME", t.TempDir())
	t.Setenv(enrichOpenAlexKeyEnv, key)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"id":"W1","doi":"https://doi.org/10.1/x","title":"T","abstract_inverted_index":{"An":[0],"abstract":[1]}}]}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichOpenAlexBase, srv.URL)
	cache, err := newEnrichLookupCache(enrichCacheModeOn)
	if err != nil {
		t.Fatal(err)
	}
	s := newEnrichSession(enrichSessionOptions{httpClient: http.DefaultClient, cache: cache})
	if s.openAlexKey != key {
		t.Fatalf("session key = %q, want it read from the environment", s.openAlexKey)
	}
	if _, ok, err := resolveAbstractViaOpenAlex(t.Context(), s, "10.1/x", ""); err != nil || !ok {
		t.Fatalf("abstract ok=%v err=%v", ok, err)
	}
	files := 0
	err = filepath.WalkDir(enrichCacheTestDir(t), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		body, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(body), key) {
			t.Errorf("cache entry %s carries the API key", path)
		}
		return nil
	})
	if err != nil || files == 0 {
		t.Fatalf("walk err=%v files=%d, want at least one entry", err, files)
	}
}
