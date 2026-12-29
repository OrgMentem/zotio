// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
)

// Package tests never wait in real time for provider pacing or backoff: every
// session runs on a fake clock that moves only when the production wait loop
// sleeps, so the loop itself (acquire, sleep, ask again) still runs as it does
// in production. A test that measures waits installs its own fakeEnrichClock;
// a test that needs a real, cancellable wait sets the session's sleep itself.
func init() {
	clock := newFakeEnrichClock()
	enrichNow, enrichSleep = clock.Now, clock.Sleep
}

// testEnrichSession is a run with no lookup cache on the package's fake clock.
func testEnrichSession(c *http.Client) *enrichSession {
	return newEnrichSession(enrichSessionOptions{httpClient: c})
}

// fakeEnrichClock is a clock that moves only when the code under test
// sleeps, and records every wait.
type fakeEnrichClock struct {
	mu    sync.Mutex
	now   time.Time
	waits []time.Duration
}

func newFakeEnrichClock() *fakeEnrichClock {
	return &fakeEnrichClock{now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeEnrichClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeEnrichClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.waits = append(c.waits, d)
	c.mu.Unlock()
	return nil
}

func (c *fakeEnrichClock) Waits() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.waits...)
}

// install points the package seams at the fake clock for one test, so a CLI
// run builds its session on it.
func (c *fakeEnrichClock) install(t *testing.T) {
	t.Helper()
	oldNow, oldSleep, oldJitter := enrichNow, enrichSleep, enrichJitter
	enrichNow, enrichSleep = c.Now, c.Sleep
	enrichJitter = func(time.Duration) time.Duration { return 0 }
	t.Cleanup(func() { enrichNow, enrichSleep, enrichJitter = oldNow, oldSleep, oldJitter })
}

func (c *fakeEnrichClock) session(httpClient *http.Client) *enrichSession {
	s := testEnrichSession(httpClient)
	s.now, s.sleep = c.Now, c.Sleep
	s.jitter = func(time.Duration) time.Duration { return 0 }
	return s
}

// A 429 with Retry-After: 1 is waited out once, then the retry answers.
func TestEnrichProviderHonoursRetryAfterThenSucceeds(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"doi":"https://doi.org/10.9/oa","title":"Paced Paper"}]}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichOpenAlexBase, srv.URL)

	clock := newFakeEnrichClock()
	s := clock.session(http.DefaultClient)
	m, err := resolveDOIViaOpenAlex(context.Background(), s, map[string]any{"title": "Paced Paper"}, "")
	if err != nil || m.DOI != "10.9/oa" {
		t.Fatalf("match = %+v err = %v, want the DOI after one retry", m, err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2", got)
	}
	if waits := clock.Waits(); len(waits) != 1 || waits[0] != time.Second {
		t.Fatalf("waits = %v, want exactly one 1s wait from Retry-After", waits)
	}
	if st := s.providerSummary()[providerOpenAlex]; st.Retries != 1 || st.RateLimited != 1 || st.Requests != 2 || st.Unavailable {
		t.Fatalf("stats = %+v, want 2 requests, 1 retry, 1 rate limit", st)
	}
}

// CrossRef's advertised limit replaces the starting pace, at half the
// advertised rate: the limit is shared by everyone on the address.
func TestEnrichCrossRefAdoptsAdvertisedRateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Rate-Limit-Limit", "10")
		w.Header().Set("X-Rate-Limit-Interval", "1s")
		_, _ = w.Write([]byte(`{"message":{"title":["T"]}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)

	clock := newFakeEnrichClock()
	s := clock.session(http.DefaultClient)
	for _, doi := range []string{"10.1/a", "10.1/b", "10.1/c"} {
		if _, found, err := lookupCrossRefWork(context.Background(), s, doi, "abstract", nil); err != nil || !found {
			t.Fatalf("lookup %s: found=%v err=%v", doi, found, err)
		}
	}
	// The first send is immediate; after it half the advertised 10 per
	// second (200ms apart) replaces the 1-per-second start.
	waits := clock.Waits()
	if len(waits) != 2 || waits[0] != 200*time.Millisecond || waits[1] != 200*time.Millisecond {
		t.Fatalf("waits = %v, want two 200ms waits at half the advertised pace", waits)
	}
}

// Without headers CrossRef stays at its conservative start.
func TestEnrichCrossRefStartsConservative(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"title":["T"]}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)

	clock := newFakeEnrichClock()
	s := clock.session(http.DefaultClient)
	for _, doi := range []string{"10.1/a", "10.1/b"} {
		if _, _, err := lookupCrossRefWork(context.Background(), s, doi, "abstract", nil); err != nil {
			t.Fatal(err)
		}
	}
	if waits := clock.Waits(); len(waits) != 1 || waits[0] != time.Second {
		t.Fatalf("waits = %v, want one 1s wait", waits)
	}
}

// A cancelled run stops waiting at once, even inside a long Retry-After.
func TestEnrichBackoffWaitStopsOnCancellation(t *testing.T) {
	// A keyed run waits out Retry-After; a keyless one never waits.
	t.Setenv(enrichSemanticScholarKeyEnv, "test-key")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichSemanticScholarBase, srv.URL)

	s := testEnrichSession(http.DefaultClient)
	s.sleep = sleepWithContext
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	_, err := resolveDOIViaSemanticScholar(ctx, s, map[string]any{"title": "Slow"})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("returned after %v, want the wait cut short by cancellation", elapsed)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// seedEnrichDOIQueue seeds missing-DOI items with the given titles.
func seedEnrichDOIQueue(t *testing.T, items map[string]string) {
	t.Helper()
	raws := make([]json.RawMessage, 0, len(items))
	for key, title := range items {
		raw, err := json.Marshal(map[string]any{"key": key, "version": 1, "data": map[string]any{"key": key, "itemType": "journalArticle", "title": title}})
		if err != nil {
			t.Fatal(err)
		}
		raws = append(raws, raw)
	}
	_ = seedEnrichWorkQueueStore(t, raws)
}

func runEnrichCLI(t *testing.T, flags *rootFlags, args ...string) (mutation.Envelope, map[string]json.RawMessage, error) {
	t.Helper()
	cmd := newItemsEnrichCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs(args)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	var env mutation.Envelope
	if decodeErr := json.Unmarshal(out.Bytes(), &env); decodeErr != nil {
		t.Fatalf("decode %q: %v (command err=%v)", out.String(), decodeErr, err)
	}
	var journal map[string]json.RawMessage
	if raw, _ := json.Marshal(env.Journal); string(raw) != "null" {
		if decodeErr := json.Unmarshal(raw, &journal); decodeErr != nil {
			t.Fatalf("decode journal: %v", decodeErr)
		}
	}
	return env, journal, err
}

func decodeEnrichOutcomes(t *testing.T, journal map[string]json.RawMessage) map[string]enrichOutcome {
	t.Helper()
	var outcomes []enrichOutcome
	if err := json.Unmarshal(journal["outcomes"], &outcomes); err != nil {
		t.Fatalf("decode outcomes %s: %v", journal["outcomes"], err)
	}
	byKey := map[string]enrichOutcome{}
	for _, o := range outcomes {
		byKey[o.Key] = o
	}
	return byKey
}

// A keyed provider that always answers 429 spends its wait budget and is
// skipped for the remaining items; the items CrossRef resolved are planned,
// and the items CrossRef answered with "no match" are incomplete, not
// failed. The run is a partial read (exit 13) and names the skipped provider
// once.
func TestItemsEnrichRateLimitedProviderIsSkippedAndPlanSurvives(t *testing.T) {
	t.Setenv(enrichSemanticScholarKeyEnv, "test-key")
	clock := newFakeEnrichClock()
	clock.install(t)
	crossRef := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"items":[{"title":["Found By CrossRef"],"DOI":"10.1/found"}]}}`))
	}))
	t.Cleanup(crossRef.Close)
	var s2Requests atomic.Int32
	s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s2Requests.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(s2.Close)
	withBase(t, &enrichCrossRefBase, crossRef.URL)
	withBase(t, &enrichSemanticScholarBase, s2.URL)

	items := map[string]string{"FOUND234": "Found By CrossRef"}
	misses := []string{"MISSAAAA", "MISSBBBB", "MISSCCCC", "MISSDDDD", "MISSEEEE", "MISSFFFF", "MISSGGGG", "MISSHHHH"}
	for _, key := range misses {
		items[key] = "Unknown Work " + key
	}
	seedEnrichDOIQueue(t, items)

	env, journal, err := runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1}, "--missing-doi", "--no-openalex", "--limit", "0")
	if ExitCode(err) != 13 {
		t.Fatalf("exit = %d (err %v), want 13 for a partial read", ExitCode(err), err)
	}
	if len(env.Plan.Operations) != 1 || env.Plan.Operations[0].Key != "FOUND234" {
		t.Fatalf("plan = %+v, want the CrossRef-resolved item planned", env.Plan.Operations)
	}
	if got := int(s2Requests.Load()); got >= 3*len(misses) {
		t.Fatalf("Semantic Scholar requests = %d, want the provider skipped once its budget is spent", got)
	}
	var providers map[string]enrichProviderStats
	if err := json.Unmarshal(journal["providers"], &providers); err != nil {
		t.Fatal(err)
	}
	if st := providers[providerSemanticScholar]; !st.Unavailable || st.RateLimited == 0 {
		t.Fatalf("semantic scholar stats = %+v, want unavailable after rate limits", st)
	}
	outcomes := decodeEnrichOutcomes(t, journal)
	if o := outcomes["FOUND234"]; o.Outcome != enrichOutcomeResolved {
		t.Fatalf("FOUND234 outcome = %+v, want resolved", o)
	}
	for _, key := range misses {
		o := outcomes[key]
		if o.Outcome != enrichOutcomeIncomplete || len(o.AnsweredBy) != 1 || o.AnsweredBy[0] != "CrossRef" ||
			len(o.NotConsulted) != 1 || o.NotConsulted[0].Provider != "Semantic Scholar" {
			t.Fatalf("%s outcome = %+v, want incomplete: answered by CrossRef, Semantic Scholar not consulted", key, o)
		}
		if want := "no match at CrossRef; Semantic Scholar not consulted"; o.Reason != want {
			t.Fatalf("%s reason = %q, want %q", key, o.Reason, want)
		}
	}
	if env.Error == nil || env.Error.Code != "enrich_lookup_incomplete" || strings.Contains(env.Error.Message, "MISS") {
		t.Fatalf("error = %+v, want one grouped incomplete message without per-item lines", env.Error)
	}
	if n := strings.Count(strings.Join(env.Warnings, "\n"), "Semantic Scholar was skipped"); n != 1 {
		t.Fatalf("warnings = %v, want the skipped provider named exactly once", env.Warnings)
	}
}

// Without a key Semantic Scholar is best effort: one attempt per lookup, no
// retry wait, and skipped after three 429s in a row, with a warning naming
// the variable.
func TestEnrichKeylessSemanticScholarIsBestEffort(t *testing.T) {
	t.Setenv(enrichSemanticScholarKeyEnv, "")
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichSemanticScholarBase, srv.URL)

	clock := newFakeEnrichClock()
	s := clock.session(http.DefaultClient)
	for i, title := range []string{"One", "Two", "Three", "Four", "Five"} {
		_, err := resolveDOIViaSemanticScholar(context.Background(), s, map[string]any{"title": title})
		var lookup *enrichLookupError
		if !errors.As(err, &lookup) {
			t.Fatalf("lookup %d: err = %v, want a lookup error", i, err)
		}
		if wantDown := i >= 2; lookup.Unavailable != wantDown {
			t.Fatalf("lookup %d: unavailable = %v, want %v", i, lookup.Unavailable, wantDown)
		}
	}
	if got := requests.Load(); got != 3 {
		t.Fatalf("requests = %d, want one per lookup until the third 429", got)
	}
	for _, wait := range clock.Waits() {
		if wait >= 5*time.Second {
			t.Fatalf("waits = %v, want no Retry-After wait without a key", clock.Waits())
		}
	}
	if warnings := s.unavailableWarnings(); len(warnings) != 1 || !strings.Contains(warnings[0], enrichSemanticScholarKeyEnv) {
		t.Fatalf("warnings = %v, want one naming %s", warnings, enrichSemanticScholarKeyEnv)
	}
}

// When every provider is rate-limited nothing can be looked up: exit 7 and
// no plan.
func TestItemsEnrichAllProvidersRateLimitedExitsSeven(t *testing.T) {
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(limited.Close)
	withBase(t, &enrichCrossRefBase, limited.URL)
	withBase(t, &enrichOpenAlexBase, limited.URL)
	withBase(t, &enrichSemanticScholarBase, limited.URL)
	seedEnrichDOIQueue(t, map[string]string{"AAAA2345": "One", "BBBB2345": "Two"})

	env, journal, err := runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1}, "--missing-doi")
	if ExitCode(err) != 7 {
		t.Fatalf("exit = %d (err %v), want 7", ExitCode(err), err)
	}
	if len(env.Plan.Operations) != 0 {
		t.Fatalf("plan = %+v, want none", env.Plan.Operations)
	}
	if env.Error == nil || env.Error.Code != "enrich_lookup_failed" {
		t.Fatalf("error = %+v, want enrich_lookup_failed", env.Error)
	}
	for key, o := range decodeEnrichOutcomes(t, journal) {
		if o.Outcome != enrichOutcomeLookupFailed {
			t.Fatalf("%s outcome = %+v, want lookup_failed", key, o)
		}
	}
}

// A provider outage that is not a rate limit, with nothing answered, keeps
// the upstream exit 5.
func TestItemsEnrichTotalOutageExitsFive(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(down.Close)
	withBase(t, &enrichCrossRefBase, down.URL)
	seedEnrichDOIQueue(t, map[string]string{"AAAA2345": "One"})

	_, _, err := runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1}, "--missing-doi", "--no-openalex", "--no-semantic-scholar")
	if ExitCode(err) != 5 {
		t.Fatalf("exit = %d (err %v), want 5", ExitCode(err), err)
	}
}

// Advertised limits are clamped: a huge limit cannot switch pacing off and a
// huge interval cannot stall the run.
func TestEnrichCrossRefAdvertisedRateIsClamped(t *testing.T) {
	for _, tc := range []struct {
		limit, interval string
		want            time.Duration
	}{
		{"1000000001", "1s", 20 * time.Millisecond},
		{"1", "1h", 5 * time.Second},
		{"3", "1s", 666666667 * time.Nanosecond},
	} {
		p := &enrichProvider{floor: time.Second, factor: 1}
		p.adoptRateHeaders(http.Header{"X-Rate-Limit-Limit": {tc.limit}, "X-Rate-Limit-Interval": {tc.interval}}, time.Now())
		if p.floor != tc.want {
			t.Errorf("limit %s per %s: floor = %v, want %v", tc.limit, tc.interval, p.floor, tc.want)
		}
	}
}

// A Retry-After longer than the whole budget gives the provider up at once,
// without sleeping; a later lookup skips it without a request.
func TestEnrichRetryAfterBeyondBudgetMarksUnavailableAtOnce(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichOpenAlexBase, srv.URL)

	clock := newFakeEnrichClock()
	s := clock.session(http.DefaultClient)
	_, err := resolveDOIViaOpenAlex(context.Background(), s, map[string]any{"title": "One"}, "")
	var lookup *enrichLookupError
	if !errors.As(err, &lookup) || !lookup.Unavailable || !lookup.RateLimited {
		t.Fatalf("err = %v, want the provider marked unavailable after a rate limit", err)
	}
	if waits := clock.Waits(); len(waits) != 0 {
		t.Fatalf("waits = %v, want no sleep before giving up", waits)
	}
	if _, err := resolveDOIViaOpenAlex(context.Background(), s, map[string]any{"title": "Two"}, ""); !errors.As(err, &lookup) || !lookup.Unavailable {
		t.Fatalf("second lookup err = %v, want the provider skipped", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
}

// The last refusal of a lookup still holds the provider, so the next item
// waits out the window instead of sending inside it.
func TestEnrichLastRefusalStillHoldsTheProvider(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "10")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichOpenAlexBase, srv.URL)

	clock := newFakeEnrichClock()
	s := clock.session(http.DefaultClient)
	s.provider(providerOpenAlex).budget = time.Hour
	if _, err := resolveDOIViaOpenAlex(context.Background(), s, map[string]any{"title": "One"}, ""); err == nil {
		t.Fatal("want the third refusal reported")
	}
	before := len(clock.Waits())
	_, _ = resolveDOIViaOpenAlex(context.Background(), s, map[string]any{"title": "Two"}, "")
	waits := clock.Waits()
	if len(waits) <= before || waits[before] != 10*time.Second {
		t.Fatalf("waits = %v, want the next lookup to wait the 10s window first", waits)
	}
}

// Two requests in flight are refused with the same Retry-After: the window is
// paid once, so the second refusal must not give the provider up.
func TestEnrichConcurrentRefusalsPayOneWindow(t *testing.T) {
	clock := newFakeEnrichClock()
	p := clock.session(http.DefaultClient).provider(providerOpenAlex)
	p.budget = time.Minute
	now := clock.Now()
	if !p.hold(now, 40*time.Second) {
		t.Fatal("first hold refused inside the budget")
	}
	if wait, _, err := p.acquire(now); err != nil || wait != 40*time.Second {
		t.Fatalf("acquire = %s, %v; want the 40s window", wait, err)
	}
	if !p.hold(now.Add(100*time.Millisecond), 40*time.Second) {
		t.Fatal("second refusal of the same window gave the provider up")
	}
	if p.hold(now.Add(100*time.Millisecond), 61*time.Second) {
		t.Fatal("a window 21s beyond the paid one fits a 20s budget")
	}
}

// Retry-After as an HTTP date is honoured; a date already past falls back
// to the backoff instead of retrying at once.
func TestEnrichRetryAfterHTTPDateAndPastDate(t *testing.T) {
	clock := newFakeEnrichClock()
	s := clock.session(http.DefaultClient)
	future := http.Header{"Retry-After": {clock.Now().Add(7 * time.Second).Format(http.TimeFormat)}}
	if wait, ok := s.retryAfter(future); !ok || wait != 7*time.Second {
		t.Fatalf("future date: wait=%v ok=%v, want 7s", wait, ok)
	}
	past := http.Header{"Retry-After": {clock.Now().Add(-time.Minute).Format(http.TimeFormat)}}
	if _, ok := s.retryAfter(past); ok {
		t.Fatal("a past date was taken as a server delay")
	}

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("Retry-After", clock.Now().Add(-time.Minute).Format(http.TimeFormat))
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichOpenAlexBase, srv.URL)
	if _, err := resolveDOIViaOpenAlex(context.Background(), s, map[string]any{"title": "Past"}, ""); err != nil {
		t.Fatal(err)
	}
	if waits := clock.Waits(); len(waits) != 1 || waits[0] != enrichBackoffBase {
		t.Fatalf("waits = %v, want one %v backoff", waits, enrichBackoffBase)
	}
}

// enrichWorkerKey marks the second worker's context in the concurrency test.
type enrichWorkerKey struct{}

// A worker that is already waiting for its turn rechecks the provider when
// it wakes: a Retry-After another worker received meanwhile holds it too.
func TestEnrichWaitingWorkerHonoursAHoldSetWhileItSlept(t *testing.T) {
	clock := newFakeEnrichClock()
	released := make(chan struct{})
	bSleeping := make(chan struct{})
	bProgress := make(chan struct{}, 8)
	var sawB atomic.Bool
	sleep := func(ctx context.Context, d time.Duration) error {
		if ctx.Value(enrichWorkerKey{}) != nil {
			if sawB.CompareAndSwap(false, true) {
				close(bSleeping)
				<-released
			} else {
				bProgress <- struct{}{}
			}
		} else if d >= 30*time.Second {
			// Worker A has received its 429 and set the hold: let B wake
			// now, inside the window, and let it act before A moves on.
			close(released)
			select {
			case <-bProgress:
			case <-time.After(5 * time.Second):
			}
		}
		return clock.Sleep(ctx, d)
	}

	var aRequests atomic.Int32
	var bSentAt atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, "Worker+B") {
			bSentAt.Store(clock.Now().UnixNano())
			select {
			case bProgress <- struct{}{}:
			default:
			}
			_, _ = w.Write([]byte(`{"results":[]}`))
			return
		}
		if aRequests.Add(1) == 1 {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichOpenAlexBase, srv.URL)

	s := clock.session(http.DefaultClient)
	s.sleep = sleep
	p := s.provider(providerOpenAlex)
	p.last = clock.Now() // a send just went out: B must wait one interval
	start := clock.Now()

	bDone := make(chan error, 1)
	go func() {
		ctx := context.WithValue(context.Background(), enrichWorkerKey{}, true)
		_, err := resolveDOIViaOpenAlex(ctx, s, map[string]any{"title": "Worker B"}, "")
		bDone <- err
	}()
	<-bSleeping
	if _, err := resolveDOIViaOpenAlex(context.Background(), s, map[string]any{"title": "Worker A"}, ""); err != nil {
		t.Fatalf("worker A: %v", err)
	}
	if err := <-bDone; err != nil {
		t.Fatalf("worker B: %v", err)
	}
	// A was refused at start+200ms with Retry-After: 30, so nothing may go
	// out before start+30.2s.
	holdEnd := start.Add(200*time.Millisecond + 30*time.Second)
	if sent := time.Unix(0, bSentAt.Load()); sent.Before(holdEnd) {
		t.Fatalf("worker B sent at +%v, inside the Retry-After window that ends at +%v", sent.Sub(start), holdEnd.Sub(start))
	}
}

// A body with bytes after its JSON document is not an answer and is not
// cached.
func TestEnrichTrailingGarbageIsNotAnAnswer(t *testing.T) {
	t.Setenv("ZOTERO_HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"title":["T"],"DOI":"10.1/x","abstract":"A"}} trailing garbage`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	cache, err := newEnrichLookupCache(enrichCacheModeOn)
	if err != nil {
		t.Fatal(err)
	}
	s := testEnrichSession(http.DefaultClient)
	s.cache = cache
	if _, _, err := resolveAbstractViaCrossRef(context.Background(), s, "10.1/x"); err == nil {
		t.Fatal("a body with trailing bytes was accepted")
	}
	if summary := cache.summary(); summary.Writes != 0 {
		t.Fatalf("summary = %+v, want nothing cached", summary)
	}
}

// A failed request never repeats the request URL, which carries the contact
// address; the Semantic Scholar key stays out too.
func TestItemsEnrichErrorsCarryNoContactAddress(t *testing.T) {
	const email = "private.person@example.org"
	const key = "s2-secret-key-value"
	t.Setenv(enrichSemanticScholarKeyEnv, key)
	refused := "http://127.0.0.1:1"
	withBase(t, &enrichCrossRefBase, refused)
	withBase(t, &enrichOpenAlexBase, refused)
	withBase(t, &enrichSemanticScholarBase, refused)
	seedEnrichDOIQueue(t, map[string]string{"AAAA2345": "One"})

	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--missing-doi", "--email", email})
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	err := cmd.Execute()
	if err == nil {
		t.Fatal("want the refused connections reported")
	}
	for _, text := range []string{out.String(), errOut.String(), err.Error()} {
		for _, secret := range []string{email, "private.person", key} {
			if strings.Contains(text, secret) {
				t.Fatalf("output carries %q:\n%s", secret, text)
			}
		}
	}
	if !strings.Contains(out.String(), "DOI search: connection refused") {
		t.Fatalf("output = %s, want the operation and cause named", out.String())
	}
}

// An item with nothing to look up is not an answer: when every eligible item
// is rate-limited the run exits 7, not 13.
func TestItemsEnrichSkippedItemsDoNotMakeAPartialRead(t *testing.T) {
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(limited.Close)
	withBase(t, &enrichCrossRefBase, limited.URL)
	_ = seedEnrichWorkQueueStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"NDKY2345","version":1,"data":{"key":"NDKY2345","itemType":"journalArticle","title":"No DOI"}}`),
		json.RawMessage(`{"key":"HASD2345","version":1,"data":{"key":"HASD2345","itemType":"journalArticle","title":"Has DOI","DOI":"10.1/has"}}`),
	})
	_, _, err := runEnrichCLI(t, &rootFlags{asJSON: true, maxChanges: -1}, "--missing-abstract", "--no-openalex", "--no-semantic-scholar", "--keys", "NDKY2345,HASD2345")
	if ExitCode(err) != 7 {
		t.Fatalf("exit = %d (err %v), want 7", ExitCode(err), err)
	}
}

// enrichApplyPlane serves the Zotero write plane for K1 of seedEnrichStore.
func enrichApplyPlane(t *testing.T, patchStatus int) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/items/K1":
			w.WriteHeader(patchStatus)
		case r.Method == http.MethodGet && r.URL.Path == "/items/K1":
			w.Header().Set("Last-Modified-Version", "42")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"key":"K1","version":42,"data":{"key":"K1","title":"Attention Is All You Need"}}`))
		default:
			_, _ = w.Write([]byte("{}"))
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL)
}

// crossRefK1ResolvesK2Fails resolves K1 of seedEnrichStore and fails K2.
func crossRefK1ResolvesK2Fails(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, "No+Match") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"message":{"items":[{"title":["Attention Is All You Need"],"DOI":"10.1/attention"}]}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
}

// With --yes the resolved item is applied and the failed lookup is still
// reported: a partial run, exit 13.
func TestItemsEnrichApplyWithAFailedLookupExitsPartial(t *testing.T) {
	crossRefK1ResolvesK2Fails(t)
	_ = seedEnrichStore(t)
	enrichApplyPlane(t, http.StatusNoContent)

	env, journal, err := runEnrichCLI(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "--missing-doi", "--no-openalex", "--no-semantic-scholar")
	if ExitCode(err) != 13 {
		t.Fatalf("exit = %d (err %v), want 13", ExitCode(err), err)
	}
	if env.Result == nil || env.Result.Summary.Applied != 1 {
		t.Fatalf("result = %+v, want K1 applied", env.Result)
	}
	if o := decodeEnrichOutcomes(t, journal)["K2"]; o.Outcome != enrichOutcomeLookupFailed {
		t.Fatalf("K2 outcome = %+v, want lookup_failed", o)
	}
	if env.Error == nil || !strings.Contains(env.Error.Message, "could not be looked up") || strings.Contains(env.Error.Message, "K2") {
		t.Fatalf("error = %+v, want the failed lookup named", env.Error)
	}
}

// When the write itself fails, its exit code stands; the failed lookup is
// still reported beside it.
func TestItemsEnrichApplyErrorKeepsItsExitCode(t *testing.T) {
	crossRefK1ResolvesK2Fails(t)
	_ = seedEnrichStore(t)
	enrichApplyPlane(t, http.StatusPreconditionFailed)

	env, _, err := runEnrichCLI(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "--missing-doi", "--no-openalex", "--no-semantic-scholar")
	if code := ExitCode(err); code == 13 || code == 0 {
		t.Fatalf("exit = %d (err %v), want the conflict's own exit code", code, err)
	}
	if env.Result == nil || env.Result.Summary.Applied != 0 {
		t.Fatalf("result = %+v, want nothing applied", env.Result)
	}
	if !strings.Contains(strings.Join(env.Warnings, "\n"), "CrossRef: HTTP 500") {
		t.Fatalf("warnings = %v, want the failed lookup named", env.Warnings)
	}
}

// The slowdown a refusal causes is paid from the wait budget, not only the
// server's Retry-After: a provider that answers 429 with Retry-After: 1
// forever is given up instead of slowing the run down to a crawl.
func TestEnrichSlowdownWaitsSpendTheBudget(t *testing.T) {
	p := newFakeEnrichClock().session(http.DefaultClient).provider(providerCrossRef)
	p.floor = time.Second
	now := time.Unix(1_000_000, 0)
	for i := range 10 {
		p.refused(http.StatusTooManyRequests, now)
		if !p.hold(now, time.Second) {
			t.Fatalf("refusal %d: a one-second Retry-After was refused outright", i)
		}
		wait, _, err := p.acquire(now)
		if err != nil {
			var lookupErr *enrichLookupError
			if !errors.As(err, &lookupErr) || !lookupErr.Unavailable || !lookupErr.RateLimited {
				t.Fatalf("err = %v, want the provider skipped as rate limited", err)
			}
			if i < 3 {
				t.Fatalf("given up after %d refusals, want the budget spent first", i+1)
			}
			return
		}
		now = now.Add(wait)
		p.mu.Lock()
		p.last = now
		p.inflight = 0
		p.mu.Unlock()
	}
	t.Fatal("10 refusals never spent the one-minute wait budget: the slowdown is not charged")
}

// A Retry-After shorter than the current interval still holds the provider,
// and an answer to a request sent before the refusal cannot speed it up.
func TestEnrichHoldSurvivesAFasterStaleRate(t *testing.T) {
	p := newFakeEnrichClock().session(http.DefaultClient).provider(providerCrossRef)
	now := time.Unix(1_000_000, 0)
	p.floor, p.factor, p.last = 2*time.Second, 1, now
	p.refused(http.StatusTooManyRequests, now) // interval 4s
	if !p.hold(now, 3*time.Second) {
		t.Fatal("hold refused")
	}
	if want := now.Add(3 * time.Second); !p.holdUntil.Equal(want) {
		t.Fatalf("holdUntil = %v, want %v even though the interval is longer", p.holdUntil, want)
	}
	fast := http.Header{"X-Rate-Limit-Limit": {"50"}, "X-Rate-Limit-Interval": {"1s"}}
	p.adoptRateHeaders(fast, now.Add(-time.Second))
	if p.floor != 2*time.Second {
		t.Fatalf("floor = %v after a stale answer, want 2s kept", p.floor)
	}
	p.adoptRateHeaders(fast, now.Add(time.Second))
	if p.floor >= 2*time.Second {
		t.Fatalf("floor = %v after a fresh answer, want the advertised rate adopted", p.floor)
	}
	p.last = time.Time{}
	if wait, _, err := p.acquire(now); err != nil || wait < 3*time.Second {
		t.Fatalf("wait = %v err = %v, want at least the 3s hold", wait, err)
	}
}

// OpenAlex's credit headers take the provider down as soon as they arrive,
// before the body is read; the next lookup sends nothing.
func TestEnrichOpenAlexSpentCreditsStopBeforeTheBody(t *testing.T) {
	var requests atomic.Int32
	release := make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Credits-Required", "1")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(free)
	withBase(t, &enrichOpenAlexBase, srv.URL)
	s := newFakeEnrichClock().session(http.DefaultClient)
	p := s.provider(providerOpenAlex)
	done := make(chan error, 1)
	go func() {
		_, _, err := resolveAbstractViaOpenAlex(t.Context(), s, "10.1/a", "")
		done <- err
	}()
	deadline := time.After(5 * time.Second)
	for {
		p.mu.Lock()
		down := p.down != nil
		p.mu.Unlock()
		if down {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the provider was not marked down while its body was still pending")
		case <-time.After(time.Millisecond):
		}
	}
	free()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("first lookup: %v, want the answer in hand kept", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the first lookup never finished")
	}
	if _, _, err := resolveAbstractViaOpenAlex(t.Context(), s, "10.1/b", ""); err == nil || !strings.Contains(err.Error(), "used up") {
		t.Fatalf("second lookup err = %v, want the spent budget named", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want the second lookup never sent", got)
	}
}

// A refused cross-host redirect is named by its class, without either URL.
func TestEnrichRedirectErrorNamesTheClassOnly(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(other.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/x?mailto=private%40example.org", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	_, _, err := lookupCrossRefWork(t.Context(), testEnrichSession(http.DefaultClient), "10.1/a", "abstract", nil)
	if err == nil || !strings.Contains(err.Error(), "redirect to another host refused") {
		t.Fatalf("err = %v, want the refused redirect named", err)
	}
	if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "localhost") {
		t.Fatalf("err = %q, want no URL text", err)
	}
}

// --validate with every check refused by rate limits exits 7 and names each
// provider once on stderr.
func TestItemsEnrichValidateAllRateLimitedExitsSeven(t *testing.T) {
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(limited.Close)
	withBase(t, &enrichCrossRefBase, limited.URL)
	withBase(t, &enrichOpenCitationsBase, limited.URL)
	_ = seedEnrichWorkQueueStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"VALA2345","version":1,"data":{"key":"VALA2345","itemType":"journalArticle","title":"A","DOI":"10.1/a"}}`),
		json.RawMessage(`{"key":"VALB2345","version":1,"data":{"key":"VALB2345","itemType":"journalArticle","title":"B","DOI":"10.1/b"}}`),
	})
	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--validate"})
	var errOut bytes.Buffer
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&errOut)
	err := cmd.Execute()
	if ExitCode(err) != 7 {
		t.Fatalf("exit = %d (err %v), want 7", ExitCode(err), err)
	}
	for _, name := range []string{"CrossRef", "OpenCitations"} {
		if got := strings.Count(errOut.String(), "warning: "+name); got != 1 {
			t.Fatalf("stderr names %s %d times, want once:\n%s", name, got, errOut.String())
		}
	}
}

// A run its caller cancels reports the cancellation (exit 1), not the
// lookups it cut short as a rate limit.
func TestItemsEnrichCancelledRunExitsOne(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	seedEnrichDOIQueue(t, map[string]string{"CANA2345": "One", "CANB2345": "Two"})
	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--missing-doi", "--no-openalex", "--no-semantic-scholar"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.ExecuteContext(ctx)
	if ExitCode(err) != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("exit = %d (err %v), want 1 for the cancellation", ExitCode(err), err)
	}
}

// cancelOnRead gives its command a cancelled context when the keys are read.
// Stdin for --keys-from is read after the mirror opens and before the work
// queue is queried, so the queue read sees the cancellation. The read itself
// keeps the context it started with.
type cancelOnRead struct {
	cmd *cobra.Command
	r   *strings.Reader
}

func (c *cancelOnRead) Read(p []byte) (int, error) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.cmd.SetContext(ctx)
	return c.r.Read(p)
}

// A cancellation that stops the work-queue read is the caller's interruption,
// not a failed provider lookup: the JSON result names it as such and exits 1.
func TestItemsEnrichCancelledBeforeWorkQueueReportsInterruption(t *testing.T) {
	seedEnrichDOIQueue(t, map[string]string{"CANA2345": "One"})
	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--missing-doi", "--no-openalex", "--no-semantic-scholar", "--keys-from", "-"})
	cmd.SetIn(&cancelOnRead{cmd: cmd, r: strings.NewReader("CANA2345\n")})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})

	err := cmd.ExecuteContext(context.Background())
	if ExitCode(err) != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("exit = %d (err %v), want 1 for the cancellation", ExitCode(err), err)
	}
	var env mutation.Envelope
	if decodeErr := json.Unmarshal(out.Bytes(), &env); decodeErr != nil {
		t.Fatalf("decode %q: %v", out.String(), decodeErr)
	}
	if env.OK || env.Error == nil || env.Error.Code != "enrich_interrupted" {
		t.Fatalf("ok = %v, error = %+v, want ok:false with code enrich_interrupted", env.OK, env.Error)
	}
}

// The part of the plan built before a cancellation can already exceed the
// change cap. The result still names the interruption, not the cap.
func TestItemsEnrichCancelledOverCapReportsInterruption(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "10.1") {
			cancel() // the abstract lookup, after the DOI category finished
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"message":{"items":[{"title":["Found By CrossRef"],"DOI":"10.1/found"}]}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	_ = seedEnrichWorkQueueStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"FOUND234","version":1,"data":{"key":"FOUND234","itemType":"journalArticle","title":"Found By CrossRef"}}`),
		json.RawMessage(`{"key":"ABST2345","version":1,"data":{"key":"ABST2345","itemType":"journalArticle","title":"No abstract","DOI":"10.1/x"}}`),
	})
	cmd := newItemsEnrichCmd(&rootFlags{asJSON: true, maxChanges: 0})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--missing-doi", "--missing-abstract", "--no-openalex", "--no-semantic-scholar"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.ExecuteContext(ctx)
	if ExitCode(err) != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("exit = %d (err %v), want 1 for the cancellation", ExitCode(err), err)
	}
	var env mutation.Envelope
	if decodeErr := json.Unmarshal(out.Bytes(), &env); decodeErr != nil {
		t.Fatalf("decode %q: %v", out.String(), decodeErr)
	}
	if env.Plan.Summary.Planned != 1 || env.OK || env.Error == nil || env.Error.Code != "enrich_interrupted" {
		t.Fatalf("planned = %d, ok = %v, error = %+v; want one planned change and enrich_interrupted", env.Plan.Summary.Planned, env.OK, env.Error)
	}
}

// Items still queued when the run is cancelled are reported as skips that
// name the cancellation, not dropped: the fan-out never starts them.
func TestBuildEnrichProposalsSkipsItemsQueuedAtCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	withBase(t, &enrichCrossRefBase, srv.URL)
	// More items than fan-out workers, so some are still queued when the
	// first lookup cancels the run.
	items := map[string]string{}
	for _, key := range []string{"CANA2345", "CANB2345", "CANC2345", "CAND2345", "CANE2345", "CANF2345"} {
		items[key] = "Title " + key
	}
	seedEnrichDOIQueue(t, items)
	db, err := openStoreForRead(context.Background(), "zotio")
	if err != nil || db == nil {
		t.Fatalf("open seeded store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	proposals, skipped, _ := buildEnrichProposals(ctx, localQueryStore{db}, testEnrichSession(http.DefaultClient), "missing_doi", 0, "", nil, "", false, false, "linked-url", "")
	if len(proposals) != 0 {
		t.Fatalf("proposals = %+v, want none after cancellation", proposals)
	}
	if len(skipped) < 2 {
		t.Fatalf("skipped = %+v, want a cancellation skip for every item the fan-out never started", skipped)
	}
	for _, skip := range skipped {
		if items[skip.Key] == "" || skip.Category != "missing_doi" || skip.Outcome != enrichOutcomeSkipped {
			t.Errorf("skip = %+v, want a missing_doi skip of a queued item", skip)
		}
		if !strings.Contains(skip.Reason, context.Canceled.Error()) {
			t.Errorf("skip reason = %q, want the cancellation", skip.Reason)
		}
	}
}

// With --yes, resolved items are applied while others stay incomplete: a
// partial run, exit 13.
func TestItemsEnrichApplyWithIncompleteItemsExitsPartial(t *testing.T) {
	t.Setenv(enrichSemanticScholarKeyEnv, "test-key")
	crossRef := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, "No+Match") {
			_, _ = w.Write([]byte(`{"message":{"items":[]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"message":{"items":[{"title":["Attention Is All You Need"],"DOI":"10.1/attention"}]}}`))
	}))
	t.Cleanup(crossRef.Close)
	s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(s2.Close)
	withBase(t, &enrichCrossRefBase, crossRef.URL)
	withBase(t, &enrichSemanticScholarBase, s2.URL)
	_ = seedEnrichStore(t)
	enrichApplyPlane(t, http.StatusNoContent)

	env, journal, err := runEnrichCLI(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "--missing-doi", "--no-openalex")
	if ExitCode(err) != 13 {
		t.Fatalf("exit = %d (err %v), want 13", ExitCode(err), err)
	}
	if env.Result == nil || env.Result.Summary.Applied != 1 {
		t.Fatalf("result = %+v, want K1 applied", env.Result)
	}
	if o := decodeEnrichOutcomes(t, journal)["K2"]; o.Outcome != enrichOutcomeIncomplete {
		t.Fatalf("K2 outcome = %+v, want incomplete", o)
	}
}

// A 503 ends a run of 429s: only consecutive 429s drop keyless Semantic
// Scholar.
func TestEnrichServiceUnavailableEndsTheRefusalStreak(t *testing.T) {
	p := newFakeEnrichClock().session(http.DefaultClient).provider(providerSemanticScholar)
	now := time.Unix(1_000_000, 0)
	p.refused(http.StatusTooManyRequests, now)
	p.refused(http.StatusTooManyRequests, now)
	if streak := p.refused(http.StatusServiceUnavailable, now); streak != 0 {
		t.Fatalf("streak after a 503 = %d, want 0", streak)
	}
	if streak := p.refused(http.StatusTooManyRequests, now); streak != 1 {
		t.Fatalf("streak = %d, want a new run of 1", streak)
	}
}
