// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"zotio/internal/cliutil"
	"zotio/internal/config"
)

// transportError preserves the original error chain while hiding credentials
// in the request URL printed by net/http.
type transportError struct {
	msg string
	err error
}

func (e *transportError) Error() string { return e.msg }
func (e *transportError) Unwrap() error { return e.err }

// IsTransportError reports whether a request of this client got no response,
// as opposed to a failed request to some other service.
func IsTransportError(err error) bool {
	var transport *transportError
	return errors.As(err, &transport)
}

func redactTransportError(err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	redacted := *urlErr
	redacted.URL = cliutil.RedactURL(urlErr.URL)
	return &transportError{msg: redacted.Error(), err: err}
}

const (
	maxZoteroResponseBytes = 64 << 20
	defaultZoteroBaseURL   = "http://localhost:23119/api/users/0"
)

// default client calls inherit cancellation from
// process interrupts so Ctrl-C/SIGTERM abort in-flight HTTP work promptly.
var (
	interruptCtxOnce sync.Once
	interruptCtx     context.Context
)

// retryBackoffBaseNanos controls the base for the 5xx exponential backoff
// (1s, 2s, 4s). It is an atomic so concurrent tests can shorten it without
// adding another unsynchronised process-global (see zotio-f13931dc198dc1b5).
var retryBackoffBaseNanos atomic.Int64

func init() {
	retryBackoffBaseNanos.Store(int64(time.Second))
}

func retryBackoffBase() time.Duration {
	return time.Duration(retryBackoffBaseNanos.Load())
}

// SetRetryBackoffBaseForTest lets tests shorten the 5xx retry backoff and the
// 429 Retry-After fallback without sleeping real seconds. It is exported
// because Go has no test-only export and package cli's tests need it; the
// repo already carries this pattern (zoteroprefs.LoadAcrossForTest,
// cliutil.CredentialsFilePath). The returned restore func must be called
// (typically via t.Cleanup) to reset the global for subsequent tests.
func SetRetryBackoffBaseForTest(d time.Duration) (restore func()) {
	prev := retryBackoffBaseNanos.Load()
	retryBackoffBaseNanos.Store(int64(d))
	return func() { retryBackoffBaseNanos.Store(prev) }
}

func sigintContext() context.Context {
	interruptCtxOnce.Do(func() {
		interruptCtx, _ = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	})
	return interruptCtx
}

// InterruptContext returns the process-wide context cancelled on Ctrl-C, SIGTERM or SIGHUP (a closed terminal or SSH session).
// CLI and MCP entry points use it as the root command context so cancellation
// propagates to client HTTP work through cmd.Context().
func InterruptContext() context.Context {
	return sigintContext()
}

// maxInFlightRequests caps the requests one session has on the wire at a
// time. Zotero asks API clients to make no more than 4 concurrent requests:
// https://www.zotero.org/support/dev/web_api/v3/basics#too_many_requests
const maxInFlightRequests = 4

type Client struct {
	BaseURL    string
	Config     *config.Config
	HTTPClient *http.Client
	DryRun     bool
	NoCache    bool
	// readOnly is set on a CloneForRead client: every mutating method on it
	// refuses before any network I/O or cache change.
	readOnly bool
	// Refusal, when set, is returned for every request instead of sending it.
	// Only the preview of a write under DryRun, which sends nothing, still runs.
	Refusal error
	// Quiet silences the retry and back-off progress notices written to
	// stderr, so --quiet ("print nothing") holds while a request is retried.
	// Warnings about degraded behavior are not progress notices and stay.
	Quiet    bool
	cacheDir string
	// OnRateLimitRetry observes a definitive 429 before any retry wait.
	// Set it before using the client. If requests run concurrently, the
	// observer must support concurrent calls.
	OnRateLimitRetry func()
	// OnWriteRequest observes each write request just before it waits for
	// dispatch, every retry and redirect hop included. It runs while the
	// request holds no session slot, so it may also see a write that is then
	// canceled before it is sent. Set it before use. It must support
	// concurrent calls and must not mutate the request.
	OnWriteRequest func(*http.Request)
	limiter        *cliutil.AdaptiveLimiter
	// backoff holds the server-directed `Backoff` deadline. It is always
	// present (unlike limiter, which is nil without --rate-limit) and shared
	// with clones so every request through the same session honours it.
	backoff *cliutil.BackoffGate
	// inflight holds one token per request on the wire, from just before it
	// is sent until its body is read. It is shared with clones, so a session
	// never has more than maxInFlightRequests requests open. nil means no cap.
	inflight chan struct{}
	// base context for wrapper calls; tests may replace it. It is atomic because
	// one Client is shared across sync workers and fanout goroutines while
	// SetContext can rebind it, and CloneForRead hands the same value to further
	// clients. Every other mutable shared field here is already locked or atomic.
	ctx atomic.Pointer[context.Context]
	// WriteBaseURL, when set, receives all non-GET requests while reads continue to
	// use BaseURL — the Zotero local API is read-only, so writes route to the Web
	// API. ResolveWriteBase lazily computes it on the first write (kept in the CLI
	// layer so the client stays generic); writeRouteMu serializes that resolution.
	//
	// ResolveWriteBase must never call back into the same Client. writeRouteMu is
	// held for the whole resolution and is not reentrant, so a resolver that
	// issued a request through this client would deadlock; use a separate HTTP
	// client, as internal/cli's resolveWebWriteBase does. Holding the lock across
	// the round trip is deliberate single-flight: concurrent writes then share one
	// keys/current lookup and one cfg.SaveUserID config save instead of racing N
	// whole-file saves (see ADR-0005 and resolveWebWriteBaseWithoutPersist).
	WriteBaseURL     string
	ResolveWriteBase func(context.Context) (string, error)
	// LocalWrite, when set, sends writes to the local API at BaseURL. It
	// excludes WriteBaseURL and ResolveWriteBase. Set it before use.
	LocalWrite *LocalWrite
	// protect lazy hybrid write-route resolution.
	writeRouteMu       sync.RWMutex
	writeRouteErr      error
	writeRouteWarnOnce sync.Once
	// cacheMu serializes cache invalidation with the final publication of a
	// fetched response. It deliberately does not cover cache reads or HTTP I/O.
	cacheMu sync.Mutex
	// cacheGeneration is the highest generation this process has issued for any
	// cache namespace. It stays a single counter rather than one per namespace
	// because it only gates an optional publication: an in-flight GET whose
	// token predates any local invalidation skips its cache write, and skipping
	// one write for an unrelated resource type costs a re-fetch, not staleness.
	cacheGeneration uint64
	// cachePublishBeforeWrite is a test-only hook run after the shared
	// generation check while the publication lock is held.
	cachePublishBeforeWrite func()
	// cacheWarnOnce ensures a failing response cache warns at most once per
	// client instead of once per uncached GET.
	cacheWarnOnce sync.Once
	// cacheInvalidateWarnOnce warns at most once when post-mutation cache
	// invalidation fails; the mutation still succeeded, so this is not an error.
	cacheInvalidateWarnOnce sync.Once
}

// APIError carries HTTP status information for structured exit codes.
type APIError struct {
	Method     string
	Path       string
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s returned HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Body)
}

// BodyReadError marks a failed HTTP response-body read, not a JSON parse error.
type BodyReadError struct {
	Err error
}

func (e *BodyReadError) Error() string { return e.Err.Error() }
func (e *BodyReadError) Unwrap() error { return e.Err }

// ProxyConnectError marks a non-200 response to an HTTPS proxy CONNECT.
type ProxyConnectError struct {
	StatusCode int
}

func (e *ProxyConnectError) Error() string {
	return fmt.Sprintf("proxy CONNECT returned HTTP %d", e.StatusCode)
}

// AmbiguousWriteError means the request reached the transport, but no response
// proves whether the server committed it. Callers must reconcile before retrying.
type AmbiguousWriteError struct {
	Method   string
	Path     string
	Attempts int
	Err      error
}

func (e *AmbiguousWriteError) Error() string {
	return fmt.Sprintf("%s %s write outcome is ambiguous after %d attempt(s): %v", e.Method, e.Path, e.Attempts, e.Err)
}

func (e *AmbiguousWriteError) Unwrap() error {
	return e.Err
}

func IsAmbiguousWriteError(err error) bool {
	var ambiguous *AmbiguousWriteError
	return errors.As(err, &ambiguous)
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	if !sameOrigin(req.URL, via[0].URL) {
		return fmt.Errorf("refusing cross-origin redirect")
	}
	return nil
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

var (
	proxyTransportOnce   sync.Once
	proxyTransportSource *http.Transport
	sharedProxyTransport *http.Transport
)

func newHTTPClient(timeout time.Duration, jar http.CookieJar) *http.Client {
	var transport http.RoundTripper
	if current, ok := http.DefaultTransport.(*http.Transport); ok {
		proxyTransportOnce.Do(func() {
			proxyTransportSource = current
			sharedProxyTransport = current.Clone()
			sharedProxyTransport.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
				if resp.StatusCode != http.StatusOK {
					return &ProxyConnectError{StatusCode: resp.StatusCode}
				}
				return nil
			}
		})
		if current == proxyTransportSource {
			transport = sharedProxyTransport
		}
	}
	return &http.Client{
		Timeout:       timeout,
		Jar:           jar,
		CheckRedirect: checkRedirect,
		Transport:     transport,
	}
}

// dispatchTrackingTransport sends each hop of one request. It counts the hops
// and puts every response's Backoff and 429 waits on the session's shared gate
// as soon as the headers arrive, redirect responses included. A redirect hop
// is a new request: redirectHop frees the previous hop's slot, observes the
// hop, and waits for the gate, a slot and a rate-limit token again.
type dispatchTrackingTransport struct {
	c    *Client
	base http.RoundTripper
	// roundTrips counts RoundTrip calls for one request: more than one means
	// the client followed a redirect, so an earlier hop reached a server.
	roundTrips  *atomic.Int32
	redirectHop func(*http.Request) error
}

func (t dispatchTrackingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.roundTrips.Load() > 0 {
		if err := t.redirectHop(req); err != nil {
			return nil, err
		}
	}
	t.roundTrips.Add(1)
	resp, err := t.base.RoundTrip(req)
	if err == nil {
		t.c.publishServerWaits(resp)
	}
	return resp, err
}

func (c *Client) requestHTTPClient() *http.Client {
	selected := c.HTTPClient
	if selected == nil {
		selected = http.DefaultClient
	}

	client := *selected
	callerCheckRedirect := selected.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) == 0 {
			return nil
		}
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		initialURL := *via[0].URL
		if !sameOrigin(req.URL, &initialURL) {
			return fmt.Errorf("refusing cross-origin redirect")
		}
		if callerCheckRedirect != nil {
			if err := callerCheckRedirect(req, via); err != nil {
				return err
			}
			if !sameOrigin(req.URL, &initialURL) {
				return fmt.Errorf("refusing cross-origin redirect")
			}
		}
		from, to := LibraryIdentity(&initialURL), LibraryIdentity(req.URL)
		if from != to {
			return &LibraryRedirectError{From: from, To: to}
		}
		return nil
	}
	return &client
}
func New(cfg *config.Config, timeout time.Duration, rateLimit float64) *Client {
	// The cache root is deliberately fixed at <home>/.cache/zotio and ignores
	// path overrides: the cache treats its root as wholly owned and deletes
	// files in it, so it must never be pointed at a directory zotio did not
	// create. With no absolute home it is disabled, never shared.
	cacheDir := ""
	if home, err := cliutil.HomeDir(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v; response cache disabled\n", err)
	} else {
		cacheDir = filepath.Join(home, ".cache", "zotio")
	}
	httpClient := newHTTPClient(timeout, nil)
	baseURL := sanitizeClientBaseURL(cfg.BaseURL)
	c := &Client{
		BaseURL:    baseURL,
		Config:     cfg,
		HTTPClient: httpClient,
		cacheDir:   cacheDir,
		limiter:    cliutil.NewAdaptiveLimiter(rateLimit),
		backoff:    cliutil.NewBackoffGate(),
		inflight:   make(chan struct{}, maxInFlightRequests),
	}
	c.SetContext(sigintContext())
	return c
}

// CloneForRead returns a read-only client targeting baseURL (mutating methods on
// it return an error without dispatching), sharing the config,
// HTTP client, rate limiter, and cancellation context but with fresh
// synchronization state. A Client must never be copied by value because it holds
// sync.Once values and mutexes; global schema endpoints need the library prefix
// stripped from BaseURL, so clone explicitly instead.
//
// The base URL runs through the same trusted-base validation as New: a base the
// original client never validated falls back to the default instead of
// receiving the API key and configured headers. Callers that derive the clone
// base from the already-validated BaseURL pass validation unchanged.
func (c *Client) CloneForRead(baseURL string) *Client {
	clone := &Client{
		BaseURL:    sanitizeClientBaseURL(baseURL),
		Config:     c.Config,
		HTTPClient: c.HTTPClient,
		DryRun:     c.DryRun,
		NoCache:    c.NoCache,
		Quiet:      c.Quiet,
		Refusal:    c.Refusal,
		readOnly:   true,
		cacheDir:   c.cacheDir,
		limiter:    c.limiter,
		backoff:    c.backoff,
		inflight:   c.inflight,
		LocalWrite: c.LocalWrite,
	}
	clone.SetContext(c.Context())
	return clone
}

// Context returns the base context used by the signature-stable wrappers. It is
// never nil, so a caller that borrows the context (see SetContext) can always
// restore what it found.
func (c *Client) Context() context.Context {
	return c.baseCtx()
}

func (c *Client) baseCtx() context.Context {
	// tolerate zero-value clients while still giving
	// normal clients a SIGINT/SIGTERM-cancellable context.
	if c == nil {
		return context.Background()
	}
	if ctx := c.ctx.Load(); ctx != nil && *ctx != nil {
		return *ctx
	}
	return context.Background()
}

// SetContext replaces the client's base context used by the signature-stable
// wrappers (Get/Post/...). Entry points pass cmd.Context() so per-command
// deadlines and MCP request cancellation abort in-flight HTTP work, not only
// process interrupts. A nil ctx is ignored, preserving the interrupt default.
//
// The context is owned by whoever built the client. A callee that installs a
// shorter deadline for one route MUST capture Context() first and restore it,
// otherwise it hands the caller back a client bound to a cancelled context.
func (c *Client) SetContext(ctx context.Context) {
	if c == nil || ctx == nil {
		return
	}
	c.ctx.Store(&ctx)
}

// RateLimit returns the current effective rate limit in req/s. Returns 0 if disabled.
func (c *Client) RateLimit() float64 {
	return c.limiter.Rate()
}

// Plane identifies which Zotero API this client reads from. The local desktop API
// and api.zotero.org number object versions independently, so anything persisting
// a version cursor must record which plane issued it.
func (c *Client) Plane() string {
	return c.BaseURL
}

// public wrappers keep their signatures while using the client base context
// (seeded from cmd.Context() via SetContext) so interrupts, per-command
// deadlines, and MCP request cancellation all cancel their HTTP work.
func (c *Client) Get(path string, params map[string]string) (json.RawMessage, error) {
	return c.GetWithHeaders(path, params, nil)
}

func (c *Client) GetWithHeaders(path string, params map[string]string, headers map[string]string) (json.RawMessage, error) {
	return c.getWithHeadersContext(c.baseCtx(), path, params, headers)
}

// GetWithHeadersContext is GetWithHeaders honoring a caller-provided context.
// A nil ctx falls back to the client base context.
func (c *Client) GetWithHeadersContext(ctx context.Context, path string, params map[string]string, headers map[string]string) (json.RawMessage, error) {
	return c.getWithHeadersContext(ctx, path, params, headers)
}

// GetContext is Get honoring a caller-provided context, for callers fanning out
// under a cancellable context (e.g. FanoutRun) that must abort in-flight fetches
// on cancellation. A nil ctx falls back to the client base context.
func (c *Client) GetContext(ctx context.Context, path string, params map[string]string) (json.RawMessage, error) {
	return c.getWithHeadersContext(ctx, path, params, nil)
}

// ExpectsJSON reports whether a GET format returns JSON. Zotero defaults to
// JSON; other formats can return plain text or XML.
func ExpectsJSON(params map[string]string) bool {
	switch params["format"] {
	case "", "json", "csljson", "versions":
		return true
	default:
		return false
	}
}

func (c *Client) getWithHeadersContext(ctx context.Context, path string, params map[string]string, headers map[string]string) (json.RawMessage, error) {
	if ctx == nil {
		ctx = c.baseCtx()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A path whose resource type this build does not recognize is deliberately
	// uncacheable. Invalidation is per resource type now, so an unclassified
	// entry could only ever be dropped by the unclassified-write full clear; a
	// classified write (PATCH /items) would leave it in place and a later read
	// would serve pre-write bytes. Refusing to cache it costs one re-fetch.
	namespace, classified := cacheNamespace(path)
	cacheable := classified && !c.NoCache && !c.DryRun && c.cacheDir != ""
	var generation cacheGenerationToken
	if cacheable {
		// Capture before either a cache lookup or HTTP work. A mutation advances
		// this namespace's generation before removing its entries, preventing
		// this GET from publishing a response that predates that mutation.
		var snapshotErr error
		generation, snapshotErr = c.cacheGenerationSnapshot(namespace)
		if snapshotErr != nil {
			// A cache-generation marker we cannot read cannot safely coordinate
			// this process with other clients, so bypass this optional cache.
			cacheable = false
		} else if cached, ok := c.readCache(generation, path, params, headers); ok {
			if !ExpectsJSON(params) || json.Valid(cached) {
				return cached, nil
			}
			// Old cache entries can contain a malformed JSON body. Refetch it
			// instead of pinning that body until the cache entry expires.
		}
	}
	result, _, err := c.do(ctx, "GET", path, params, nil, headers)
	if err == nil && cacheable && (!ExpectsJSON(params) || json.Valid(result)) {
		if werr := c.writeCacheAtGeneration(generation, path, params, headers, result); werr != nil {
			c.cacheWarnOnce.Do(func() {
				fmt.Fprintf(os.Stderr, "warning: caching response failed (%v); continuing without response cache\n", werr)
			})
		}
	}
	return result, err
}

// ProbeGet issues a GET and discards the body, returning only the HTTP STATUS
// code. It is for reachability and capability checks (does this endpoint exist,
// is this plane up), where the body is irrelevant and a non-2xx is the answer
// rather than a failure. It bypasses the response cache, since a cached status
// would defeat the purpose.
func (c *Client) ProbeGet(path string) (int, error) {
	return c.ProbeGetContext(c.baseCtx(), path)
}

// ProbeGetContext is ProbeGet bound to ctx, so a caller with a shorter
// deadline than the client's base context aborts the in-flight request. A nil
// ctx falls back to the client base context.
func (c *Client) ProbeGetContext(ctx context.Context, path string) (int, error) {
	if ctx == nil {
		ctx = c.baseCtx()
	}
	_, status, err := c.do(ctx, "GET", path, nil, nil, nil)
	return status, err
}

func (c *Client) cacheKey(path string, params map[string]string, headers map[string]string) string {
	// Quote each field independently: a search term can itself contain
	// "|param:start=50", which must not alias the second page of a query.
	key := strconv.AppendQuote(nil, path)
	key = strconv.AppendQuote(key, c.BaseURL)
	appendFields := func(fields map[string]string) {
		key = append(key, '{')
		keys := make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			key = strconv.AppendQuote(key, k)
			key = strconv.AppendQuote(key, fields[k])
		}
		key = append(key, '}')
	}
	if c.Config != nil {
		key = strconv.AppendQuote(key, c.Config.AuthSource)
		key = strconv.AppendQuote(key, c.Config.AuthHeader())
		key = strconv.AppendQuote(key, c.Config.Path)
		appendFields(c.Config.Headers)
	}
	// Local writes bind reads to one desktop database and change how
	// keyed item lists are completed, even at the same loopback URL.
	if c.LocalWrite != nil {
		key = strconv.AppendQuote(key, c.LocalWrite.ServerID)
	}
	appendFields(params)
	appendFields(headers)
	h := sha256.Sum256(key)
	return hex.EncodeToString(h[:8])
}

// cacheInvalidationTargets maps the Zotero resource type a mutation wrote to
// every resource type whose cached reads that write can change. It doubles as
// the namespace allowlist: a leading path segment that is not a key here is
// unclassified.
//
// The map was derived by enumerating it in the direction that finds misses:
// for each cached READ, which writes can change its body — including a write
// made under a different library prefix. Asking the opposite question, what
// each write touches, hid two edges (`collections` -> `searches` and
// `items` -> `groups`) through a whole review pass. When an edge is arguable,
// it belongs in the map: over-invalidation costs one re-fetch of a cache that
// is regenerable by definition, while under-invalidation serves pre-write data.
//
// Read by read, with the write that reaches it:
//
//   - `/items*` (also `/items/<k>/children`, `/tags`, `/fulltext`): item
//     writes; collection writes, because membership is an item field; tag
//     writes, because `tags rename` and `tags delete` rewrite the owning items.
//   - `/collections*` (also `/collections/<k>/items`, `/collections/<k>/tags`):
//     collection writes; item writes, which change a collection's item list and
//     its `meta.numItems`; tag writes, which change the collection's tag list.
//   - `/tags`: tag writes; item writes, because zotio writes tags by PATCHing
//     the owning item (`internal/cli/items_tags_write.go`, `tags_rename.go`),
//     so an item write changes the library tag vocabulary.
//   - `/searches/<k>/items`: search writes; item and tag writes, because saved
//     searches are recomputed from item state; collection writes, because a
//     search scoped to a collection follows that collection and its recursive
//     descendants, so `collections delete` changes what `searches run` returns.
//   - `/groups` under the user prefix: item writes. This is the shape that hides
//     misses, because the written path and the stale read live under different
//     library prefixes: `items create --group G` writes `/items` with the base
//     URL rewritten to `/groups/G` (see internal/cli/helpers.go), while the
//     stale read is `/groups` under `/users/<id>`, whose `meta.numItems` counts
//     those items. Cache keys hash the base URL but namespace directories do
//     not, so clearing a namespace clears it for every library at once, which
//     is exactly what this edge needs.
//   - `/deleted`: every deletion. Zotero's delete log spans items, collections,
//     searches, tags and settings, so all five clear it.
//   - `/publications/items`: item writes; it is a filtered item projection.
//   - `/settings`: settings writes.
//   - `/keys/current` and the schema endpoints (`/itemTypes`, `/itemFields`,
//     ...): nothing zotio writes changes them. Key metadata is account state,
//     and the schema endpoints are global Zotero metadata outside the library,
//     so they clear only themselves.
//
// Every entry must list itself: invalidateCache uses this list verbatim.
var cacheInvalidationTargets = map[string][]string{
	"items":                {"items", "collections", "tags", "searches", "fulltext", "publications", "groups", "deleted"},
	"collections":          {"collections", "items", "searches", "deleted"},
	"tags":                 {"tags", "items", "collections", "searches", "deleted"},
	"searches":             {"searches", "deleted"},
	"fulltext":             {"fulltext", "items"},
	"publications":         {"publications", "items"},
	"settings":             {"settings", "deleted"},
	"deleted":              {"deleted"},
	"groups":               {"groups"},
	"keys":                 {"keys"},
	"itemTypes":            {"itemTypes"},
	"itemFields":           {"itemFields"},
	"itemTypeFields":       {"itemTypeFields"},
	"itemTypeCreatorTypes": {"itemTypeCreatorTypes"},
	"creatorFields":        {"creatorFields"},
}

// cacheNamespace derives a request's cache namespace from the leading segment
// of its path, which is the Zotero resource type: /items/ABCD/children yields
// "items", /tags yields "tags". It reports false for a segment absent from
// cacheInvalidationTargets.
//
// The set is an allowlist rather than "whatever the first segment happens to
// be" for three reasons: the dependency graph above is only defined for types
// this build knows; an unknown type has no safe invalidation scope, only a full
// clear; and an allowlist keeps the segment usable as a directory name, with no
// path traversal, no reserved Windows name, and no two namespaces colliding
// under the case-insensitive filesystems on macOS and Windows.
func cacheNamespace(path string) (string, bool) {
	segment := strings.TrimPrefix(path, "/")
	if end := strings.IndexAny(segment, "/?#"); end >= 0 {
		segment = segment[:end]
	}
	if _, known := cacheInvalidationTargets[segment]; !known {
		return "", false
	}
	return segment, true
}

// cacheFilePath locates one cached response. The namespace subdirectory is what
// makes selective invalidation possible at all: cacheKey is a truncated sha256
// of path, base URL, auth, params and headers, so the resource type cannot be
// recovered from the file name — it has to be recorded in the layout.
func (c *Client) cacheFilePath(namespace, path string, params map[string]string, headers map[string]string) string {
	return filepath.Join(c.cacheDir, namespace, c.cacheKey(path, params, headers)+".json")
}

// cacheEntryVersion prefixes every cache file. A cached response is framed as
// "<version> <generation> <length> <crc32c>\n<body>".
//
// The generation tag is what closes the invalidation race: invalidateCache
// publishes the new generation before it removes any file, and readers take no
// publication lock, so a GET can snapshot the new generation and still find a
// file written before the mutation — inside the RemoveAll window, or forever if
// the RemoveAll partly failed. An entry's mtime and JSON validity cannot detect
// that; a recorded generation can.
//
// Widening the publication lock to cover readers was rejected: it would
// serialize every read behind every writer to protect a window one RemoveAll
// long, and it still would not cover a partly failed RemoveAll, whose stale
// files outlive the lock.
//
// The length and checksum make a damaged file fail closed. A cache hit skips
// HTTP entirely and its bytes are returned to the caller AS the API response,
// so a frame whose header parses but whose body is short — say
// `zotio-cache/1 3 512 …` over `[{"key":"A"` — would render a truncated library
// and report success. Nothing else on the read path can catch that: the atomic
// rename protects against a torn write by this build, but the marker publication
// deliberately does not fsync, so a crash or a full disk can still leave a
// renamed file whose bytes are not the ones we wrote. The length catches
// truncation and extension deterministically; crc32c (hardware-accelerated on
// both release architectures) catches same-length corruption for one pass over
// bytes the caller is about to parse anyway. Validating the body as JSON instead
// would cost a full parse and still accept a fragment that happens to parse.
//
// The frame is a line prefix instead of a JSON envelope so the read path can
// return the body as a subslice of the file bytes. A large item list is then
// neither re-encoded on write nor unmarshaled and re-marshaled on read, and the
// bytes a caller sees stay byte-identical to the live response, which a
// json.RawMessage round trip would silently compact.
const cacheEntryVersion = "zotio-cache/1"

// cacheEntryChecksum is Castagnoli CRC-32, the polynomial with SSE 4.2 and
// ARMv8 CRC instruction support, so the integrity check costs a single fast
// pass rather than a second JSON parse.
var cacheEntryChecksum = crc32.MakeTable(crc32.Castagnoli)

func encodeCacheEntry(generation uint64, body json.RawMessage) []byte {
	header := cacheEntryVersion + " " + strconv.FormatUint(generation, 10) +
		" " + strconv.Itoa(len(body)) +
		" " + strconv.FormatUint(uint64(crc32.Checksum(body, cacheEntryChecksum)), 10) + "\n"
	framed := make([]byte, 0, len(header)+len(body))
	framed = append(framed, header...)
	return append(framed, body...)
}

// decodeCacheEntry splits a cache file into its generation tag and body,
// reporting false for anything this build did not write byte for byte.
func decodeCacheEntry(data []byte) (uint64, json.RawMessage, bool) {
	newline := bytes.IndexByte(data, '\n')
	if newline < 0 {
		return 0, nil, false
	}
	fields := strings.Split(string(data[:newline]), " ")
	if len(fields) != 4 || fields[0] != cacheEntryVersion {
		return 0, nil, false
	}
	generation, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0, nil, false
	}
	length, err := strconv.Atoi(fields[2])
	if err != nil {
		return 0, nil, false
	}
	checksum, err := strconv.ParseUint(fields[3], 10, 32)
	if err != nil {
		return 0, nil, false
	}
	body := data[newline+1:]
	if len(body) == 0 || len(body) != length {
		return 0, nil, false
	}
	if crc32.Checksum(body, cacheEntryChecksum) != uint32(checksum) {
		return 0, nil, false
	}
	return generation, json.RawMessage(body), true
}

func (c *Client) readCache(generation cacheGenerationToken, path string, params map[string]string, headers map[string]string) (json.RawMessage, bool) {
	cacheFile := c.cacheFilePath(generation.namespace, path, params, headers)
	info, err := os.Stat(cacheFile)
	if err != nil {
		return nil, false
	}
	const ttl = 5 * time.Minute
	// An entry stamped in the future means the clock moved back since it was
	// written; it is expired, not fresher than any entry could be.
	if age := time.Since(info.ModTime()); age < 0 || age > ttl {
		// Expired is a miss, never a delete: the refetch that follows
		// replaces the entry atomically, and a reader deleting by name could
		// remove a fresh response a concurrent GET just published.
		return nil, false
	}
	data, err := os.ReadFile(cacheFile)
	if err != nil {
		return nil, false
	}
	entryGeneration, body, ok := decodeCacheEntry(data)
	if !ok {
		return nil, false
	}
	if entryGeneration < generation.marker {
		// Written before the last invalidation of this namespace. That the file
		// still exists means this read either raced the removal or is looking at
		// a removal that failed; either way the bytes predate the mutation.
		return nil, false
	}
	return body, true
}

// cacheGenerationToken is the snapshot a GET takes before it looks at the
// cache: which namespace it reads, the process-shared generation of that
// namespace, and this process's own counter.
type cacheGenerationToken struct {
	namespace string
	memory    uint64
	marker    uint64
}

func (c *Client) cacheGenerationMarkerPath() string {
	return c.cacheDir + ".generation"
}

func (c *Client) cachePublicationLockPath() string {
	return c.cacheDir + ".publish.lock"
}

// readCacheGenerations reads the process-shared generation marker: a JSON
// object mapping cache namespace to its current generation. Unknown keys are
// preserved by callers rewriting the whole map, so a namespace this build does
// not know cannot have its counter rolled back.
func (c *Client) readCacheGenerations() (map[string]uint64, error) {
	data, err := os.ReadFile(c.cacheGenerationMarkerPath())
	if errors.Is(err, os.ErrNotExist) {
		return map[string]uint64{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading cache generation marker: %w", err)
	}
	trimmed := strings.TrimSpace(string(data))
	generations := map[string]uint64{}
	jsonErr := json.Unmarshal([]byte(trimmed), &generations)
	if jsonErr == nil {
		if generations == nil {
			// Top-level JSON `null` unmarshals into a nil map without error, and
			// a nil map panics on assignment in invalidateCache — a damaged
			// marker would crash every write, not just fail one. Treat it as
			// unreadable so callers take their fail-closed path.
			return nil, fmt.Errorf("parsing cache generation marker: %s holds JSON null", c.cacheGenerationMarkerPath())
		}
		return generations, nil
	}
	// A marker written before the cache was namespaced holds a single decimal
	// counter. Read it as a floor for every namespace instead of rejecting it:
	// an unreadable marker disables the response cache for the whole install
	// and makes every mutation warn, and the read path cannot repair the file
	// because it holds no publication lock. Only the counter has to carry over
	// — pre-namespace entries are flat files under cacheDir that this build
	// never looks at.
	legacy, legacyErr := strconv.ParseUint(trimmed, 10, 64)
	if legacyErr != nil {
		return nil, fmt.Errorf("parsing cache generation marker: %w", errors.Join(jsonErr, legacyErr))
	}
	generations = make(map[string]uint64, len(cacheInvalidationTargets))
	for namespace := range cacheInvalidationTargets {
		generations[namespace] = legacy
	}
	return generations, nil
}

func (c *Client) cacheGenerationSnapshot(namespace string) (cacheGenerationToken, error) {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	generations, err := c.readCacheGenerations()
	if err != nil {
		return cacheGenerationToken{}, err
	}
	return cacheGenerationToken{namespace: namespace, memory: c.cacheGeneration, marker: generations[namespace]}, nil
}

// cacheInvalidationWait bounds how long an invalidation waits for the writer of
// one cache file. Giving up leaves an entry from before the write for other
// processes to serve, so it outlasts a slow disk. A var so tests can extend it.
var cacheInvalidationWait = 2 * time.Second

func (c *Client) acquireCachePublicationLock(operation string, wait time.Duration) (*cliutil.WriterLock, error) {
	deadline := time.Now().Add(wait)
	for {
		lock, err := cliutil.AcquireWriterLock(c.cachePublicationLockPath(), operation)
		if err == nil {
			return lock, nil
		}
		var busy *cliutil.WriterLockBusyError
		if !errors.As(err, &busy) || wait <= 0 || !time.Now().Before(deadline) {
			return nil, err
		}
		time.Sleep(time.Millisecond)
	}
}

func (c *Client) writeCacheAtGeneration(generation cacheGenerationToken, path string, params map[string]string, headers map[string]string, data json.RawMessage) error {
	if generation.namespace == "" {
		// An entry written flat into cacheDir is exactly the file layout a
		// pre-namespace zotio reads, so it would hand this framed body to a
		// caller as an API response, and no selective invalidation could reach
		// it. Callers derive the namespace before deciding a GET is cacheable;
		// an empty one is a programming error, not a cache miss to swallow.
		return fmt.Errorf("caching %s: no cache namespace in generation token", path)
	}
	// Never cache an empty list. zotio reads the local desktop API while writes
	// route to api.zotero.org, so for a few seconds after a write a filtered
	// query legitimately returns nothing — and caching that pinned the emptiness
	// for the full TTL, long after the read plane had caught up. An empty result
	// is also the cheapest possible re-fetch, so there is nothing to protect.
	if isEmptyJSONList(data) {
		return nil
	}
	// Chmod as well as MkdirAll: cached Zotero API payloads contain private
	// library metadata, so keep the directory and files private even when they
	// already existed with older world-readable permissions. Both levels are
	// chmodded because MkdirAll leaves an existing directory's mode alone and
	// cacheDir can predate this build.
	//
	// Directory preparation is intentionally outside cacheMu. The mutex only
	// protects the generation check and atomic file publication; it never
	// serializes network requests.
	namespaceDir := filepath.Join(c.cacheDir, generation.namespace)
	if err := os.MkdirAll(namespaceDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(c.cacheDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(namespaceDir, 0o700); err != nil {
		return err
	}
	cacheFile := c.cacheFilePath(generation.namespace, path, params, headers)

	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if generation.memory != c.cacheGeneration {
		return nil
	}

	lock, err := c.acquireCachePublicationLock("publishing response cache", 0)
	if err != nil {
		var busy *cliutil.WriterLockBusyError
		if errors.As(err, &busy) {
			// Cache publication is optional; leave the successful GET uncached
			// rather than making it wait behind another process's publication.
			return nil
		}
		return err
	}
	generations, markerErr := c.readCacheGenerations()
	if markerErr != nil {
		return errors.Join(markerErr, lock.Release())
	}
	marker := generations[generation.namespace]
	if generation.marker != marker {
		return lock.Release()
	}
	// Hold both locks through rename so neither a local nor another process's
	// invalidation can advance the marker between this check and publication.
	if c.cachePublishBeforeWrite != nil {
		c.cachePublishBeforeWrite()
	}
	writeErr := cliutil.AtomicWriteFile(cacheFile, encodeCacheEntry(marker, data), 0o600, 0o700)
	return errors.Join(writeErr, lock.Release())
}

// isEmptyJSONList reports whether a response body is an empty JSON array,
// ignoring surrounding whitespace.
func isEmptyJSONList(data json.RawMessage) bool {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) < 2 || trimmed[0] != '[' {
		return false
	}
	return len(bytes.TrimSpace(trimmed[1:len(trimmed)-1])) == 0 && trimmed[len(trimmed)-1] == ']'
}

// InvalidateCacheFor clears cached reads affected by an external write to path,
// including dependent resources such as collections and tags for item writes.
func (c *Client) InvalidateCacheFor(path string) error {
	return c.invalidateCache(path)
}

// invalidateCache drops the cached reads that a mutation of path can have
// changed, so the next read cannot return a pre-mutation snapshot.
//
// The rule: clear the mutation's own resource type plus the resource types
// whose reads project its state, per cacheInvalidationTargets. A path whose
// resource type this build does not recognize clears the whole cache directory
// and advances every namespace — under-invalidating an unclassified write would
// silently serve pre-write data, which is far worse than dropping a cache that
// is regenerable by definition. Note the scale of the item edge set: an item
// write clears almost every library namespace, because tags, collection
// membership, search results and fulltext all live on items. The selectivity
// pays off on non-item writes, which leave unrelated resource types cached.
//
// This replaced a wholesale clear of the entire cache on every mutation, which
// the opaque sha256 cache keys used to force; entries now live under a
// subdirectory named for their resource type, so the type is recoverable from
// the layout without decoding a key.
//
// Only the namespaces being cleared advance their generation. A single global
// counter would strand an untouched resource type's entries behind an
// advanced marker, turning every selective clear into a full one.
func (c *Client) invalidateCache(path string) error {
	if c.cacheDir == "" {
		return nil
	}

	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()

	namespace, classified := cacheNamespace(path)
	targets := cacheInvalidationTargets[namespace]
	if !classified {
		targets = make([]string, 0, len(cacheInvalidationTargets))
		for known := range cacheInvalidationTargets {
			targets = append(targets, known)
		}
	}

	lock, err := c.acquireCachePublicationLock("invalidating response cache", cacheInvalidationWait)
	if err != nil {
		return err
	}
	generations, markerErr := c.readCacheGenerations()
	if markerErr != nil {
		// Fail closed. A marker this process cannot read cannot be advanced, so
		// nothing would stop a later read from serving a pre-mutation entry;
		// remove the whole cache directory instead of leaving entries behind a
		// marker nobody can interpret. The marker itself is deliberately NOT
		// repaired: rewriting it with a counter this process invented could
		// publish a value below one already recorded in a surviving entry, and
		// that entry would then pass the generation check. Leaving it unreadable
		// keeps every other client bypassing the cache instead. The error still
		// propagates, so the caller warns.
		return errors.Join(markerErr, os.RemoveAll(c.cacheDir), lock.Release())
	}
	// One generation above every counter this process has issued and every
	// counter the targets currently hold, so a marker that somehow went
	// backwards cannot let this process reissue a generation whose entries are
	// still on disk.
	next := c.cacheGeneration
	for _, target := range targets {
		if generations[target] > next {
			next = generations[target]
		}
	}
	next++
	for _, target := range targets {
		generations[target] = next
	}
	marker, markerErr := json.Marshal(generations)
	if markerErr != nil {
		return errors.Join(markerErr, lock.Release())
	}
	// AtomicWriteFile intentionally does not fsync; this marker only prevents
	// stale cache publication and the response cache is regenerable.
	if markerErr = cliutil.AtomicWriteFile(c.cacheGenerationMarkerPath(), marker, 0o600, 0o700); markerErr != nil {
		return errors.Join(markerErr, lock.Release())
	}
	// Advance in memory after publishing the process-shared marker and before
	// removal. GETs holding the prior token must skip their later writes.
	c.cacheGeneration = next
	if !classified {
		return errors.Join(os.RemoveAll(c.cacheDir), lock.Release())
	}
	var removeErr error
	for _, target := range targets {
		removeErr = errors.Join(removeErr, os.RemoveAll(filepath.Join(c.cacheDir, target)))
	}
	c.removeLegacyFlatCacheEntries()
	return errors.Join(removeErr, lock.Release())
}

// removeLegacyFlatCacheEntries deletes the pre-namespace cache layout: entries
// written directly into cacheDir as <key>.json, before entries moved one level
// down into a per-resource-type subdirectory.
//
// They have to be swept explicitly. This build never reads them, so their TTL
// removal in readCache never runs, and a selective invalidation only removes
// namespace subdirectories — so after an upgrade a flat entry for every read
// the user had cached would sit in ~/.cache/zotio until an unclassified write
// happened to force a full clear, or forever. Sweeping here bounds it: the
// first mutation after the upgrade clears them, and every later sweep finds an
// empty listing. Only regular top-level *.json files match, which the new
// layout never creates; the generation marker and publication lock are
// siblings of cacheDir, not entries inside it.
//
// Errors are deliberately ignored rather than joined into the invalidation
// result. These files are unreachable, so failing to delete one is not a
// staleness risk, and reporting it would raise the caller's "a later read may
// return stale data" warning for a housekeeping problem.
func (c *Client) removeLegacyFlatCacheEntries() {
	entries, err := os.ReadDir(c.cacheDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		_ = os.Remove(filepath.Join(c.cacheDir, entry.Name()))
	}
}

// RawBody carries a pre-encoded request payload with an explicit content type.
// doRequest sends it verbatim instead of JSON-marshaling it, for endpoints that
// consume non-JSON bodies (e.g. Zotero's form-encoded file-upload protocol).
type RawBody struct {
	ContentType string
	Data        []byte
}

// The mutating verbs below all return (body, status, error), where the int is
// the HTTP STATUS CODE the server replied with.
//
// That is worth stating because this type also exposes reads returning
// (body, int, error) where the int is a Zotero OBJECT VERSION, not a status:
// GetWithVersion and GetFromWriteBaseWithVersion. The two shapes are identical
// to the compiler, so a caller that confuses them type-checks cleanly and then
// misreads the number - a version of 0 looks like "no status", and a high
// version looks like nothing at all. Read the method you are calling.
//
// Status is returned rather than folded into the error because a Zotero write
// can fail meaningfully with a body: 412 carries the conflict, 409 the target
// state, and 200 with a per-object failures map is a partial success.

// Post sends a JSON body. The int is the HTTP status code.
func (c *Client) Post(path string, body any) (json.RawMessage, int, error) {
	return c.do(c.baseCtx(), "POST", path, nil, body, nil)
}

// PostFormWithHeaders sends application/x-www-form-urlencoded values, for the
// Zotero file-upload protocol endpoints that reject JSON bodies. The int is the
// HTTP status code.
func (c *Client) PostFormWithHeaders(path string, form url.Values, headers map[string]string) (json.RawMessage, int, error) {
	body := RawBody{ContentType: "application/x-www-form-urlencoded", Data: []byte(form.Encode())}
	return c.do(c.baseCtx(), "POST", path, nil, body, headers)
}

// PostWithHeaders sends a JSON body with per-request headers. The int is the
// HTTP status code.
func (c *Client) PostWithHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, error) {
	return c.do(c.baseCtx(), "POST", path, nil, body, headers)
}

// LibraryWriteToken scopes a caller's Zotero-Write-Token to the library the
// request path names. Zotero remembers write tokens per API key, not per
// library, so without the scope the same intent sent to the personal library
// and a group with one key would collide: the second create would get 412
// before Zotero looked at its library.
//
// A key reaches exactly one personal library, so a users/<id> token is
// already unique to its library and stays as the caller derived it: a retry
// of a personal create interrupted under an older zotio still replays the
// token that version sent. A groups/<id> token mixes in the group, so no two
// libraries share a token. Both forms are deterministic, so a retry in the
// same library replays its token.
func LibraryWriteToken(requestPath, token string) string {
	group := writeTokenGroup(requestPath)
	if group == "" {
		return token
	}
	sum := sha256.Sum256([]byte("groups/" + group + "\x00" + token))
	return hex.EncodeToString(sum[:16]) // Zotero accepts at most 32 characters.
}

// writeTokenGroup returns the canonical group ID (no leading zeros, so
// groups/0123 and groups/123 share one token) when the first library a
// request path names is groups/<id>, or "" for a users/<id> path or none.
func writeTokenGroup(requestPath string) string {
	segments := strings.Split(requestPath, "/")
	for i := 0; i+1 < len(segments); i++ {
		if (segments[i] == "users" || segments[i] == "groups") && segments[i+1] != "" {
			if segments[i] != "groups" {
				return ""
			}
			if id := strings.TrimLeft(segments[i+1], "0"); id != "" {
				return id
			}
			return "0"
		}
	}
	return ""
}

// conditionalBodyHeader marks a request whose precondition lives in the body
// rather than a header. It is consumed and removed by doRequestOnBase and is
// never sent.
const conditionalBodyHeader = "X-Zotio-Conditional-Body"

// PostVersionedObjects sends a multi-object write whose every element carries
// its own `version` precondition. Unlike a plain Post it is rate-limit
// retry-safe: an explicit 429 is unambiguous, and replaying a per-object
// conditional write is at-most-once, so a retry cannot double-apply. Without
// this a batched write loses both the 429 retry and the adaptive limiter's
// back-off that every per-item guarded PATCH gets.
func (c *Client) PostVersionedObjects(path string, body any) (json.RawMessage, int, error) {
	return c.do(c.baseCtx(), "POST", path, nil, body, map[string]string{conditionalBodyHeader: "1"})
}

// Delete removes the object at path. The int is the HTTP status code.
func (c *Client) Delete(path string) (json.RawMessage, int, error) {
	return c.do(c.baseCtx(), "DELETE", path, nil, nil, nil)
}

// DeleteWithHeaders removes the object at path, carrying per-request headers
// such as If-Unmodified-Since-Version. The int is the HTTP status code.
func (c *Client) DeleteWithHeaders(path string, headers map[string]string) (json.RawMessage, int, error) {
	return c.do(c.baseCtx(), "DELETE", path, nil, nil, headers)
}

// Put replaces the object at path. The int is the HTTP status code.
func (c *Client) Put(path string, body any) (json.RawMessage, int, error) {
	return c.do(c.baseCtx(), "PUT", path, nil, body, nil)
}

// PutWithHeaders replaces the object at path, carrying per-request headers.
// The int is the HTTP status code.
func (c *Client) PutWithHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, error) {
	return c.do(c.baseCtx(), "PUT", path, nil, body, headers)
}

// Patch updates fields of the object at path. The int is the HTTP status code.
func (c *Client) Patch(path string, body any) (json.RawMessage, int, error) {
	return c.do(c.baseCtx(), "PATCH", path, nil, body, nil)
}

// PatchWithHeaders updates fields of the object at path, carrying per-request
// headers such as If-Unmodified-Since-Version. The int is the HTTP status code.
func (c *Client) PatchWithHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, error) {
	return c.do(c.baseCtx(), "PATCH", path, nil, body, headers)
}

// do executes an HTTP request. headerOverrides, when non-nil, override global
// RequiredHeaders for this specific request (used for per-endpoint API versioning).
func (c *Client) doRequest(ctx context.Context, method, path string, params map[string]string, body any, headerOverrides map[string]string) (json.RawMessage, int, http.Header, error) {
	return c.doRequestOnBase(ctx, "", method, path, params, body, headerOverrides)
}

// doRequestOnBase is doRequest against an explicit base URL. An empty
// baseOverride keeps the normal read/write classification in baseURLFor; only a
// caller that must reach a specific plane (see GetFromWriteBaseWithVersion)
// passes one.
func (c *Client) doRequestOnBase(ctx context.Context, baseOverride, method, path string, params map[string]string, body any, headerOverrides map[string]string) (_ json.RawMessage, _ int, _ http.Header, retErr error) {
	// all network construction below requires a
	// non-nil context so callers can cancel request creation, dialing, and reads.
	if ctx == nil {
		ctx = context.Background()
	}
	if c.readOnly && isMutatingMethod(method) {
		return nil, 0, nil, fmt.Errorf("%s %s: refused: this client was made by CloneForRead and is read-only", method, path)
	}
	if c.Refusal != nil && (!c.DryRun || !isMutatingMethod(method)) {
		return nil, 0, nil, c.Refusal
	}
	// A multi-object write carries its precondition as each object's body
	// `version` because one If-Unmodified-Since-Version header cannot express
	// many versions. That is still a conditional write — a replay after an
	// explicit 429 is at-most-once per object, exactly as a header
	// precondition is — so callers declare it with this internal marker and
	// the request becomes rate-limit-retry-safe. The marker never reaches the
	// wire or the dry-run rendering.
	conditionalBody := false
	if _, marked := headerOverrides[conditionalBodyHeader]; marked {
		conditionalBody = true
		filtered := make(map[string]string, len(headerOverrides))
		for name, value := range headerOverrides {
			if name != conditionalBodyHeader {
				filtered[name] = value
			}
		}
		headerOverrides = filtered
	}
	// A mutating request that fails after dispatch may still have committed
	// server-side (a 5xx or dropped response that lost the success, or a
	// write-token 412), so drop cached reads on any error:
	// reconciliation re-reads must observe fresh state. Harmless on the rare
	// pre-dispatch failure — it only forces a cache miss on the next read.
	mutationSucceeded := false
	defer func() {
		if retErr != nil && !mutationSucceeded && method != http.MethodGet && !c.DryRun {
			if err := c.invalidateCache(path); err != nil {
				retErr = errors.Join(retErr, err)
			}
		}
	}()
	base := baseOverride
	if base == "" {
		var err error
		base, err = c.baseURLFor(ctx, method)
		if err != nil {
			// A --dry-run mutation is never dispatched, so an unresolved write
			// route (keyless preview) still renders its request preview against
			// the read base; a live mutation refuses before any network I/O.
			if !c.DryRun || !isMutatingMethod(method) {
				return nil, 0, nil, err
			}
			base = c.BaseURL
		}
	}
	targetURL := base + path
	var bodyBytes []byte
	bodyContentType := "application/json"
	if body != nil {
		if raw, ok := body.(RawBody); ok {
			bodyBytes = raw.Data
			if raw.ContentType != "" {
				bodyContentType = raw.ContentType
			}
		} else {
			b, err := json.Marshal(body)
			if err != nil {
				return nil, 0, nil, fmt.Errorf("marshaling body: %w", err)
			}
			bodyBytes = b
		}
	}

	// Resolve auth material before the dry-run branch so --dry-run can preview
	// exactly what would be sent. Uses only cached credentials; a token that
	// requires a network refresh will be re-fetched on the live request path,
	// not during dry-run.
	authHeader, err := c.authHeader()
	if err != nil {
		return nil, 0, nil, err
	}

	// Build the request for dry-run display or actual execution.
	//
	// --dry-run means "do not CHANGE anything on the server", not "do not
	// TALK to the server". Only mutating verbs take the short-circuit below;
	// GET/HEAD always execute live. A preview command (e.g. "vault resolve")
	// reads current state before describing a would-be mutation, and that
	// read has to be real or the preview describes a fiction. This also
	// means a read error under --dry-run (a 404 for something deleted
	// upstream, a 500, ...) surfaces normally instead of being swallowed by
	// a fabricated always-success sentinel — which is exactly the property a
	// preview needs to detect remote drift. Reuses baseURLFor's read/write
	// classification (isMutatingMethod) rather than a second, divergent list.
	//
	// Because GET/HEAD never take this branch anymore, Get/GetWithHeaders/
	// GetWithHeadersContext (which discard the status int) can no longer
	// receive the synthetic dry-run body at all, so the historical hazard of
	// a fabricated response being indistinguishable from a real one through
	// those callers is closed by construction, not by a status-code
	// convention those callers would have to opt into.
	if c.LocalWrite != nil {
		// The cloud key never goes to the desktop, not even in a preview.
		authHeader = c.LocalWrite.Key
	}
	if err := c.LocalWrite.refuse(method, c.DryRun); err != nil {
		return nil, 0, nil, err
	}
	if c.DryRun && isMutatingMethod(method) {
		respBody, status, derr := c.dryRun(method, targetURL, path, params, bodyBytes, headerOverrides, authHeader)
		return respBody, status, nil, derr
	}

	const maxRetries = 3
	var lastErr error
	var ambiguousFailures []error
	wrapAmbiguous := func(attempts int, final error) error {
		if !isMutatingMethod(method) || len(ambiguousFailures) == 0 {
			return final
		}
		causes := make([]error, 0, len(ambiguousFailures)+1)
		if final != nil {
			causes = append(causes, final)
		}
		causes = append(causes, ambiguousFailures...)
		return &AmbiguousWriteError{
			Method: method, Path: path, Attempts: attempts, Err: errors.Join(causes...),
		}
	}

	// Advance the cache generation BEFORE the write is dispatched, not only
	// after it succeeds. A process killed between the server committing the
	// write and the post-response invalidation would otherwise leave the
	// pre-write responses (and the old generation marker) to be served as
	// current by the next run until their TTL lapses. The post-response
	// invalidation below still runs and also catches a read that re-cached
	// pre-write data in between. A failure here only warns: the request has
	// not been sent, and refusing every write over a cache-directory problem
	// would turn regenerable state into an outage.
	if isMutatingMethod(method) && !c.DryRun {
		if ierr := c.invalidateCache(path); ierr != nil {
			c.warnCacheInvalidation(method, path, ierr)
		}
	}

	// releaseSlot frees the session slot the current attempt holds. The
	// deferred call frees it if anything between dispatch and the end of the
	// body read panics.
	var releaseSlot func()
	freeSlot := func() {
		if releaseSlot != nil {
			releaseSlot()
			releaseSlot = nil
		}
	}
	defer freeSlot()

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, nil, wrapAmbiguous(attempt, err)
		}
		var bodyReader io.Reader
		if bodyBytes != nil {
			bodyReader = strings.NewReader(string(bodyBytes))
		}

		req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
		if err != nil {
			return nil, 0, nil, fmt.Errorf("creating request: %w", err)
		}
		if bodyBytes != nil {
			req.Header.Set("Content-Type", bodyContentType)
		}

		if params != nil {
			q := req.URL.Query()
			for k, v := range params {
				if v != "" {
					q.Set(k, v)
				}
			}
			req.URL.RawQuery = q.Encode()
		}

		// only attach the Zotero API
		// key to trusted Zotero/local API origins, so a hostile ZOTERO_BASE_URL
		// override cannot harvest credentials.
		trustedForAuth := shouldSendZoteroAuth(req.URL)
		if authHeader != "" && trustedForAuth {
			req.Header.Set("Zotero-API-Key", authHeader)
		}
		if c.Config != nil {
			for k, v := range c.Config.Headers {
				// Positive rule: user-configured headers are secret-bearing
				// by default (Authorization, tokens). Only a small
				// non-secret allowlist merges onto a destination that is
				// not trusted for auth (e.g. the local loopback plane).
				if !trustedForAuth && !isUntrustedSafeConfigHeader(k) {
					continue
				}
				req.Header.Set(k, v)
			}
		}
		// Per-endpoint header overrides (e.g., different API version per resource)
		for k, v := range headerOverrides {
			req.Header.Set(k, v)
		}
		// Versioned objects have their own preconditions. A configured write
		// token would hide per-object conflicts on replay.
		if conditionalBody {
			req.Header.Del("Zotero-Write-Token")
		} else if token := req.Header.Get("Zotero-Write-Token"); token != "" {
			req.Header.Set("Zotero-Write-Token", LibraryWriteToken(req.URL.Path, token))
		}
		// Rehearsal affordance: force the precondition stale so a live run can
		// provoke Zotero's own 412 and exercise the conflict contract end to
		// end. Applied here, after headerOverrides, because this is the single
		// point every write's If-Unmodified-Since-Version passes through — and
		// only when the request already carries one, so it can never ADD a
		// precondition to a write that deliberately omits it, nor turn an
		// unguarded write into a guarded one. No-op unless
		// ZOTIO_TEST_STALE_VERSION is set. See cliutil.StaleVersionEnvVar.
		if req.Header.Get("If-Unmodified-Since-Version") != "" {
			if stale, ok := cliutil.StaleVersionOverride(); ok {
				req.Header.Set("If-Unmodified-Since-Version", strconv.Itoa(stale))
			}
		}
		// Backstop for per-request overrides: never let an auth header reach
		// a destination that is not trusted for auth, even if a caller put
		// it in headerOverrides directly.
		if !trustedForAuth {
			req.Header.Del("Zotero-API-Key")
			req.Header.Del("Authorization")
		}
		c.LocalWrite.setHeaders(req)
		if req.Header.Get("User-Agent") == "" {
			req.Header.Set("User-Agent", "zotio/0.1.0")
		}
		if err := ctx.Err(); err != nil {
			return nil, 0, nil, wrapAmbiguous(attempt, err)
		}
		// A mutating request is never replayed after a transport error or a
		// 5xx, with or without a write token. Zotero commits each object of a
		// batch in its own transaction and stores the token only after the
		// whole request finished, so a replay that follows a partial commit, or
		// overtakes a first request that still runs, creates duplicates. Only
		// an explicit 429 is unambiguous enough to retry.
		isRead := method == http.MethodGet || method == http.MethodHead
		rateLimitRetrySafe := isRead || conditionalBody ||
			req.Header.Get("Zotero-Write-Token") != "" ||
			req.Header.Get("If-Unmodified-Since-Version") != "" ||
			req.Header.Get("If-Match") != "" ||
			req.Header.Get("If-None-Match") != ""
		httpClient := c.requestHTTPClient()
		var roundTrips atomic.Int32
		transport := httpClient.Transport
		if transport == nil {
			transport = http.DefaultTransport
		}
		// Every hop, redirects included, is observed first and then waits for
		// the gate, a session slot and a rate-limit token, so no hook ever
		// holds a slot. The first hop waits here, outside the per-request
		// timeout.
		dispatch := func(hop *http.Request) error {
			if c.OnWriteRequest != nil && isMutatingVerb(hop.Method) {
				c.OnWriteRequest(hop)
			}
			release, err := c.acquireRequestSlot(hop.Context())
			if err != nil {
				return err
			}
			releaseSlot = release
			return nil
		}
		httpClient.Transport = dispatchTrackingTransport{c: c, base: transport, roundTrips: &roundTrips, redirectHop: func(hop *http.Request) error {
			// net/http closed the previous hop's body before this hop.
			freeSlot()
			return dispatch(hop)
		}}
		// connUsed records whether ANY hop of this request (redirects and
		// net/http's own internal retries included) ever held a connection or
		// began writing. A dial that failed before that point carried nothing.
		var connUsed atomic.Bool
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn:      func(httptrace.GotConnInfo) { connUsed.Store(true) },
			WroteHeaders: func() { connUsed.Store(true) },
			WroteRequest: func(httptrace.WroteRequestInfo) { connUsed.Store(true) },
		}))
		if err := dispatch(req); err != nil {
			return nil, 0, nil, wrapAmbiguous(attempt, err)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			freeSlot()
			var redirect *LibraryRedirectError
			if errors.As(err, &redirect) {
				// The redirect response arrived, and CheckRedirect refused
				// before the transport could send anything to its target.
				return nil, 0, nil, wrapAmbiguous(attempt+1, redirect)
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				if isMutatingMethod(method) && roundTrips.Load() > 0 {
					return nil, 0, nil, &AmbiguousWriteError{
						Method: method, Path: path, Attempts: attempt + 1,
						Err: fmt.Errorf("%s %s: %w", method, path, ctxErr),
					}
				}
				return nil, 0, nil, fmt.Errorf("%s %s: %w", method, path, ctxErr)
			}
			lastErr = fmt.Errorf("%s %s: %w", method, path, redactTransportError(err))
			// A failed dial (refused, DNS, unreachable, proxy) proves the write
			// never left the process only if no hop of this request ever
			// acquired a connection: after a followed redirect, or a
			// transport-internal retry on a reused connection, an earlier send
			// may have committed and lost its response. It stays a plain error
			// unless an earlier attempt of this same request was already
			// ambiguous.
			if isMutatingMethod(method) && isDialError(err) && !connUsed.Load() {
				return nil, 0, nil, wrapAmbiguous(attempt+1, lastErr)
			}
			if isMutatingMethod(method) {
				ambiguousFailures = append(ambiguousFailures, lastErr)
				return nil, 0, nil, wrapAmbiguous(attempt+1, nil)
			}
			if attempt == maxRetries || !transportErrorRetryable(err) {
				return nil, 0, nil, lastErr
			}
			wait := time.Duration(math.Pow(2, float64(attempt))) * retryBackoffBase()
			c.notef("transport error, retrying in %s (attempt %d/%d)\n", wait, attempt+1, maxRetries)
			if err := sleepWithContext(ctx, wait); err != nil {
				return nil, 0, nil, wrapAmbiguous(attempt+1, err)
			}
			continue
		}

		// The transport put this response's Backoff and 429 waits on the
		// shared gate when its headers arrived. A retry waits until the 429's
		// own deadline, not that delay again after the body read.
		var retryAt time.Time
		if resp.StatusCode == http.StatusTooManyRequests {
			retryAt = time.Now().Add(rateLimitWait(resp))
		}

		// cap API response bodies
		// before buffering them for cache/error handling.
		respBody, err := readAndClose(resp)
		freeSlot()
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				var netErr net.Error
				if errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &netErr) {
					err = &BodyReadError{Err: err}
				}
			}
			readErr := fmt.Errorf("reading response: %w", err)
			// The status line already arrived: a 4xx is the server's
			// definitive refusal, so an unreadable body does not make the
			// write possibly applied. 2xx and 5xx stay ambiguous.
			if isMutatingMethod(method) && resp.StatusCode >= 400 && resp.StatusCode < 500 {
				return nil, resp.StatusCode, resp.Header, wrapAmbiguous(attempt+1, &APIError{
					Method: method, Path: path, StatusCode: resp.StatusCode,
					Body: "(response body unreadable: " + err.Error() + ")",
				})
			}
			if isMutatingMethod(method) {
				return nil, 0, nil, &AmbiguousWriteError{Method: method, Path: path, Attempts: attempt + 1, Err: readErr}
			}
			return nil, 0, nil, readErr
		}
		if int64(len(respBody)) > maxZoteroResponseBytes {
			limitErr := fmt.Errorf("response exceeded %d bytes", maxZoteroResponseBytes)
			if isMutatingMethod(method) && resp.StatusCode >= 400 && resp.StatusCode < 500 {
				return nil, resp.StatusCode, resp.Header, wrapAmbiguous(attempt+1, &APIError{
					Method: method, Path: path, StatusCode: resp.StatusCode,
					Body: "(" + limitErr.Error() + ")",
				})
			}
			if isMutatingMethod(method) {
				return nil, 0, nil, &AmbiguousWriteError{Method: method, Path: path, Attempts: attempt + 1, Err: limitErr}
			}
			return nil, 0, nil, limitErr
		}
		respBody = sanitizeJSONResponse(respBody)

		// Only 2xx responses are successful. In particular, a caller's
		// ErrUseLastResponse must not turn a refused redirect into success.
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			// A success that carries a Backoff must not speed the limiter up.
			if !c.backoff.Active() {
				c.limiter.OnSuccess()
			}
			if method != http.MethodGet && !c.DryRun {
				mutationSucceeded = true
				if ierr := c.invalidateCache(path); ierr != nil {
					// The mutation applied. A failed cache invalidation must NOT
					// be returned as an error: callers check err before status and
					// would treat the successful write as failed, risking a retry
					// that duplicates a create. Warn once (de-silencing the stale-
					// cache risk) and return success.
					c.warnCacheInvalidation(method, path, ierr)
				}
			}
			respBody, header, err := c.completeKeyedItems(ctx, base, method, path, params, respBody, resp.Header)
			if err != nil {
				return nil, 0, nil, err
			}
			return json.RawMessage(respBody), resp.StatusCode, header, nil
		}

		apiErr := &APIError{
			Method:     method,
			Path:       path,
			StatusCode: resp.StatusCode,
			Body:       truncateBody(respBody),
		}
		if err := c.LocalWrite.translate(apiErr); err != nil {
			return nil, resp.StatusCode, resp.Header, wrapAmbiguous(attempt+1, err)
		}

		// Zotero answers an unknown tag name and a nonexistent collection's
		// child-collection list with an empty-bodied HTTP 500. That is a
		// permanent "not found", so it is not retried and is reported as 404.
		if method == http.MethodGet && resp.StatusCode == 500 && len(bytes.TrimSpace(respBody)) == 0 && zoteroEmpty500IsNotFound(path) {
			apiErr.StatusCode = 404
			apiErr.Body = "not found (Zotero answered an empty HTTP 500 for an object that does not exist)"
			return nil, 404, resp.Header, wrapAmbiguous(attempt+1, apiErr)
		}

		// Rate limited - adjust adaptive limiter and retry
		if rateLimitRetrySafe && resp.StatusCode == 429 && attempt < maxRetries {
			wait := time.Until(retryAt)
			if c.OnRateLimitRetry != nil {
				c.OnRateLimitRetry()
			}
			c.limiter.OnRateLimit()
			c.notef("rate limited, waiting %s (attempt %d/%d, rate adjusted to %.1f req/s)\n", wait, attempt+1, maxRetries, c.limiter.Rate())
			if err := sleepWithContext(ctx, wait); err != nil {
				return nil, 0, nil, wrapAmbiguous(attempt+1, err)
			}
			lastErr = apiErr
			continue
		}

		// Server error - retry with backoff. 501 Not Implemented is never transient
		// (e.g. writes against the read-only Zotero local API), so don't retry it.
		// avoid a pointless 3x backoff storm on local-API write rejections.
		if isRead && resp.StatusCode >= 500 && resp.StatusCode != 501 && attempt < maxRetries {
			lastErr = apiErr
			wait := time.Duration(math.Pow(2, float64(attempt))) * retryBackoffBase()
			// A server-supplied Retry-After (maintenance 503, for example) is
			// the server's own schedule; ours is only the fallback.
			if serverWait, synthetic := cliutil.RetryAfterOrFallback(resp); !synthetic {
				wait = serverWait
			}
			c.notef("server error %d, retrying in %s (attempt %d/%d)\n", resp.StatusCode, wait, attempt+1, maxRetries)
			if err := sleepWithContext(ctx, wait); err != nil {
				return nil, 0, nil, wrapAmbiguous(attempt+1, err)
			}
			continue
		}

		// Client error or retries exhausted - return the error.
		// A 5xx on a write may follow a commit (a gateway timing out after
		// Zotero applied it), and it does not pass through the retry branch
		// above that records one. Classify it here so callers reconcile against
		// the write plane or report an unknown outcome instead of reporting a
		// possibly committed write as definitely failed. 501 is
		// Zotero's definite "not implemented" rejection of a local-API write.
		if isMutatingMethod(method) && len(ambiguousFailures) == 0 &&
			resp.StatusCode >= 500 && resp.StatusCode != 501 {
			return nil, resp.StatusCode, resp.Header, &AmbiguousWriteError{
				Method: method, Path: path, Attempts: attempt + 1, Err: apiErr,
			}
		}
		// wrapAmbiguous returns apiErr unchanged when this request has no
		// ambiguous prior attempt, so one return covers both cases. Comparing
		// the two values instead would be an error identity test.
		return nil, resp.StatusCode, resp.Header, wrapAmbiguous(attempt+1, apiErr)
	}

	return nil, 0, nil, wrapAmbiguous(maxRetries+1, lastErr)
}

// isDialError reports whether err arose while connecting, before any request
// bytes could be sent.
func isDialError(err error) bool {
	var proxyErr *ProxyConnectError
	if errors.As(err, &proxyErr) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && (opErr.Op == "dial" || opErr.Op == "proxyconnect")
}

// acquireRequestSlot waits until a request may be sent: no Backoff or 429
// deadline is in force, one of the session's slots is free, and the rate
// limiter grants a token. The token is taken with the slot held, so slots
// that open together still dispatch at the configured rate, and the gate and
// the context are checked again once both are held: a canceled request never
// reaches dispatch. The returned func frees the slot.
func (c *Client) acquireRequestSlot(ctx context.Context) (func(), error) {
	for {
		c.backoff.WaitContext(ctx)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if c.inflight != nil {
			select {
			case c.inflight <- struct{}{}:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		c.limiter.WaitContext(ctx)
		if ctx.Err() == nil && !c.backoff.Active() {
			return c.releaseRequestSlot, nil
		}
		c.releaseRequestSlot()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
}

// releaseRequestSlot returns the slot acquireRequestSlot took.
func (c *Client) releaseRequestSlot() {
	if c.inflight != nil {
		<-c.inflight
	}
}

// publishServerWaits puts a response's Backoff and 429 waits on the session's
// shared gate.
func (c *Client) publishServerWaits(resp *http.Response) {
	if resp.StatusCode == http.StatusTooManyRequests {
		c.backoff.Extend(rateLimitWait(resp))
	}
	if d := cliutil.BackoffFromHeader(resp.Header); c.backoff.Extend(d) {
		c.notef("server asked clients to back off, pausing requests for %s\n", d)
	}
}

// rateLimitWait is how long a 429 asks the session to wait.
func rateLimitWait(resp *http.Response) time.Duration {
	wait, synthetic := cliutil.RetryAfterOrFallback(resp)
	// A server-supplied Retry-After is honoured exactly as sent. Only the
	// synthetic 5s fallback (missing, unparseable or non-positive header) is
	// ours to scale, so tests that hit it pay 5x the short base instead of
	// five real seconds. Production is unchanged: the default base is 1s, so
	// the fallback stays 5s.
	if synthetic {
		wait = 5 * retryBackoffBase()
	}
	return wait
}

// readAndClose reads a capped response body and closes it, even on a panic.
func readAndClose(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, maxZoteroResponseBytes+1))
}

// warnCacheInvalidation reports, once per client, that the response cache could
// not be invalidated around a mutation.
func (c *Client) warnCacheInvalidation(method, path string, err error) {
	c.cacheInvalidateWarnOnce.Do(func() {
		fmt.Fprintf(os.Stderr, "warning: cache invalidation around %s %s failed (%v); a later read may return stale data until the cache at %s is cleared\n", method, path, err, c.cacheDir)
	})
}

// notef writes a retry or back-off progress notice to stderr unless Quiet.
func (c *Client) notef(format string, args ...any) {
	if c.Quiet {
		return
	}
	fmt.Fprintf(os.Stderr, format, args...)
}

// transportErrorRetryable reports whether a failed dial or round trip is worth
// another attempt. A timeout is not: the per-attempt timeout is the operation's
// budget (--timeout), and a server that accepted the connection but never
// answered would otherwise hold every call for four times that budget. A
// refused connection is not either: nothing is listening, so a repeat cannot
// succeed and would only delay the mirror fallback of --data-source auto.
func transportErrorRetryable(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return false
	}
	var netErr net.Error
	return !errors.As(err, &netErr) || !netErr.Timeout()
}

// zoteroEmpty500IsNotFound reports whether path has one of the two shapes for
// which Zotero signals a missing object with an empty HTTP 500:
// .../tags/<name> and .../collections/<key>/collections.
func zoteroEmpty500IsNotFound(path string) bool {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	n := len(segs)
	if n >= 2 && segs[n-2] == "tags" && segs[n-1] != "" {
		return true
	}
	return n >= 3 && segs[n-3] == "collections" && segs[n-2] != "" && segs[n-1] == "collections"
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	// the owning request context is canceled by Ctrl-C or tests.
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func shouldSendZoteroAuth(u *url.URL) bool {
	if u == nil {
		return false
	}
	// Local Zotero HTTP does not need the Web API key; only the canonical HTTPS
	// Web API should receive it. The hostname goes through the same
	// canonicalisation as the base-URL sanitiser so a base one accepts the
	// other cannot reject (an accepted-but-unauthenticated base 403s).
	return u.Scheme == "https" && canonicalZoteroHostname(u.Hostname()) == "api.zotero.org"
}

// CheckBaseURL reports a base URL that New does not use. New falls back to the
// desktop's personal library to protect the API key; a command must refuse
// instead, or the rows of that library land in the mirror of the selected one.
// An empty base URL selects the default.
func CheckBaseURL(raw string) error {
	if raw == "" {
		return nil
	}
	if u, err := url.Parse(strings.TrimRight(raw, "/")); err == nil && trustedZoteroBaseURL(u) {
		return nil
	}
	return fmt.Errorf("the Zotero base URL %q is not usable: it must be https://api.zotero.org/users/<id> or /groups/<id>, or an http:// address of this machine; correct base_url or ZOTERO_BASE_URL", cliutil.RedactURL(raw))
}

func sanitizeClientBaseURL(raw string) string {
	base := strings.TrimRight(raw, "/")
	u, err := url.Parse(base)
	if err == nil && trustedZoteroBaseURL(u) {
		return base
	}
	// reject hostile base URL
	// overrides before any API traffic is routed to an attacker-controlled host.
	fmt.Fprintf(os.Stderr, "warning: ignoring untrusted Zotero base URL %q; using %s\n", cliutil.RedactURL(raw), defaultZoteroBaseURL)
	return defaultZoteroBaseURL
}

// isUntrustedSafeConfigHeader reports whether a user-configured header may
// still merge onto a request whose destination is not trusted for auth (the
// local loopback plane). The allowlist holds only non-secret Zotero protocol
// headers; every other configured header (Authorization, tokens, ...) is
// secret-bearing by default and stays off the wire there.
func isUntrustedSafeConfigHeader(name string) bool {
	switch strings.ToLower(name) {
	case "zotero-api-version",
		"zotero-write-token",
		"if-unmodified-since-version",
		"if-match",
		"if-none-match":
		return true
	}
	return false
}

// canonicalZoteroHostname lowercases the host and strips one trailing dot so
// the trust predicates agree on "api.zotero.org." — the single shared
// normalisation for both base-URL sanitising and per-request auth gating.
func canonicalZoteroHostname(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

func trustedZoteroBaseURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	host := canonicalZoteroHostname(u.Hostname())
	if u.Scheme == "https" && host == "api.zotero.org" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	if host == "localhost" {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.IsLoopback()
	}
	return false
}

// LibraryIdentity extracts a numeric library scope from a trusted Zotero URL.
// Decode segments separately so an escaped slash cannot create a scope.
func LibraryIdentity(u *url.URL) string {
	if !trustedZoteroBaseURL(u) {
		return ""
	}
	var identity, previous string
	scopedResource := false
	for rest := strings.Trim(u.EscapedPath(), "/"); rest != ""; {
		var segment string
		segment, rest, _ = strings.Cut(rest, "/")
		segment, err := url.PathUnescape(segment)
		if err != nil {
			return ""
		}
		if previous == "users" || previous == "groups" {
			digits := segment != ""
			for i := range len(segment) {
				if segment[i] < '0' || segment[i] > '9' {
					digits = false
					break
				}
			}
			if digits {
				next, _, _ := strings.Cut(rest, "/")
				next, err := url.PathUnescape(next)
				if err != nil {
					return ""
				}
				switch next {
				case "items", "publications", "collections", "searches", "tags", "deleted", "settings", "fulltext", "groups", "keys":
					scopedResource = true
				case "":
					// Accept a library base, but a slash-delimited suffix
					// inside an already scoped resource is not another base.
					if scopedResource {
						return identity
					}
				default:
					previous = segment
					continue
				}
				if id := strings.TrimLeft(segment, "0"); id != "" {
					identity = previous + "/" + id
				} else {
					identity = ""
				}
			}
		}
		previous = segment
	}
	return identity
}

// LibraryRedirectError reports a redirect that crossed a library boundary.
type LibraryRedirectError struct {
	From string
	To   string
}

func (e *LibraryRedirectError) Error() string {
	return fmt.Sprintf("refusing redirect that changes the Zotero library from %q to %q", e.From, e.To)
}

// isMutatingMethod reports whether method changes server state. GET and HEAD
// are the only safe verbs in play here; every other verb (POST, PUT, PATCH,
// DELETE, ...) mutates and must be routed to the write base URL and, under
// --dry-run, short-circuited instead of dispatched. Single source of truth
// for that classification — baseURLFor's write routing and doRequest's
// dry-run gate both defer to it instead of keeping their own lists in sync.
func isMutatingMethod(method string) bool {
	return method != http.MethodGet && method != http.MethodHead
}

// baseURLFor returns the base URL for a request: writes (non-GET) route to the
// resolved WriteBaseURL when hybrid routing is configured; reads use BaseURL. The
// write base is resolved lazily on first use. Resolution failures never fall
// back to sending mutations to the read plane.
func (c *Client) baseURLFor(ctx context.Context, method string) (string, error) {
	if !isMutatingMethod(method) {
		return c.BaseURL, nil
	}
	c.resolveWriteRoute(ctx)
	c.writeRouteMu.RLock()
	writeBase, routeErr := c.WriteBaseURL, c.writeRouteErr
	pending := c.ResolveWriteBase != nil
	c.writeRouteMu.RUnlock()
	if writeBase != "" {
		return writeBase, nil
	}
	if routeErr != nil {
		return "", fmt.Errorf("could not resolve Zotero Web API write route: %w", routeErr)
	}
	if pending {
		return "", errors.New("could not resolve Zotero Web API write route; refusing to mutate the local read plane")
	}
	return c.BaseURL, nil
}

// resolveWriteRoute runs the CLI-provided write-base resolver until it succeeds.
// On success it sets WriteBaseURL and prints a one-time notice; on failure it
// leaves WriteBaseURL empty so a later write retries resolution instead of
// dispatching a mutation to the read plane.
func (c *Client) resolveWriteRoute(ctx context.Context) {
	if c.ResolveWriteBase == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Fast path: already resolved.
	c.writeRouteMu.RLock()
	resolved := c.WriteBaseURL != ""
	c.writeRouteMu.RUnlock()
	if resolved {
		return
	}
	// Slow path: serialize resolution under the write lock. Unlike sync.Once,
	// a transient failure (network timeout, empty result) does not consume the
	// one-and-only attempt — only a successful, non-empty result is recorded,
	// so the next write retries. Reads never reach here (baseURLFor short-
	// circuits GET/HEAD), so holding the lock during the resolver only
	// serializes concurrent writes, which is the intended behavior.
	c.writeRouteMu.Lock()
	defer c.writeRouteMu.Unlock()
	if c.WriteBaseURL != "" {
		return
	}
	base, err := c.ResolveWriteBase(ctx)
	if err != nil {
		c.writeRouteErr = err
		c.writeRouteWarnOnce.Do(func() {
			fmt.Fprintf(os.Stderr, "warning: could not resolve Zotero Web API write route: %v\n", err)
		})
		return
	}
	if base == "" {
		return
	}
	c.WriteBaseURL = base
	c.writeRouteErr = nil
	fmt.Fprintf(os.Stderr, "→ writing via Zotero Web API: %s (reads stay local)\n", base)
}

// do executes an HTTP request and discards response headers, wrapping doRequest
// for the many callers that do not need them.
func (c *Client) do(ctx context.Context, method, path string, params map[string]string, body any, headerOverrides map[string]string) (json.RawMessage, int, error) {
	// Verify-mode transport gate: under ZOTIO_VERIFY=1 (without the
	// ZOTIO_VERIFY_LIVE_HTTP=1 opt-in), a mutating verb returns a synthetic
	// envelope and never dials, mints auth, or touches the cache.
	if isMutatingVerb(method) && cliutil.IsVerifyEnv() && !cliutil.IsVerifyLiveHTTPEnv() {
		return verifyShortCircuitEnvelope(method, path), http.StatusOK, nil
	}
	respBody, status, _, err := c.doRequest(ctx, method, path, params, body, headerOverrides)
	return respBody, status, err
}

// isMutatingVerb reports whether the HTTP method writes server state. Used by
// do()'s verify-mode short-circuit to gate dial-out. Deliberately a fixed
// positive list of the four write verbs Zotero's API actually uses (not the
// negative "anything but GET/HEAD" test in isMutatingMethod): verify mode
// short-circuits ONLY known writes, so an unrecognized/custom verb dials
// through instead of being silently swallowed by a generic catch-all.
func isMutatingVerb(method string) bool {
	switch method {
	case "DELETE", "POST", "PUT", "PATCH":
		return true
	}
	return false
}

// verifyShortCircuitEnvelope returns the synthetic JSON body that stands in
// for a real mutating response when do() short-circuits in verify mode. The
// __pp_verify_synthetic__ sentinel is namespace-reserved so consumers can key
// on one obvious field.
func verifyShortCircuitEnvelope(method, path string) json.RawMessage {
	body, _ := json.Marshal(map[string]any{
		"__pp_verify_synthetic__": true,
		"status":                  "noop",
		"reason":                  "verify_short_circuit",
		"method":                  method,
		"path":                    path,
	})
	return json.RawMessage(body)
}

// GetWithVersion performs a GET and returns the body plus the Zotero
// Last-Modified-Version response header parsed as an int (0 when absent or
// unparseable). Version-based incremental sync needs the response header that
// the cached Get/do path discards. Bypasses the read cache so the caller always
// observes a live value, which is also why callers needing a live read with no
// interest in the version use this and discard it. Live header-reading helpers
// use the same cancellable base context as the public Get wrapper.
//
// The int is a Zotero OBJECT VERSION, not an HTTP status code, even though the
// mutating verbs return the same (body, int, error) shape with a status in that
// position. A caller that confuses the two compiles cleanly.
func (c *Client) GetWithVersion(path string, params map[string]string) (json.RawMessage, int, error) {
	return c.GetWithVersionContext(c.baseCtx(), path, params)
}

// GetWithVersionContext is GetWithVersion honoring a caller-provided context, so
// callers fanning out under a cancellable context (sync workers, FanoutRun)
// abort in-flight requests promptly on cancellation instead of only on process
// SIGINT. A nil ctx falls back to the client base context.
func (c *Client) GetWithVersionContext(ctx context.Context, path string, params map[string]string) (json.RawMessage, int, error) {
	if ctx == nil {
		ctx = c.baseCtx()
	}
	respBody, _, hdr, err := c.doRequest(ctx, "GET", path, params, nil, nil)
	if err != nil {
		return nil, 0, err
	}
	return respBody, parseLastModifiedVersion(hdr), nil
}

// GetFromWriteBaseWithVersion reads path from the plane writes go to, returning
// the body and that plane's object version.
//
// Reads normally stay on BaseURL, but a key-based Zotero write cannot use the
// read plane's version: Zotero requires an If-Unmodified-Since-Version
// precondition, version numbers are per-plane, and the local API reports an
// empty version (and empty Last-Modified-Version header) for items it has never
// pushed upstream. Both coerce to 0, i.e. no precondition, which Zotero rejects.
// The only source of the write plane's version is the write plane.
//
// It fails rather than falling back to the read plane when the write route
// cannot be resolved: a precondition read from the wrong plane is worse than a
// failed write, because the version spaces are unrelated and Zotero would either
// reject the PATCH with an opaque 412 or guard it against a meaningless number.
// GetFromWriteBaseWithVersion reads path from the write plane using the client's
// own SIGINT/SIGTERM-cancellable context. Callers holding a request-scoped
// context should use GetFromWriteBaseWithVersionContext.
func (c *Client) GetFromWriteBaseWithVersion(path string, params map[string]string) (json.RawMessage, int, error) {
	return c.GetFromWriteBaseWithVersionContext(c.baseCtx(), path, params)
}

func (c *Client) GetFromWriteBaseWithVersionContext(ctx context.Context, path string, params map[string]string) (json.RawMessage, int, error) {
	body, version, _, err := c.getFromWriteBaseWithVersionAndHeader(ctx, path, params, "")
	return body, version, err
}

// GetFromWriteBaseWithVersionAndHeader also returns one response header.
func (c *Client) GetFromWriteBaseWithVersionAndHeader(path string, params map[string]string, header string) (json.RawMessage, int, string, error) {
	return c.getFromWriteBaseWithVersionAndHeader(c.baseCtx(), path, params, header)
}

func (c *Client) getFromWriteBaseWithVersionAndHeader(ctx context.Context, path string, params map[string]string, header string) (json.RawMessage, int, string, error) {
	if ctx == nil {
		ctx = c.baseCtx()
	}
	if c.Refusal != nil {
		return nil, 0, "", c.Refusal
	}
	base, err := c.writeBaseForRead(ctx)
	if err != nil {
		return nil, 0, "", err
	}
	respBody, _, hdr, err := c.doRequestOnBase(ctx, base, "GET", path, params, nil, nil)
	if err != nil {
		return nil, 0, "", err
	}
	version := parseLastModifiedVersion(hdr)
	if version == 0 {
		// Zotero also carries the version as an object property; prefer the
		// header but do not give up the precondition when only the body has it.
		version = objectVersion(respBody)
	}
	return respBody, version, hdr.Get(header), nil
}

// writeBaseForRead resolves the base a version-bearing read must use, or errors.
// An empty return means BaseURL is already the write plane — either there is no
// hybrid routing, or the CLI's eager resolution already flattened the resolved
// write base into BaseURL and cleared the resolver.
func (c *Client) writeBaseForRead(ctx context.Context) (string, error) {
	c.writeRouteMu.RLock()
	base, pending := c.WriteBaseURL, c.ResolveWriteBase != nil
	c.writeRouteMu.RUnlock()
	if base != "" {
		return base, nil
	}
	if !pending {
		return "", nil
	}
	// Hybrid routing is configured but unresolved. Resolve it now; a failure
	// here must not degrade into reading the local plane.
	c.resolveWriteRoute(ctx)
	c.writeRouteMu.RLock()
	base = c.WriteBaseURL
	routeErr := c.writeRouteErr
	c.writeRouteMu.RUnlock()
	if base == "" {
		if routeErr != nil {
			return "", fmt.Errorf("could not resolve Zotero Web API write base: %w", routeErr)
		}
		return "", errors.New("could not resolve the Zotero Web API write base; refusing to take a write precondition from the local read plane")
	}
	return base, nil
}

// objectVersion reads the "version" property from a Zotero object response.
// Tolerates the empty string the local API returns for never-pushed objects.
func objectVersion(body json.RawMessage) int {
	var object struct {
		Version json.Number `json:"version"`
	}
	if err := json.Unmarshal(body, &object); err != nil {
		return 0
	}
	version, err := object.Version.Int64()
	if err != nil {
		return 0
	}
	return int(version)
}

// GetWithHeader performs a GET and returns the body plus the trimmed value of the
// named response header (empty when absent). exposes arbitrary response
// headers (e.g. Zotero-Schema-Version) that the cached Get path discards; bypasses
// the read cache like GetWithVersion so the caller observes a live value.
func (c *Client) GetWithHeader(path string, params map[string]string, header string) (json.RawMessage, string, error) {
	return c.GetWithHeaderContext(c.baseCtx(), path, params, header)
}

// GetWithHeaderContext is GetWithHeader honoring a caller-provided context.
// A nil ctx falls back to the client base context.
func (c *Client) GetWithHeaderContext(ctx context.Context, path string, params map[string]string, header string) (json.RawMessage, string, error) {
	body, hdr, err := c.GetWithResponseHeadersContext(ctx, path, params)
	return body, strings.TrimSpace(hdr.Get(header)), err
}

// GetWithResponseHeadersContext returns the body and headers from one uncached GET.
func (c *Client) GetWithResponseHeadersContext(ctx context.Context, path string, params map[string]string) (json.RawMessage, http.Header, error) {
	if ctx == nil {
		ctx = c.baseCtx()
	}
	respBody, _, hdr, err := c.doRequest(ctx, "GET", path, params, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	return respBody, hdr, nil
}

// parseLastModifiedVersion extracts the Zotero Last-Modified-Version header as
// an int, returning 0 when missing or unparseable.
func parseLastModifiedVersion(h http.Header) int {
	if h == nil {
		return 0
	}
	v, err := strconv.Atoi(strings.TrimSpace(h.Get("Last-Modified-Version")))
	if err != nil {
		return 0
	}
	return v
}

// dryRun prints the outgoing request exactly as the live path would send it,
// using the auth material already resolved in `do()`. Never triggers a network
// call — the caller is responsible for passing cached auth material only.
func (c *Client) dryRun(method, targetURL, path string, params map[string]string, body []byte, headerOverrides map[string]string, authHeader string) (json.RawMessage, int, error) {
	fmt.Fprintf(os.Stderr, "%s %s\n", method, cliutil.RedactURL(targetURL))
	queryPrinted := false
	if params != nil {
		keys := make([]string, 0, len(params))
		for k := range params {
			if params[k] != "" {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			sep := "?"
			if queryPrinted {
				sep = "&"
			}
			fmt.Fprintf(os.Stderr, "  %s%s=%s\n", sep, k, params[k])
			queryPrinted = true
		}
	}
	if body != nil {
		var pretty json.RawMessage
		if json.Unmarshal(body, &pretty) == nil {
			enc := json.NewEncoder(os.Stderr)
			enc.SetIndent("  ", "  ")
			fmt.Fprintf(os.Stderr, "  Body:\n")
			_ = enc.Encode(pretty)
		}
	}
	if authHeader != "" {
		fmt.Fprintf(os.Stderr, "  %s: %s\n", "Zotero-API-Key", maskToken(authHeader))
	}
	fmt.Fprintf(os.Stderr, "\n(dry run - no request sent)\n")
	return json.RawMessage(`{"dry_run": true}`), 0, nil
}

func (c *Client) authHeader() (string, error) {
	if c.Config == nil {
		return "", nil
	}
	if c.Config.AccessToken != "" && !c.Config.TokenExpiry.IsZero() && time.Now().After(c.Config.TokenExpiry) && c.Config.RefreshToken != "" {
		// zotio authenticates with an API key (Zotero-API-Key header), not OAuth2.
		// There is no OAuth refresh endpoint to call here, so fail loudly instead of
		// silently letting a stale token cause an unexplained 401.
		return "", fmt.Errorf("token refresh is not supported: zotio uses API-key auth (set ZOTERO_API_KEY)")
	}
	return c.Config.AuthHeader(), nil
}

// sanitizeJSONResponse strips known JSONP/XSSI prefixes and UTF-8 BOM from
// response bodies so that downstream JSON parsing succeeds. For clean JSON
// responses these checks are no-ops.
func sanitizeJSONResponse(body []byte) []byte {
	// UTF-8 BOM
	body = bytes.TrimPrefix(body, []byte("\xEF\xBB\xBF"))

	// JSONP/XSSI prefixes, ordered longest-first where prefixes overlap
	prefixes := [][]byte{
		[]byte(")]}'\n"),
		[]byte(")]}'"),
		[]byte("{}&&"),
		[]byte("for(;;);"),
		[]byte("while(1);"),
	}
	for _, p := range prefixes {
		if bytes.HasPrefix(body, p) {
			body = bytes.TrimPrefix(body, p)
			body = bytes.TrimLeft(body, " \t\r\n")
			break
		}
	}
	return body
}

// maskToken redacts a token for safe display, revealing the last 4 characters
// only when the token is long enough that those 4 chars are a small fraction.
// Short tokens (<12) are fully masked so the visible suffix cannot expose most
// of the secret.
func maskToken(token string) string {
	if token == "" {
		return ""
	}
	if len(token) < 12 {
		return "****"
	}
	return "****" + token[len(token)-4:]
}

func truncateBody(b []byte) string {
	const maxBytes = 4096
	if len(b) <= maxBytes {
		return string(b)
	}
	return strings.ToValidUTF8(string(b[:maxBytes]), "") + "..."
}
