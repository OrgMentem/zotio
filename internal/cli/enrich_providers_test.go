// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// openAlexBudgetBody is OpenAlex's reply once the keyless daily budget is
// spent, as measured.
const openAlexBudgetBody = `{"error":"Rate limit exceeded","message":"Insufficient budget. This request has no API key, so it counts against the free daily budget shared by everyone on your network's IP address, and that budget is used up ($0 remaining; resets at midnight UTC)."}`

func openAlexBudgetSpentHeaders(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "19360")
	w.Header().Set("X-RateLimit-Limit", "1000")
	w.Header().Set("X-RateLimit-Remaining", "0")
	w.Header().Set("X-RateLimit-Credits-Required", "10")
	w.Header().Set("X-RateLimit-Reset", "19360")
}

// A spent OpenAlex budget gives the provider up at once, with one warning
// that says when the budget resets and that a key gives a budget of its own.
func TestEnrichOpenAlexSpentBudgetIsActionable(t *testing.T) {
	t.Setenv(enrichOpenAlexKeyEnv, "")
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		openAlexBudgetSpentHeaders(w)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(openAlexBudgetBody))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichOpenAlexBase, srv.URL)

	clock := newFakeEnrichClock()
	s := clock.session(http.DefaultClient)
	for _, title := range []string{"One", "Two", "Three"} {
		_, err := resolveDOIViaOpenAlex(context.Background(), s, map[string]any{"title": title}, "")
		var lookup *enrichLookupError
		if !errors.As(err, &lookup) || !lookup.Unavailable {
			t.Fatalf("err = %v, want OpenAlex unavailable", err)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want one request and then none", got)
	}
	if waits := clock.Waits(); len(waits) != 0 {
		t.Fatalf("waits = %v, want no wait for a budget that resets in hours", waits)
	}
	warnings := s.unavailableWarnings()
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want exactly one", warnings)
	}
	for _, want := range []string{"OpenAlex", "budget", "resets in 5h23m0s", enrichOpenAlexKeyEnv} {
		if !strings.Contains(warnings[0], want) {
			t.Fatalf("warning %q does not say %q", warnings[0], want)
		}
	}
}

// Credit headers on a successful answer stop the next request before it is
// refused.
func TestEnrichOpenAlexLowCreditsStopBeforeTheRefusal(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "5")
		w.Header().Set("X-RateLimit-Credits-Required", "10")
		w.Header().Set("X-RateLimit-Reset", "3600")
		_, _ = w.Write([]byte(`{"results":[{"doi":"https://doi.org/10.9/oa","title":"One"}]}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichOpenAlexBase, srv.URL)

	s := testEnrichSession(http.DefaultClient)
	if m, err := resolveDOIViaOpenAlex(context.Background(), s, map[string]any{"title": "One"}, ""); err != nil || m.DOI != "10.9/oa" {
		t.Fatalf("first lookup: match=%+v err=%v, want the answer in hand used", m, err)
	}
	if _, err := resolveDOIViaOpenAlex(context.Background(), s, map[string]any{"title": "Two"}, ""); err == nil {
		t.Fatal("second lookup was sent although the credits could not pay for it")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
}

// OPENALEX_API_KEY is sent as a bearer header and appears nowhere else: not
// in the URL, the output, the errors or the cache.
func TestEnrichOpenAlexKeyIsABearerHeaderOnly(t *testing.T) {
	const key = "openalex-secret-key-value"
	t.Setenv(enrichOpenAlexKeyEnv, key)
	var sawBearer, sawInURL atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawBearer.Store(r.Header.Get("Authorization") == "Bearer "+key)
		sawInURL.Store(strings.Contains(r.URL.String(), key))
		openAlexBudgetSpentHeaders(w)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL+"/crossref-unused")
	withBase(t, &enrichOpenAlexBase, srv.URL)
	seedEnrichDOIQueue(t, map[string]string{"AAAA2345": "One"})

	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--missing-doi", "--providers", "openalex"})
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	err := cmd.Execute()
	if !sawBearer.Load() || sawInURL.Load() {
		t.Fatalf("bearer=%v inURL=%v, want the key in the Authorization header only", sawBearer.Load(), sawInURL.Load())
	}
	for _, text := range []string{out.String(), errOut.String(), errString(err)} {
		if strings.Contains(text, key) {
			t.Fatalf("output carries the key:\n%s", text)
		}
	}
	if !strings.Contains(out.String(), "daily budget of the key in "+enrichOpenAlexKeyEnv) {
		t.Fatalf("output = %s, want the key's own budget named as spent", out.String())
	}
	dir, dirErr := enrichCacheDir()
	if dirErr != nil {
		t.Fatal(dirErr)
	}
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if data, readErr := os.ReadFile(path); readErr == nil && bytes.Contains(data, []byte(key)) {
				t.Fatalf("cache file %s carries the key", path)
			}
		}
		return nil
	})
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Every refusal halves the pace for the rest of the run; a streak of answers
// takes it back one step at a time, never past the floor.
func TestEnrichPaceSlowsOnRefusalAndRecoversOnAStreak(t *testing.T) {
	p := &enrichProvider{floor: 100 * time.Millisecond, factor: 1, budget: time.Hour}
	interval := func() time.Duration {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.intervalLocked()
	}
	p.refused(http.StatusTooManyRequests, time.Time{})
	if got := interval(); got != 200*time.Millisecond {
		t.Fatalf("after one 429: interval = %v, want 200ms", got)
	}
	p.refused(http.StatusServiceUnavailable, time.Time{})
	if got := interval(); got != 400*time.Millisecond {
		t.Fatalf("after a 503: interval = %v, want 400ms", got)
	}
	for range enrichPaceRecoverAfter - 1 {
		p.answered()
	}
	if got := interval(); got != 400*time.Millisecond {
		t.Fatalf("before the streak completes: interval = %v, want 400ms", got)
	}
	p.answered()
	if got := interval(); got != 300*time.Millisecond {
		t.Fatalf("after one streak: interval = %v, want one floor less (300ms)", got)
	}
	for range 10 * enrichPaceRecoverAfter {
		p.answered()
	}
	if got := interval(); got != 100*time.Millisecond {
		t.Fatalf("after long success: interval = %v, want the floor", got)
	}
	for range 10 {
		p.refused(http.StatusTooManyRequests, time.Time{})
	}
	if got := interval(); got != time.Duration(enrichPaceMaxFactor)*100*time.Millisecond {
		t.Fatalf("after many refusals: interval = %v, want the cap", got)
	}
}

// After a 429 the next send waits the doubled interval, on the real wait
// path with an injected clock.
func TestEnrichRefusalDoublesTheNextWait(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichOpenAlexBase, srv.URL)
	clock := newFakeEnrichClock()
	s := clock.session(http.DefaultClient)
	s.provider(providerOpenAlex).budget = time.Hour // the backoff is not the subject
	if _, err := resolveDOIViaOpenAlex(context.Background(), s, map[string]any{"title": "One"}, ""); err != nil {
		t.Fatal(err)
	}
	before := len(clock.Waits())
	if _, err := resolveDOIViaOpenAlex(context.Background(), s, map[string]any{"title": "Two"}, ""); err != nil {
		t.Fatal(err)
	}
	if waits := clock.Waits()[before:]; len(waits) != 1 || waits[0] != 400*time.Millisecond {
		t.Fatalf("waits = %v, want one wait of the doubled 400ms interval", waits)
	}
}

// blockingServer holds every request until release closes; release closes on
// every exit path of the test, before the server shuts down.
func blockingServer(t *testing.T, onRequest func(), body string, headers map[string]string) (*httptest.Server, func()) {
	t.Helper()
	release := make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		onRequest()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(free) // runs first: cleanups run last-in first-out
	return srv, free
}

// CrossRef's X-Concurrency-Limit caps requests in flight.
func TestEnrichConcurrencyLimitIsHonoured(t *testing.T) {
	var inFlight, peak atomic.Int32
	srv, free := blockingServer(t, func() {
		n := inFlight.Add(1)
		for {
			old := peak.Load()
			if n <= old || peak.CompareAndSwap(old, n) {
				break
			}
		}
	}, `{"message":{"title":["T"],"DOI":"10.1/x"}}`, map[string]string{"X-Concurrency-Limit": "1"})
	withBase(t, &enrichCrossRefBase, srv.URL)
	s := newFakeEnrichClock().session(http.DefaultClient)
	s.provider(providerCrossRef).concurrency = 2

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 4)
	for _, doi := range []string{"10.1/a", "10.1/b", "10.1/c", "10.1/d"} {
		go func() {
			_, _, err := lookupCrossRefWork(ctx, s, doi, "abstract", nil)
			done <- err
		}()
	}
	deadline := time.After(5 * time.Second)
	for inFlight.Load() < 2 {
		select {
		case <-deadline:
			t.Fatal("two requests never went out together")
		case <-time.After(time.Millisecond):
		}
	}
	// Give a third request the chance to break the limit before releasing.
	time.Sleep(50 * time.Millisecond)
	if got := peak.Load(); got != 2 {
		t.Fatalf("peak in flight = %d before release, want the limit of 2", got)
	}
	inFlight.Store(0)
	free()
	for range 4 {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a lookup never finished")
		}
	}
	if got := peak.Load(); got != 2 {
		t.Fatalf("peak in flight = %d, want the limit of 2", got)
	}
	if got := s.provider(providerCrossRef).concurrency; got != 1 {
		t.Fatalf("concurrency = %d, want the advertised 1 adopted", got)
	}
}

// A lookup waiting for a concurrency slot stops at once when cancelled.
func TestEnrichConcurrencyWaitStopsOnCancellation(t *testing.T) {
	var started atomic.Int32
	srv, _ := blockingServer(t, func() { started.Add(1) }, `{"message":{"title":["T"],"DOI":"10.1/x"}}`, nil)
	withBase(t, &enrichCrossRefBase, srv.URL)
	s := newFakeEnrichClock().session(http.DefaultClient)
	s.provider(providerCrossRef).concurrency = 1

	holder, stopHolder := context.WithCancel(context.Background())
	defer stopHolder()
	go func() { _, _, _ = lookupCrossRefWork(holder, s, "10.1/a", "abstract", nil) }()
	deadline := time.After(5 * time.Second)
	for started.Load() < 1 {
		select {
		case <-deadline:
			t.Fatal("the first request never went out")
		case <-time.After(time.Millisecond):
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	_, _, err := lookupCrossRefWork(ctx, s, "10.1/b", "abstract", nil)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("returned after %v, want the slot wait cut short", elapsed)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if started.Load() != 1 {
		t.Fatalf("requests = %d, want the waiting lookup never sent", started.Load())
	}
}

// --providers crossref consults CrossRef alone: every consulted provider
// answered, so a no-match is not_found and the run exits 0.
func TestItemsEnrichProvidersFlagLimitsTheRun(t *testing.T) {
	crossRef := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"items":[{"title":["Found Here"],"DOI":"10.1/found"}]}}`))
	}))
	t.Cleanup(crossRef.Close)
	var others atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		others.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(other.Close)
	withBase(t, &enrichCrossRefBase, crossRef.URL)
	withBase(t, &enrichOpenAlexBase, other.URL)
	withBase(t, &enrichSemanticScholarBase, other.URL)
	seedEnrichDOIQueue(t, map[string]string{"FNDA2345": "Found Here", "MSNG2345": "Not Anywhere"})

	env, journal, err := runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1}, "--missing-doi", "--providers", "crossref")
	if err != nil {
		t.Fatalf("exit = %d (err %v), want 0", ExitCode(err), err)
	}
	if others.Load() != 0 {
		t.Fatalf("%d request(s) went to providers --providers left out", others.Load())
	}
	if len(env.Plan.Operations) != 1 {
		t.Fatalf("plan = %+v, want the found item", env.Plan.Operations)
	}
	if o := decodeEnrichOutcomes(t, journal)["MSNG2345"]; o.Outcome != enrichOutcomeNotFound {
		t.Fatalf("outcome = %+v, want not_found", o)
	}
}

func TestItemsEnrichProvidersFlagValidation(t *testing.T) {
	for _, args := range [][]string{
		{"--missing-doi", "--providers", "crossref,nosuch"},
		{"--missing-doi", "--providers", "pubmed"},
		{"--missing-doi", "--missing-citation", "--providers", "openalex"},
		{"--missing-doi", "--providers", " , "},
		{"--missing-doi", "--providers", "openalex", "--no-openalex"},
		{"--missing-subjects", "--no-openalex"},
		{"--missing-doi", "--providers", "semantic_scholar", "--no-semantic-scholar"},
		{"--validate", "--providers", "openalex"},
		{"--validate", "--missing-doi"},
	} {
		cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs(args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.Execute(); ExitCode(err) != 2 {
			t.Errorf("%v: exit = %d (err %v), want usage 2", args, ExitCode(err), err)
		}
	}
}

// The human summary groups incomplete items under one reason.
func TestRenderEnrichOutcomesSummarisesIncompleteItems(t *testing.T) {
	reason := "no match at CrossRef; OpenAlex and Semantic Scholar not consulted"
	outcomes := []enrichOutcome{{Key: "A", Outcome: enrichOutcomeResolved}}
	for range 3 {
		outcomes = append(outcomes, enrichOutcome{Key: "B", Category: "missing_doi", Outcome: enrichOutcomeIncomplete, Reason: reason})
	}
	var out bytes.Buffer
	renderEnrichOutcomes(&out, outcomes, nil, enrichCacheSummary{Mode: enrichCacheModeOn})
	if want := "1 resolved · 0 not found · 3 incomplete (" + reason + ") · 0 failed"; !strings.Contains(out.String(), want) {
		t.Fatalf("summary = %q, want it to contain %q", out.String(), want)
	}
	if summary := enrichOutcomeSummary(outcomes); summary != "missing_doi: 3 item(s) incomplete: "+reason {
		t.Fatalf("error summary = %q, want one grouped clause", summary)
	}
}
