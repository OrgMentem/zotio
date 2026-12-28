// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Provider pacing, retry and per-run bookkeeping for `items enrich`.
//
// One enrichSession is one command run. It owns one limiter per provider
// host, shared by every lookup of the run and by the fan-out goroutines that
// run lookups in parallel, so the providers see one polite client rather than
// four independent ones. The pace adapts: every 429 or 503 slows the provider
// down for the rest of the run, and a streak of answers speeds it up again,
// never beyond its floor. A provider that keeps refusing spends a per-run wait
// budget; once that budget is gone the provider is marked unavailable and
// later lookups skip it at once instead of failing one by one.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Provider IDs that are not already declared in provider_cache.go. They key
// the per-provider summary in the JSON envelope and name providers in
// --providers.
const (
	enrichProviderUnpaywall     = "unpaywall"
	enrichProviderOpenCitations = "opencitations"
	enrichProviderPubMed        = "pubmed"
)

// Pacing defaults, one per provider host. Each is the floor: the fastest the
// provider is ever asked, before any slowdown.
const (
	// CrossRef states its rate limit in X-Rate-Limit-Limit and
	// X-Rate-Limit-Interval on every response. That limit is shared by every
	// client on the caller's address and bibliographic queries are heavy, so
	// it is an upper bound, not the pace: the floor becomes
	// enrichAdvertisedRateShare of it. Until the first response arrives the
	// pace starts below every published pool. Source:
	// https://www.crossref.org/documentation/retrieve-metadata/rest-api/tips-for-using-the-crossref-rest-api/
	enrichCrossRefStartRatePerSec = 1.0
	enrichAdvertisedRateShare     = 0.5
	// enrichAdvertisedMinRatePerSec and enrichAdvertisedMaxRatePerSec bound
	// an advertised limit: a header can neither switch pacing off nor stall
	// the run outside the wait budget.
	enrichAdvertisedMinRatePerSec = 0.2
	enrichAdvertisedMaxRatePerSec = 50.0
	// enrichMaxConcurrency bounds an advertised X-Concurrency-Limit.
	enrichMaxConcurrency = 16
	// OpenAlex documents a ceiling of 10 requests per second per client; half
	// of it leaves room for other tools on the same address. Requests are
	// also metered against a daily credit budget (see
	// enrichOpenAlexKeyEnv). Source:
	// https://docs.openalex.org/how-to-use-the-api/rate-limits-and-authentication
	enrichOpenAlexRatePerSec = 5.0
	// Unpaywall documents a cap of 100,000 calls per day and asks for an email
	// on every call; this pace keeps a whole-library run far below that cap.
	// Source: https://unpaywall.org/products/api
	enrichUnpaywallRatePerSec = 5.0
	// Semantic Scholar shares one rate pool among every client without an API
	// key and answers 429 often; keyed clients start at 1 request per second.
	// Both are paced to 1 per second. Source:
	// https://www.semanticscholar.org/product/api
	enrichSemanticScholarRatePerSec = 1.0
	// OpenCitations publishes no limit; it gets the same pace NCBI asks of
	// E-utilities clients without a key (see enrichPubMedRatePerSec).
	enrichOpenCitationsRatePerSec = 3.0
)

// Adaptive pace: the interval between sends is the floor times a factor.
const (
	// enrichPaceSlowdown multiplies the factor on every 429 or 503.
	enrichPaceSlowdown = 2.0
	// enrichPaceMaxFactor caps the factor: at most this many floors apart.
	enrichPaceMaxFactor = 16.0
	// enrichPaceRecoverAfter answers in a row take one floor off the factor.
	enrichPaceRecoverAfter = 10
)

// Retry policy for 429 and 503 answers.
const (
	// enrichMaxAttempts bounds the requests one lookup sends.
	enrichMaxAttempts = 3
	// enrichBackoffBase is the first backoff step when the server sends no
	// usable Retry-After; each further attempt doubles it, plus jitter.
	enrichBackoffBase = time.Second
	// enrichProviderWaitBudget is the most a provider may make one run wait
	// beyond its normal pace. When a Retry-After or backoff would go past it,
	// the provider is unavailable for the rest of the run.
	enrichProviderWaitBudget = time.Minute
	// enrichRetryAfterCeilingSeconds caps a parsed Retry-After (one year) so the
	// time arithmetic cannot overflow; any such wait exceeds the budget.
	enrichRetryAfterCeilingSeconds = 365 * 24 * 60 * 60
	// enrichKeylessRefusalLimit is how many 429s in a row Semantic Scholar
	// may answer a keyless run before it is skipped for the rest of it.
	enrichKeylessRefusalLimit = 3
)

// API keys, read from the environment, sent as headers, never printed, never
// in a URL, an error or a cache key.
const (
	// enrichSemanticScholarKeyEnv is sent as the x-api-key header.
	enrichSemanticScholarKeyEnv = "SEMANTIC_SCHOLAR_API_KEY"
	// enrichOpenAlexKeyEnv is sent as Authorization: Bearer. Without it a
	// request counts against a free daily budget shared by everyone on the
	// caller's address.
	enrichOpenAlexKeyEnv = "OPENALEX_API_KEY"
)

// DOI match rules for --missing-doi.
const (
	enrichMatchGuarded = "guarded"
	enrichMatchTitle   = "title"
)

// Seams: tests replace the clock, the wait and the jitter so they can assert
// pacing and backoff without sleeping.
var (
	enrichNow    = time.Now
	enrichSleep  = sleepWithContext
	enrichJitter = func(limit time.Duration) time.Duration {
		if limit <= 0 {
			return 0
		}
		return rand.N(limit) //nolint:gosec // G404: backoff jitter, not a secret.
	}
)

// enrichProviderStats is one provider's line in the run summary.
type enrichProviderStats struct {
	Requests          int    `json:"requests"`
	Retries           int    `json:"retries"`
	RateLimited       int    `json:"rate_limited"`
	CacheHits         int    `json:"cache_hits"`
	Unavailable       bool   `json:"unavailable"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
}

// enrichProvider is the shared limiter and bookkeeping for one provider host.
type enrichProvider struct {
	id   string
	name string

	mu            sync.Mutex
	floor         time.Duration // fastest pace: interval at factor 1
	factor        float64       // current slowdown, 1..enrichPaceMaxFactor
	answers       int           // answers since the last refusal or recovery step
	refusals      int           // 429s in a row, reset by any other HTTP reply
	last          time.Time     // most recent send
	holdUntil     time.Time     // no send before this (Retry-After or backoff)
	lastRefusal   time.Time     // when the latest 429 or 503 arrived
	lastStatus    int           // status of the latest refusal
	budget        time.Duration
	chargedUntil  time.Time // end of the wait window already paid for
	concurrency   int       // most requests in flight; 0 is no limit
	inflight      int
	freed         chan struct{} // closed when an in-flight request ends
	down          *enrichLookupError
	stats         enrichProviderStats
	keylessSingle bool // one attempt per lookup and no retry waits
}

func (p *enrichProvider) intervalLocked() time.Duration {
	return time.Duration(math.Ceil(float64(p.floor) * p.factor))
}

// acquire claims a send slot at now, or returns how long to wait, or a
// channel that closes when an in-flight request ends. Nothing is reserved
// while a caller waits: after every wake it asks again, so a hold, a slower
// pace or an unavailable provider that arrived in the meantime applies to it
// too.
func (p *enrichProvider) acquire(now time.Time) (time.Duration, <-chan struct{}, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down != nil {
		copied := *p.down
		return 0, nil, &copied
	}
	if p.concurrency > 0 && p.inflight >= p.concurrency {
		if p.freed == nil {
			p.freed = make(chan struct{})
		}
		return 0, p.freed, nil
	}
	at := p.nextLocked(now)
	if !at.After(now) {
		p.last = now
		p.inflight++
		return 0, nil, nil
	}
	// Every wait beyond the floor pace (slowdown, Retry-After, backoff) is
	// paid from the budget, once per window however many workers share it.
	start := now
	if floorSlot := p.last.Add(p.floor); floorSlot.After(start) {
		start = floorSlot
	}
	if p.chargedUntil.After(start) {
		start = p.chargedUntil
	}
	if extra := at.Sub(start); extra > 0 {
		if extra > p.budget {
			return 0, nil, p.markDownLocked(p.lastStatus, "")
		}
		p.budget -= extra
		p.chargedUntil = at
	}
	return at.Sub(now), nil, nil
}

// release ends one in-flight request.
func (p *enrichProvider) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inflight--
	if p.freed != nil {
		close(p.freed)
		p.freed = nil
	}
}

// nextLocked is the earliest time a send may go out.
func (p *enrichProvider) nextLocked(now time.Time) time.Time {
	at := now
	if next := p.last.Add(p.intervalLocked()); next.After(at) {
		at = next
	}
	if p.holdUntil.After(at) {
		at = p.holdUntil
	}
	return at
}

// answered records a reply that was not a refusal; a streak of them takes
// one floor off the slowdown.
func (p *enrichProvider) answered() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refusals = 0
	if p.factor <= 1 {
		return
	}
	p.answers++
	if p.answers >= enrichPaceRecoverAfter {
		p.factor = math.Max(1, p.factor-1)
		p.answers = 0
	}
}

// refused records a 429 or 503 at now: the pace slows for the rest of the
// run. It returns the number of 429s in a row; a 503 ends that streak.
func (p *enrichProvider) refused(status int, now time.Time) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.factor = math.Min(p.factor*enrichPaceSlowdown, enrichPaceMaxFactor)
	p.answers = 0
	p.lastRefusal, p.lastStatus = now, status
	if status == http.StatusTooManyRequests {
		p.refusals++
		p.stats.RateLimited++
	} else {
		p.refusals = 0
	}
	return p.refusals
}

// hold delays every later send of this provider until now+wait, whatever
// the current interval: a faster pace adopted later cannot undercut it. It
// reports false, and holds nothing, when the server's own delay (never
// clamped first) exceeds the remaining budget. The wait itself is paid when
// a worker waits it out (see acquire); the part already paid for, by a worker
// waiting out an earlier refusal, does not count again.
func (p *enrichProvider) hold(now time.Time, wait time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	until, unpaidFrom := now.Add(wait), now
	if p.chargedUntil.After(now) {
		unpaidFrom = p.chargedUntil
	}
	if until.Sub(unpaidFrom) > p.budget {
		return false
	}
	if until.After(p.holdUntil) {
		p.holdUntil = until
	}
	return true
}

// adoptRateHeaders applies CrossRef's advertised limits, for example
// X-Rate-Limit-Limit: 3, X-Rate-Limit-Interval: 1s, X-Concurrency-Limit: 3.
// The floor becomes enrichAdvertisedRateShare of the advertised rate, rounded
// up and kept inside the advertised-rate band; the concurrency limit caps
// requests in flight. A response sent before the latest refusal cannot speed
// the pace up. Missing or malformed headers change nothing.
func (p *enrichProvider) adoptRateHeaders(h http.Header, sentAt time.Time) {
	floor := time.Duration(0)
	if limit, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-Rate-Limit-Limit")), 10, 64); err == nil && limit > 0 {
		if window, err := time.ParseDuration(strings.TrimSpace(h.Get("X-Rate-Limit-Interval"))); err == nil && window > 0 {
			floor = time.Duration(math.Ceil(float64(window) / (float64(limit) * enrichAdvertisedRateShare)))
			if shortest := time.Duration(math.Ceil(float64(time.Second) / enrichAdvertisedMaxRatePerSec)); floor < shortest {
				floor = shortest
			}
			if longest := time.Duration(float64(time.Second) / enrichAdvertisedMinRatePerSec); floor > longest {
				floor = longest
			}
		}
	}
	concurrency := 0
	if n, err := strconv.Atoi(strings.TrimSpace(h.Get("X-Concurrency-Limit"))); err == nil && n > 0 {
		concurrency = min(n, enrichMaxConcurrency)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	stale := sentAt.Before(p.lastRefusal)
	if floor > 0 && (!stale || floor > p.floor) {
		p.floor = floor
	}
	if concurrency > 0 && (!stale || concurrency < p.concurrency || p.concurrency == 0) {
		p.concurrency = concurrency
	}
}

// markDown gives the provider up for the rest of the run. reason says why in
// words a user can act on; "" uses the wait-budget wording.
func (p *enrichProvider) markDown(status int, reason string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.markDownLocked(status, reason)
}

func (p *enrichProvider) markDownLocked(status int, reason string) error {
	if p.down == nil {
		if reason == "" {
			cause := fmt.Sprintf("HTTP %d", status)
			if status == http.StatusTooManyRequests {
				cause = "rate limited (HTTP 429)"
			}
			reason = fmt.Sprintf("%s and the %s wait budget for this run is spent", cause, enrichProviderWaitBudget)
		}
		p.down = &enrichLookupError{
			Provider:    p.name,
			Status:      status,
			RateLimited: status == http.StatusTooManyRequests,
			Unavailable: true,
			err:         fmt.Errorf("skipped for the rest of this run: %s", reason),
		}
		p.stats.Unavailable = true
		p.stats.UnavailableReason = reason
	}
	copied := *p.down
	return &copied
}

func (p *enrichProvider) count(update func(*enrichProviderStats)) {
	p.mu.Lock()
	update(&p.stats)
	p.mu.Unlock()
}

func (p *enrichProvider) lookupErr(status int, err error) *enrichLookupError {
	return &enrichLookupError{Provider: p.name, Status: status, RateLimited: status == http.StatusTooManyRequests, err: err}
}

// enrichLookupError is a provider lookup that got no answer: a transport
// failure, a non-404 status, an undecodable body, cancellation, or a provider
// this run has given up on. Its message keeps the "<Provider>: <cause>" form
// the command has always printed.
type enrichLookupError struct {
	Provider    string
	Status      int
	RateLimited bool
	Unavailable bool
	err         error
}

func (e *enrichLookupError) Error() string { return e.Provider + ": " + e.err.Error() }

func (e *enrichLookupError) Unwrap() error { return e.err }

// Cause is the message without the provider name.
func (e *enrichLookupError) Cause() string { return e.err.Error() }

// enrichCauseError reports a failed request by operation and a short cause
// class. The underlying error's text is never shown: a *url.Error quotes the
// request URL, a refused redirect quotes both URLs, and either can carry the
// operator's contact address.
type enrichCauseError struct {
	op    string
	class string
	cause error
}

func (e *enrichCauseError) Error() string { return e.op + ": " + e.class }

func (e *enrichCauseError) Unwrap() error { return e.cause }

// enrichTransportError classifies a request failure.
func enrichTransportError(op string, err error) error {
	return &enrichCauseError{op: op, class: enrichCauseClass(err), cause: err}
}

// enrichInvalidResponse reports a body that could not be read or decoded.
func enrichInvalidResponse(op string, err error) error {
	class := enrichCauseClass(err)
	if class == "request failed" {
		class = "invalid response"
	}
	return &enrichCauseError{op: op, class: class, cause: err}
}

// enrichCauseClass names a failure without quoting it.
func enrichCauseClass(err error) string {
	var netErr net.Error
	var dnsErr *net.DNSError
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.As(err, &dnsErr):
		return "host not found"
	}
	// The redirect refusals are zotio's own messages (see
	// sameOriginExternalFetchHTTPClient), so matching them is safe.
	text := err.Error()
	switch {
	case strings.Contains(text, "cross-origin redirect"):
		return "redirect to another host refused"
	case strings.Contains(text, "redirect"):
		return "redirect refused"
	}
	return "request failed"
}

// enrichSessionOptions configures one run.
type enrichSessionOptions struct {
	httpClient *http.Client
	email      string
	match      string
	cache      *enrichLookupCache
	// providers limits the run to these provider IDs; nil consults all.
	providers map[string]bool
}

// enrichSession is the state of one `items enrich` run.
type enrichSession struct {
	httpClient         *http.Client
	email              string
	match              string
	cache              *enrichLookupCache
	providerFilter     map[string]bool
	semanticScholarKey string
	openAlexKey        string
	now                func() time.Time
	sleep              func(context.Context, time.Duration) error
	jitter             func(time.Duration) time.Duration

	mu        sync.Mutex
	providers map[string]*enrichProvider
	outcomes  []enrichOutcome
	// limited names the queues that --limit cut short.
	limited []string
	limit   int
}

func newEnrichSession(opts enrichSessionOptions) *enrichSession {
	match := opts.match
	if match == "" {
		match = enrichMatchGuarded
	}
	httpClient := opts.httpClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	s := &enrichSession{
		httpClient:         httpClient,
		email:              strings.TrimSpace(opts.email),
		match:              match,
		cache:              opts.cache,
		providerFilter:     opts.providers,
		semanticScholarKey: strings.TrimSpace(os.Getenv(enrichSemanticScholarKeyEnv)),
		openAlexKey:        strings.TrimSpace(os.Getenv(enrichOpenAlexKeyEnv)),
		now:                enrichNow,
		sleep:              enrichSleep,
		jitter:             enrichJitter,
		providers:          map[string]*enrichProvider{},
	}
	for _, p := range []struct {
		id, name string
		rate     float64
	}{
		{providerCrossRef, "CrossRef", enrichCrossRefStartRatePerSec},
		{providerOpenAlex, "OpenAlex", enrichOpenAlexRatePerSec},
		{providerSemanticScholar, "Semantic Scholar", enrichSemanticScholarRatePerSec},
		{enrichProviderUnpaywall, "Unpaywall", enrichUnpaywallRatePerSec},
		{enrichProviderOpenCitations, "OpenCitations", enrichOpenCitationsRatePerSec},
		{enrichProviderPubMed, "PubMed", enrichPubMedRatePerSec},
	} {
		s.providers[p.id] = &enrichProvider{
			id:     p.id,
			name:   p.name,
			floor:  time.Duration(float64(time.Second) / p.rate),
			factor: 1,
			budget: enrichProviderWaitBudget,
		}
	}
	// Without a key Semantic Scholar refuses most requests; it is asked once
	// per lookup and never waited for.
	s.providers[providerSemanticScholar].keylessSingle = s.semanticScholarKey == ""
	return s
}

func (s *enrichSession) provider(id string) *enrichProvider {
	p, ok := s.providers[id]
	if !ok {
		panic("enrich: unknown provider " + id)
	}
	return p
}

// uses reports whether --providers lets the run consult a provider.
func (s *enrichSession) uses(id string) bool {
	return s.providerFilter == nil || s.providerFilter[id]
}

// backoff is the wait before attempt+1 when the server gave no Retry-After.
func (s *enrichSession) backoff(attempt int) time.Duration {
	step := enrichBackoffBase << (attempt - 1)
	return step + s.jitter(step)
}

// retryAfter reads the server's delay, unclamped: delta-seconds or an HTTP
// date. ok is false when the header is missing, unparseable, zero, or a date
// already past; the caller then backs off on its own schedule.
func (s *enrichSession) retryAfter(h http.Header) (time.Duration, bool) {
	value := strings.TrimSpace(h.Get("Retry-After"))
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds <= 0 {
			return 0, false
		}
		// Anything this long is far past every wait budget; the cap only keeps
		// the time arithmetic from overflowing.
		if seconds > enrichRetryAfterCeilingSeconds {
			seconds = enrichRetryAfterCeilingSeconds
		}
		return time.Duration(seconds) * time.Second, true
	}
	if at, err := http.ParseTime(value); err == nil {
		if wait := at.Sub(s.now()); wait > 0 {
			return wait, true
		}
	}
	return 0, false
}

// openAlexBudgetSpent reports whether OpenAlex's credit headers say the next
// request cannot be paid for, and returns the actionable reason.
func (s *enrichSession) openAlexBudgetSpent(h http.Header, retryAfter time.Duration) (string, bool) {
	remaining, errRemaining := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Remaining")), 10, 64)
	required, errRequired := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Credits-Required")), 10, 64)
	if errRemaining != nil || errRequired != nil || remaining >= required {
		if retryAfter <= enrichProviderWaitBudget {
			return "", false
		}
	}
	reset := retryAfter
	if seconds, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64); err == nil && seconds > 0 {
		reset = time.Duration(min(seconds, enrichRetryAfterCeilingSeconds)) * time.Second
	}
	when := "later"
	if reset > 0 {
		when = "in " + reset.Round(time.Minute).String()
	}
	pool := "the free daily budget shared by everyone on this network address"
	if s.openAlexKey != "" {
		pool = "the daily budget of the key in " + enrichOpenAlexKeyEnv
	}
	reason := fmt.Sprintf("%s is used up (it resets %s)", pool, when)
	if s.openAlexKey == "" {
		reason += "; a free API key in " + enrichOpenAlexKeyEnv + " gives this run a budget of its own"
	}
	return reason, true
}

// waitTurn blocks until the provider grants a send slot, asking again after
// every wake.
func (s *enrichSession) waitTurn(ctx context.Context, p *enrichProvider, op string) error {
	for {
		if err := ctx.Err(); err != nil {
			return p.lookupErr(0, enrichTransportError(op, err))
		}
		wait, freed, err := p.acquire(s.now())
		if err != nil {
			return err
		}
		if freed != nil {
			select {
			case <-freed:
				continue
			case <-ctx.Done():
				return p.lookupErr(0, enrichTransportError(op, ctx.Err()))
			}
		}
		if wait <= 0 {
			return nil
		}
		if err := s.sleep(ctx, wait); err != nil {
			return p.lookupErr(0, enrichTransportError(op, err))
		}
	}
}

// enrichDecoder decodes one complete provider body.
type enrichDecoder func(body []byte) error

func enrichJSONDecoder(out any) enrichDecoder {
	return func(body []byte) error {
		// Unmarshal rejects anything after the first JSON value, so a body
		// with trailing bytes is never used or cached.
		return json.Unmarshal(body, out)
	}
}

func enrichXMLDecoder(out any) enrichDecoder {
	return func(body []byte) error {
		dec := xml.NewDecoder(bytes.NewReader(body))
		if err := dec.Decode(out); err != nil {
			return fmt.Errorf("parsing XML: %w", err)
		}
		// Only whitespace, comments or processing instructions may follow the
		// root element.
		for {
			tok, err := dec.Token()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return fmt.Errorf("parsing XML: %w", err)
			}
			switch t := tok.(type) {
			case xml.CharData:
				if strings.TrimSpace(string(t)) != "" {
					return errors.New("parsing XML: content after the root element")
				}
			case xml.Comment, xml.ProcInst:
			default:
				return errors.New("parsing XML: content after the root element")
			}
		}
	}
}

// fetchJSON is fetch for a JSON answer.
func (s *enrichSession) fetchJSON(ctx context.Context, id, op, rawURL string, out any) (int, error) {
	return s.fetch(ctx, id, op, rawURL, "application/json", enrichJSONDecoder(out))
}

// fetch sends one paced GET with retry and decodes a 2xx body. It returns
// the final HTTP status: 2xx when the body decoded, 404 or 410 when the
// provider says no such record exists. Any other outcome is an
// *enrichLookupError.
func (s *enrichSession) fetch(ctx context.Context, id, op, rawURL, accept string, decode enrichDecoder) (int, error) {
	p := s.provider(id)
	for attempt := 1; ; attempt++ {
		if err := s.waitTurn(ctx, p, op); err != nil {
			return 0, err
		}
		status, retry, err := s.attempt(ctx, p, op, rawURL, accept, decode, attempt)
		if !retry {
			return status, err
		}
		p.count(func(st *enrichProviderStats) { st.Retries++ })
	}
}

// attempt sends one request while holding an in-flight slot. retry reports
// that the caller should wait its turn and send again.
func (s *enrichSession) attempt(ctx context.Context, p *enrichProvider, op, rawURL, accept string, decode enrichDecoder, attempt int) (status int, retry bool, err error) {
	defer p.release()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, false, p.lookupErr(0, enrichTransportError(op, err))
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "zotio/1.0.0")
	switch {
	case p.id == providerSemanticScholar && s.semanticScholarKey != "":
		req.Header.Set("x-api-key", s.semanticScholarKey)
	case p.id == providerOpenAlex && s.openAlexKey != "":
		req.Header.Set("Authorization", "Bearer "+s.openAlexKey)
	}
	p.count(func(st *enrichProviderStats) { st.Requests++ })
	sentAt := s.now()
	resp, err := sameOriginExternalFetchHTTPClient(s.httpClient, false).Do(req)
	if err != nil {
		return 0, false, p.lookupErr(0, enrichTransportError(op, err))
	}
	if p.id == providerCrossRef {
		p.adoptRateHeaders(resp.Header, sentAt)
	}
	status = resp.StatusCode
	wait, waitOK := s.retryAfter(resp.Header)
	if p.id == providerOpenAlex {
		// The credit headers decide, as soon as they arrive and before the
		// body is read, whether another request can be paid for.
		retryAfter := time.Duration(0)
		if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
			retryAfter = wait
		}
		if reason, spent := s.openAlexBudgetSpent(resp.Header, retryAfter); spent {
			downErr := p.markDown(status, reason)
			if retryAfter > 0 || status == http.StatusTooManyRequests {
				_ = resp.Body.Close()
				p.refused(status, s.now())
				return status, false, downErr
			}
		}
	}
	if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		p.answered()
		// The answer in hand is good even when the provider is now down.
		return status, false, s.decodeAnswer(p, op, resp, decode)
	}
	// Closed unread: a throttled body is not worth waiting for.
	_ = resp.Body.Close()
	streak := p.refused(status, s.now())
	if p.keylessSingle {
		if status == http.StatusTooManyRequests && streak >= enrichKeylessRefusalLimit {
			return status, false, p.markDown(status, fmt.Sprintf("it answered HTTP 429 %d times in a row to a run without an API key; set %s to a Semantic Scholar API key for a rate of its own", streak, enrichSemanticScholarKeyEnv))
		}
		return status, false, p.lookupErr(status, &httpStatusError{Code: status})
	}
	if !waitOK {
		wait = s.backoff(attempt)
	}
	// The hold applies to every later send of the run, including the next
	// item's, even when this lookup has no attempts left.
	if !p.hold(s.now(), wait) {
		return status, false, p.markDown(status, "")
	}
	if attempt >= enrichMaxAttempts {
		return status, false, p.lookupErr(status, &httpStatusError{Code: status})
	}
	return status, true, nil
}

func (s *enrichSession) decodeAnswer(p *enrichProvider, op string, resp *http.Response, decode enrichDecoder) error {
	defer resp.Body.Close()
	status := resp.StatusCode
	if status == http.StatusNotFound || status == http.StatusGone {
		return nil
	}
	if status < 200 || status >= 300 {
		return p.lookupErr(status, &httpStatusError{Code: status})
	}
	// Cap provider bodies before decoding so a hostile server cannot stream
	// unbounded data into the process.
	body, err := readCappedExternalBody(resp.Body, maxEnrichProviderResponseBytes)
	if err != nil {
		return p.lookupErr(0, enrichInvalidResponse(op, err))
	}
	if err := decode(body); err != nil {
		return p.lookupErr(0, enrichInvalidResponse(op, err))
	}
	return nil
}

// cached reads a cached answer for key into out. hit reports whether the
// cache answered; found is the cached answer's "record exists".
func (s *enrichSession) cached(id string, key enrichCacheKey, out any) (found, hit bool) {
	entry, ok := s.cache.get(key, s.now())
	if !ok {
		return false, false
	}
	if entry.Found {
		if err := json.Unmarshal(entry.Body, out); err != nil {
			return false, false
		}
	}
	s.cache.countHit()
	s.provider(id).count(func(st *enrichProviderStats) { st.CacheHits++ })
	return entry.Found, true
}

// remember caches a provider answer. positive selects the long lifetime: the
// answer carried the field the lookup asked for.
func (s *enrichSession) remember(key enrichCacheKey, found, positive bool, value any) {
	s.cache.put(key, found, positive, value, s.now())
}

func (s *enrichSession) addOutcomes(outcomes []enrichOutcome) {
	s.mu.Lock()
	s.outcomes = append(s.outcomes, outcomes...)
	s.mu.Unlock()
}

func (s *enrichSession) allOutcomes() []enrichOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]enrichOutcome(nil), s.outcomes...)
}

// providerSummary returns the stats of every provider the run touched.
func (s *enrichSession) providerSummary() map[string]enrichProviderStats {
	summary := map[string]enrichProviderStats{}
	for id, p := range s.providers {
		p.mu.Lock()
		st := p.stats
		p.mu.Unlock()
		if st.Requests > 0 || st.CacheHits > 0 || st.Unavailable {
			summary[id] = st
		}
	}
	return summary
}

// limitWarnings names the work queues that --limit cut short.
func (s *enrichSession) limitWarnings() []string {
	if len(s.limited) == 0 {
		return nil
	}
	return []string{fmt.Sprintf("--limit %d left out items of: %s; rerun with a higher --limit (0 = no limit) to cover them", s.limit, strings.Join(s.limited, ", "))}
}

// limitQueue applies --limit to a work queue read with enrichProbeLimit and
// remembers a queue that held more.
func (s *enrichSession) limitQueue(rows []map[string]any, category string, limit int) []map[string]any {
	if limit > 0 && len(rows) > limit {
		s.limited, s.limit = append(s.limited, category), limit
	}
	return applyEnrichQueueLimit(rows, limit)
}

// unavailableWarnings names every provider this run gave up on, once each, in
// a stable order.
func (s *enrichSession) unavailableWarnings() []string {
	var warnings []string
	for _, p := range s.providers {
		p.mu.Lock()
		if p.stats.Unavailable {
			warnings = append(warnings, fmt.Sprintf("%s was skipped for the rest of this run: %s; rerun later to look up the remaining items", p.name, p.stats.UnavailableReason))
		}
		p.mu.Unlock()
	}
	sort.Strings(warnings)
	return warnings
}
