package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zotio/internal/cache"
)

func TestPublicDialContextRejectsPrivateIPBeforeDial(t *testing.T) {
	conn, err := publicDialContext(context.Background(), "tcp", "10.0.0.1:443")
	if err == nil {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatal("publicDialContext accepted private IP dial target, want rejection")
	}
	if conn != nil {
		_ = conn.Close()
		t.Fatal("publicDialContext returned a connection for a private IP dial target")
	}
	if !strings.Contains(err.Error(), "local or private") {
		t.Fatalf("publicDialContext private target error = %v, want local/private rejection", err)
	}
}

func TestIPv4MappedIPv6LiteralClassification(t *testing.T) {
	tests := []struct {
		name    string
		host    string
		private bool
	}{
		{name: "mapped loopback", host: "::ffff:127.0.0.1", private: true},
		{name: "mapped ten slash eight", host: "::ffff:10.23.45.67", private: true},
		{name: "mapped one seventy two private", host: "::ffff:172.16.0.1", private: true},
		{name: "mapped one ninety two private", host: "::ffff:192.168.1.1", private: true},
		{name: "mapped metadata link local", host: "::ffff:169.254.169.254", private: true},
		{name: "cgnat lower bound", host: "100.64.0.1", private: true},
		{name: "cgnat upper bound", host: "100.127.255.254", private: true},
		{name: "mapped cgnat", host: "::ffff:100.100.100.100", private: true},
		{name: "just below cgnat", host: "100.63.255.254", private: false},
		{name: "just above cgnat", host: "100.128.0.1", private: false},
		{name: "mapped public IPv4", host: "::ffff:8.8.8.8", private: false},
		{name: "ordinary public IPv4", host: "8.8.4.4", private: false},
		{name: "ordinary public IPv6", host: "2001:4860:4860::8888", private: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := outboundHostIsPrivate(tt.host); got != tt.private {
				t.Fatalf("outboundHostIsPrivate(%q) = %v, want %v", tt.host, got, tt.private)
			}
		})
	}
}

func TestMappedPrivateIPv6LiteralsRejectedByValidationAndDialResolution(t *testing.T) {
	privateHosts := []string{
		"::ffff:127.0.0.1",
		"::ffff:10.23.45.67",
		"::ffff:172.16.0.1",
		"::ffff:192.168.1.1",
		"::ffff:169.254.169.254",
		"::ffff:100.64.0.1",
	}

	for _, host := range privateHosts {
		t.Run(host, func(t *testing.T) {
			if err := validateExternalHTTPURL("https://["+host+"]/resource", false); err == nil {
				t.Fatalf("validateExternalHTTPURL accepted mapped private literal %q", host)
			} else if !strings.Contains(err.Error(), "local or private") {
				t.Fatalf("validateExternalHTTPURL error = %v, want local/private rejection", err)
			}

			conn, err := publicDialContext(context.Background(), "tcp", net.JoinHostPort(host, "443"))
			if conn != nil {
				_ = conn.Close()
				t.Fatalf("publicDialContext returned a connection for mapped private literal %q", host)
			}
			if err == nil {
				t.Fatalf("publicDialContext accepted mapped private literal %q", host)
			}
			if !strings.Contains(err.Error(), "local or private") {
				t.Fatalf("publicDialContext error = %v, want local/private rejection", err)
			}
		})
	}
}

func TestPublicLiteralResolutionUnmapsIPv4MappedIPv6(t *testing.T) {
	tests := []struct {
		name string
		host string
		want string
	}{
		{name: "mapped public IPv4", host: "::ffff:8.8.8.8", want: "8.8.8.8"},
		{name: "ordinary public IPv4", host: "8.8.4.4", want: "8.8.4.4"},
		{name: "ordinary public IPv6", host: "2001:4860:4860::8888", want: "2001:4860:4860::8888"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			urlHost := tt.host
			if strings.Contains(urlHost, ":") {
				urlHost = "[" + urlHost + "]"
			}
			if err := validateExternalHTTPURL("https://"+urlHost+"/resource", false); err != nil {
				t.Fatalf("validateExternalHTTPURL(%q): %v", tt.host, err)
			}
			ips, err := publicOutboundIPs(context.Background(), tt.host)
			if err != nil {
				t.Fatalf("publicOutboundIPs(%q): %v", tt.host, err)
			}
			if len(ips) != 1 || ips[0] != tt.want {
				t.Fatalf("publicOutboundIPs(%q) = %v, want [%s]", tt.host, ips, tt.want)
			}
		})
	}
}

func TestValidateExternalHTTPURLAllowsNonResolvingStoredLink(t *testing.T) {
	oldResolver := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return nil, errors.New("dns disabled in test")
		},
	}
	t.Cleanup(func() { net.DefaultResolver = oldResolver })

	if err := validateExternalHTTPURL("https://does-not-resolve.example.invalid/resource", false); err != nil {
		t.Fatalf("validateExternalHTTPURL rejected non-resolving stored link: %v", err)
	}
}

func TestExternalFetchHTTPClientPreservesCustomDefaultTransport(t *testing.T) {
	custom := &externalHTTPRoundTripper{
		roundTrip: func(req *http.Request) (*http.Response, error) {
			return externalHTTPTestResponse(req, http.StatusOK, "", "ok"), nil
		},
	}
	oldDefaultClient := http.DefaultClient
	oldDefaultTransport := http.DefaultTransport
	http.DefaultClient = &http.Client{}
	http.DefaultTransport = custom
	t.Cleanup(func() {
		http.DefaultClient = oldDefaultClient
		http.DefaultTransport = oldDefaultTransport
	})

	client := externalFetchHTTPClient(nil, false)
	effectiveTransport := client.Transport
	if effectiveTransport == nil {
		effectiveTransport = http.DefaultTransport
	}
	if effectiveTransport != custom {
		t.Fatalf("effective transport = %T, want injected default transport", effectiveTransport)
	}
	resp, err := client.Get("https://8.8.8.8/resource")
	if err != nil {
		t.Fatalf("GET with injected default transport: %v", err)
	}
	_ = resp.Body.Close()
}

func TestExternalFetchHTTPClientPreservesExplicitCustomTransport(t *testing.T) {
	custom := &externalHTTPRoundTripper{
		roundTrip: func(req *http.Request) (*http.Response, error) {
			return externalHTTPTestResponse(req, http.StatusOK, "", "ok"), nil
		},
	}

	client := externalFetchHTTPClient(&http.Client{Transport: custom}, false)
	if client.Transport != custom {
		t.Fatalf("transport = %T, want explicit custom transport", client.Transport)
	}
	resp, err := client.Get("https://8.8.8.8/resource")
	if err != nil {
		t.Fatalf("GET with explicit custom transport: %v", err)
	}
	_ = resp.Body.Close()
}

func TestExternalFetchHTTPClientInstallsProductionDialGuard(t *testing.T) {
	oldDefaultTransport := http.DefaultTransport
	http.DefaultTransport = &http.Transport{Proxy: http.ProxyFromEnvironment}
	t.Cleanup(func() { http.DefaultTransport = oldDefaultTransport })

	client := externalFetchHTTPClient(&http.Client{}, false)
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T, want *http.Transport", client.Transport)
	}
	if transport == http.DefaultTransport {
		t.Fatal("transport was not cloned")
	}
	if transport.Proxy != nil {
		t.Fatal("transport proxy is enabled, want disabled")
	}
	if transport.DialContext == nil {
		t.Fatal("transport dial guard is nil")
	}
	if got, want := reflect.ValueOf(transport.DialContext).Pointer(), reflect.ValueOf(publicDialContext).Pointer(); got != want {
		t.Fatal("transport dial guard is not publicDialContext")
	}
}

func TestExternalFetchHTTPClientReusesGuardedTransport(t *testing.T) {
	baseTransport := &http.Transport{}
	baseClient := &http.Client{Transport: baseTransport}

	first := externalFetchHTTPClient(baseClient, false)
	second := externalFetchHTTPClient(baseClient, false)
	if first.Transport == baseTransport {
		t.Fatal("external fetch client mutated the base transport")
	}
	if first.Transport != second.Transport {
		t.Fatal("external fetch clients did not reuse their guarded transport")
	}
}

func TestExternalHTTPClientDoesNotMutateDefaultClient(t *testing.T) {
	oldDefaultClient := http.DefaultClient
	sentinel := &http.Client{}
	http.DefaultClient = sentinel
	t.Cleanup(func() { http.DefaultClient = oldDefaultClient })

	client := externalHTTPClient(nil, false)
	if client == sentinel {
		t.Fatal("externalHTTPClient returned http.DefaultClient itself, want a private client")
	}
	if sentinel.CheckRedirect != nil {
		t.Fatal("externalHTTPClient installed its redirect gate on http.DefaultClient")
	}
	if client.CheckRedirect == nil {
		t.Fatal("externalHTTPClient did not install a redirect gate on the returned client")
	}
}

func TestDeliverWebhookRejectsPrivateLiteralTarget(t *testing.T) {
	err := deliverWebhook(context.Background(), "http://127.0.0.1:1/hook", []byte(`{"ok":true}`), false)
	if err == nil {
		t.Fatal("deliverWebhook accepted loopback target, want rejection")
	}
	if !strings.Contains(err.Error(), "local or private") {
		t.Fatalf("deliverWebhook loopback error = %v, want local/private rejection", err)
	}
}

// stubRebindingResolver makes every hostname resolve to a public address on
// the first lookup (URL validation) and to loopback afterwards (dial time),
// so the real publicOutboundIPs filter must catch the rebinding. It returns
// the lookup counter and a listener port that counts accepted connections.
func stubRebindingResolver(t *testing.T) (calls *atomic.Int64, port string, accepted *atomic.Int64) {
	t.Helper()
	oldAllow := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(false)
	calls, accepted = &atomic.Int64{}, &atomic.Int64{}
	oldResolve := publicOutboundResolve
	publicOutboundResolve = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		if calls.Add(1) == 1 {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		}
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		publicOutboundResolve = oldResolve
		allowPrivateOutboundForTests.Store(oldAllow)
	})
	_, port, _ = net.SplitHostPort(ln.Addr().String())
	return calls, port, accepted
}

func assertRebindingRefused(t *testing.T, name string, err error, calls, accepted *atomic.Int64) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s accepted host that rebound to loopback, want rejection", name)
	}
	if calls.Load() < 2 {
		t.Fatalf("resolver calls = %d, want validation plus dial-time lookup", calls.Load())
	}
	if !strings.Contains(err.Error(), "local or private") {
		t.Fatalf("%s rebinding error = %v, want local/private rejection", name, err)
	}
	if n := accepted.Load(); n != 0 {
		t.Fatalf("%s opened %d connection(s) to the rebound loopback address", name, n)
	}
}

func TestDeliverWebhookRevalidatesHostAtDialTime(t *testing.T) {
	calls, port, accepted := stubRebindingResolver(t)
	err := deliverWebhook(context.Background(), "http://rebind.example.test:"+port+"/hook", []byte(`{"ok":true}`), false)
	assertRebindingRefused(t, "deliverWebhook", err, calls, accepted)
}

func TestPostFeedbackRevalidatesHostAtDialTime(t *testing.T) {
	calls, port, accepted := stubRebindingResolver(t)
	err := postFeedback(t.Context(), "https://feedback-rebind.example.test:"+port+"/hook", FeedbackEntry{Text: "hello"})
	assertRebindingRefused(t, "postFeedback", err, calls, accepted)
}

func TestDeliverWebhookHonorsContextCancellation(t *testing.T) {
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- deliverWebhook(ctx, srv.URL, []byte(`{"ok":true}`), false)
	}()

	select {
	case <-started:
	case err := <-errCh:
		t.Fatalf("deliverWebhook returned before cancellation: %v", err)
	case <-time.After(time.Second):
		t.Fatal("deliverWebhook did not start POST")
	}

	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("deliverWebhook succeeded after context cancellation, want error")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("deliverWebhook cancellation error = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("deliverWebhook did not abort promptly after context cancellation")
	}
}

func TestSameOriginExternalFetchHTTPClientAllowsSameOriginRedirect(t *testing.T) {
	var paths []string
	transport := externalHTTPRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		paths = append(paths, req.URL.RequestURI())
		switch req.URL.Path {
		case "/start":
			return externalHTTPTestResponse(req, http.StatusFound, "https://8.8.8.8:443/next?value=1", ""), nil
		case "/next":
			return externalHTTPTestResponse(req, http.StatusOK, "", "ok"), nil
		default:
			return nil, fmt.Errorf("unexpected path %q", req.URL.Path)
		}
	})

	resp, err := sameOriginExternalFetchHTTPClient(&http.Client{Transport: transport}, false).Get("https://8.8.8.8/start")
	if err != nil {
		t.Fatalf("same-origin redirect: %v", err)
	}
	defer resp.Body.Close()
	if got, want := strings.Join(paths, ","), "/start,/next?value=1"; got != want {
		t.Fatalf("requested paths = %q, want %q", got, want)
	}
}

func TestSameOriginExternalFetchHTTPClientRejectsOriginChangesBeforeTarget(t *testing.T) {
	tests := []struct {
		name     string
		location string
	}{
		{name: "scheme", location: "http://8.8.8.8/target"},
		{name: "host", location: "https://1.1.1.1/target"},
		{name: "port", location: "https://8.8.8.8:444/target"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			targetHits := 0
			transport := externalHTTPRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/start" {
					targetHits++
				}
				return externalHTTPTestResponse(req, http.StatusFound, tt.location, ""), nil
			})

			resp, err := sameOriginExternalFetchHTTPClient(&http.Client{Transport: transport}, false).Get("https://8.8.8.8/start")
			if resp != nil {
				defer resp.Body.Close()
			}
			if err == nil {
				t.Fatalf("redirect to %q succeeded, want cross-origin rejection", tt.location)
			}
			if targetHits != 0 {
				t.Fatalf("redirect target hits = %d, want 0", targetHits)
			}
			if !strings.Contains(err.Error(), "cross-origin") {
				t.Fatalf("redirect error = %v, want cross-origin rejection", err)
			}
		})
	}
}

func TestSameOriginExternalFetchHTTPClientRejectsLoopbackRedirectBeforeTarget(t *testing.T) {
	targetHits := 0
	transport := externalHTTPRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == "127.0.0.1" {
			targetHits++
		}
		return externalHTTPTestResponse(req, http.StatusFound, "http://127.0.0.1/target", ""), nil
	})

	resp, err := sameOriginExternalFetchHTTPClient(&http.Client{Transport: transport}, false).Get("http://8.8.8.8/start")
	if resp != nil {
		defer resp.Body.Close()
	}
	if err == nil {
		t.Fatal("redirect to loopback succeeded, want rejection")
	}
	if targetHits != 0 {
		t.Fatalf("loopback target hits = %d, want 0", targetHits)
	}
	if !strings.Contains(err.Error(), "local or private") {
		t.Fatalf("redirect error = %v, want local/private rejection", err)
	}
}

func TestSameOriginExternalFetchHTTPClientCapsRedirectLoop(t *testing.T) {
	requests := 0
	transport := externalHTTPRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		return externalHTTPTestResponse(req, http.StatusFound, "/loop", ""), nil
	})

	resp, err := sameOriginExternalFetchHTTPClient(&http.Client{Transport: transport}, false).Get("http://8.8.8.8/loop")
	if resp != nil {
		defer resp.Body.Close()
	}
	if err == nil {
		t.Fatal("redirect loop succeeded, want rejection")
	}
	if requests != 10 {
		t.Fatalf("requests before redirect rejection = %d, want 10", requests)
	}
	if !strings.Contains(err.Error(), "10 redirects") {
		t.Fatalf("redirect loop error = %v, want redirect cap", err)
	}
}

func TestGetCappedProviderJSONDecodesAndCachesWithCustomTransport(t *testing.T) {
	requests := 0
	transport := externalHTTPRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		return externalHTTPTestResponse(req, http.StatusOK, "", `{"value":"fresh"}`), nil
	})
	pc := &providerJSONCache{store: cache.New(t.TempDir(), time.Hour)}
	type providerResponse struct {
		Value string `json:"value"`
	}

	var first providerResponse
	if err := getCappedProviderJSON(context.Background(), &http.Client{Transport: transport}, providerCrossRef, "https://8.8.8.8/provider", pc, &first); err != nil {
		t.Fatalf("first provider fetch: %v", err)
	}
	if first.Value != "fresh" {
		t.Fatalf("first decoded value = %q, want fresh", first.Value)
	}

	var second providerResponse
	if err := getCappedProviderJSON(context.Background(), &http.Client{Transport: transport}, providerCrossRef, "https://8.8.8.8/provider", pc, &second); err != nil {
		t.Fatalf("cached provider fetch: %v", err)
	}
	if second.Value != "fresh" {
		t.Fatalf("cached decoded value = %q, want fresh", second.Value)
	}
	if requests != 1 {
		t.Fatalf("provider transport requests = %d, want 1 after cache hit", requests)
	}
}

func TestProviderCacheRejectsRelativeUserCacheDir(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", "rel")
	t.Setenv("XDG_CACHE_HOME", "")
	dir, err := os.UserCacheDir()
	if err != nil {
		t.Fatalf("UserCacheDir: %v", err)
	}
	if filepath.IsAbs(dir) {
		t.Skipf("UserCacheDir resolved to an absolute path on this platform: %q", dir)
	}

	const seededURL = "https://8.8.8.8/seeded"
	const freshURL = "https://8.8.8.8/fresh"
	planted := cache.New(filepath.Join(dir, "zotio", "providers"), providerCacheTTL)
	if err := planted.Set(providerCrossRef+"|"+seededURL, []byte(`{"value":"planted"}`)); err != nil {
		t.Fatalf("plant provider cache entry: %v", err)
	}

	requests := 0
	transport := externalHTTPRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		return externalHTTPTestResponse(req, http.StatusOK, "", `{"value":"from provider"}`), nil
	})
	pc := newProviderJSONCache(false)
	for _, rawURL := range []string{seededURL, freshURL} {
		var got struct {
			Value string `json:"value"`
		}
		if err := getCappedProviderJSON(context.Background(), &http.Client{Transport: transport}, providerCrossRef, rawURL, pc, &got); err != nil {
			t.Fatalf("fetch %s: %v", rawURL, err)
		}
		if got.Value != "from provider" {
			t.Fatalf("fetch %s returned %q, want provider response", rawURL, got.Value)
		}
	}
	if requests != 2 {
		t.Fatalf("provider requests = %d, want both requests to reach the provider", requests)
	}
	if _, ok := planted.Get(providerCrossRef + "|" + freshURL); ok {
		t.Fatal("provider response was written under the working directory")
	}
	seeded, ok := planted.Get(providerCrossRef + "|" + seededURL)
	if !ok || string(seeded) != `{"value":"planted"}` {
		t.Fatalf("planted entry = %s, present %v; want it untouched", seeded, ok)
	}
}

type externalHTTPRoundTripper struct {
	roundTrip func(*http.Request) (*http.Response, error)
}

func (t *externalHTTPRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.roundTrip(req)
}

type externalHTTPRoundTripFunc func(*http.Request) (*http.Response, error)

func (f externalHTTPRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func externalHTTPTestResponse(req *http.Request, status int, location, body string) *http.Response {
	header := make(http.Header)
	if location != "" {
		header.Set("Location", location)
	}
	return &http.Response{
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

// Preflight DNS must honor the caller's context: a stalled lookup cannot block
// --deliver parsing or the webhook POST past cancellation or the preflight
// deadline.
func TestParseDeliverSinkWithContextHonorsCancellation(t *testing.T) {
	oldLookup := publicOutboundIPLookup
	publicOutboundIPLookup = func(ctx context.Context, host string) ([]string, error) {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("resolving host %q: %w", host, ctx.Err())
		case <-time.After(30 * time.Second):
			return []string{"93.184.216.34"}, nil
		}
	}
	t.Cleanup(func() { publicOutboundIPLookup = oldLookup })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := ParseDeliverSinkWithContext(ctx, "webhook:https://stall.example.test/hook")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("ParseDeliverSinkWithContext with stalled DNS returned nil, want cancellation error")
	}
	if elapsed > 10*time.Second {
		t.Fatalf("ParseDeliverSinkWithContext blocked %v, want prompt cancellation", elapsed)
	}
}

// The send-side webhook validation shares the same bound: postDeliverWebhook
// must not hang on DNS before its 30s POST timeout starts.
func TestPostDeliverWebhookPreflightHonorsCancellation(t *testing.T) {
	oldLookup := publicOutboundIPLookup
	publicOutboundIPLookup = func(ctx context.Context, host string) ([]string, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(30 * time.Second):
			return []string{"93.184.216.34"}, nil
		}
	}
	t.Cleanup(func() { publicOutboundIPLookup = oldLookup })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := postDeliverWebhook(ctx, "https://stall.example.test/hook", strings.NewReader(`{}`), 2, false)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("postDeliverWebhook with stalled DNS returned nil, want cancellation error")
	}
	if elapsed > 10*time.Second {
		t.Fatalf("postDeliverWebhook blocked %v, want prompt cancellation", elapsed)
	}
}

// Installing CheckRedirect drops net/http's hop limit, so the shared client
// must bound a redirect loop itself.
func TestExternalHTTPClientCapsRedirectLoop(t *testing.T) {
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(false) })
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Stop on our own eventually, so an unbounded client fails instead of
		// spinning until its timeout.
		if requests.Add(1) > 50 {
			return
		}
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	resp, err := externalHTTPClient(srv.Client(), false).Get(srv.URL + "/loop")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") || requests.Load() != 10 {
		t.Fatalf("redirect loop: error = %v after %d requests, want the hop limit after 10", err, requests.Load())
	}
}
