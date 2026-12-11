// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"zotio/internal/config"
)

// A 429 asks the session to wait, not only the request that received it. A
// request on another clone of the same session must not leave inside the
// Retry-After window.
func TestRateLimitRetryAfterPausesOtherClones(t *testing.T) {
	var mu sync.Mutex
	limitedSent := false
	var otherAt time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/limited":
			if !limitedSent {
				limitedSent = true
				w.Header().Set("Retry-After", "1")
				http.Error(w, "too many requests", http.StatusTooManyRequests)
				return
			}
		case "/other":
			otherAt = time.Now()
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	root := New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	root.NoCache = true
	root.Quiet = true
	limitedClone, otherClone := root.CloneForRead(srv.URL), root.CloneForRead(srv.URL)
	limited := make(chan time.Time, 1)
	limitedClone.OnRateLimitRetry = func() { limited <- time.Now() }

	done := make(chan error, 1)
	go func() {
		_, err := limitedClone.Get("/limited", nil)
		done <- err
	}()
	var limitedAt time.Time
	select {
	case limitedAt = <-limited:
	case <-time.After(5 * time.Second):
		t.Fatal("the 429 was never observed")
	}
	if _, err := otherClone.Get("/other", nil); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("rate-limited request after its retry: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gap := otherAt.Sub(limitedAt); gap < 950*time.Millisecond {
		t.Fatalf("other clone sent its request %v after the 429, inside the 1s Retry-After", gap)
	}
}

// A session has at most maxInFlightRequests requests on the wire, across the
// client and its clones.
func TestSessionCapsRequestsInFlight(t *testing.T) {
	var mu sync.Mutex
	inFlight, peak, arrived := 0, 0, 0
	full := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		arrived++
		peak = max(peak, inFlight)
		if arrived == maxInFlightRequests {
			close(full)
		}
		mu.Unlock()
		defer func() {
			mu.Lock()
			inFlight--
			mu.Unlock()
		}()
		select {
		case <-full:
		case <-time.After(5 * time.Second):
			t.Errorf("fewer than %d requests were sent together", maxInFlightRequests)
		}
		// Long enough for requests beyond the cap to arrive if they could.
		time.Sleep(100 * time.Millisecond)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	root := New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	root.NoCache = true
	clients := []*Client{root, root.CloneForRead(srv.URL), root.CloneForRead(srv.URL)}
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := clients[i%len(clients)].Get("/items", nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if peak != maxInFlightRequests {
		t.Fatalf("peak requests in flight = %d, want the cap of %d", peak, maxInFlightRequests)
	}
}

// The 429 wait reaches the shared gate as soon as its headers arrive. A
// request canceled while its body is still being read leaves the wait in
// force for every other clone.
func TestRateLimitDeadlineSurvivesCanceledBodyRead(t *testing.T) {
	var mu sync.Mutex
	var limitedAt, otherAt time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/limited" {
			mu.Lock()
			limitedAt = time.Now()
			mu.Unlock()
			w.Header().Set("Retry-After", "1")
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("x"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		mu.Lock()
		otherAt = time.Now()
		mu.Unlock()
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	root := New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	root.NoCache = true
	root.Quiet = true
	limitedClone, otherClone := root.CloneForRead(srv.URL), root.CloneForRead(srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := limitedClone.GetContext(ctx, "/limited", nil)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !root.backoff.Active() {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("the 429 wait was not published while its body was still being read")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("the canceled request succeeded")
	}
	if _, err := otherClone.Get("/other", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gap := otherAt.Sub(limitedAt); gap < 950*time.Millisecond {
		t.Fatalf("other clone sent its request %v after the 429, inside the 1s Retry-After", gap)
	}
}

// A 429 on a request that is not retried still holds the whole session.
func TestRateLimitDeadlineHoldsWhenTheRequestDoesNotRetry(t *testing.T) {
	// The write invalidates the response cache under HOME.
	t.Setenv("HOME", t.TempDir())
	var mu sync.Mutex
	var limitedAt, otherAt time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			limitedAt = time.Now()
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		otherAt = time.Now()
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	root := New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	root.NoCache = true
	root.Quiet = true
	if _, status, err := root.Post("/items", []map[string]any{{"itemType": "book"}}); err == nil || status != http.StatusTooManyRequests {
		t.Fatalf("unguarded write: status %d err %v, want the 429 without a retry", status, err)
	}
	if _, err := root.CloneForRead(srv.URL).Get("/items", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gap := otherAt.Sub(limitedAt); gap < 950*time.Millisecond {
		t.Fatalf("read sent %v after the 429, inside the 1s Retry-After", gap)
	}
}

// Slots that open together still dispatch at the --rate-limit pace: the
// limiter token is taken with the slot in hand, not while waiting for one.
func TestRateLimiterPacesRequestsAtDispatch(t *testing.T) {
	var mu sync.Mutex
	var arrivals []time.Time
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		arrivals = append(arrivals, time.Now())
		first := len(arrivals) <= maxInFlightRequests
		mu.Unlock()
		if first {
			<-release
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	root := New(&config.Config{BaseURL: srv.URL}, 10*time.Second, 10)
	root.NoCache = true
	var wg sync.WaitGroup
	for range 2 * maxInFlightRequests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := root.Get("/items", nil); err != nil {
				t.Error(err)
			}
		}()
	}
	// Every queued request has waited far longer than its pace by now.
	time.Sleep(1200 * time.Millisecond)
	close(release)
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if len(arrivals) != 2*maxInFlightRequests {
		t.Fatalf("arrivals = %d, want %d", len(arrivals), 2*maxInFlightRequests)
	}
	for i := maxInFlightRequests + 1; i < len(arrivals); i++ {
		if gap := arrivals[i].Sub(arrivals[i-1]); gap < 70*time.Millisecond {
			t.Fatalf("requests %d and %d left %v apart, faster than the 10 req/s limit", i, i+1, gap)
		}
	}
}

type panicRoundTripper struct{ inBody bool }

type panicBody struct{}

func (panicBody) Read([]byte) (int, error) { panic("body read") }
func (panicBody) Close() error             { return nil }

func (p panicRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if !p.inBody {
		panic("round trip")
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: panicBody{}, Request: req}, nil
}

// A panic during the request, in the transport or while the body is read,
// still frees the session slot.
func TestRequestSlotIsFreedOnPanic(t *testing.T) {
	for _, inBody := range []bool{false, true} {
		root := New(&config.Config{BaseURL: "https://api.zotero.org/users/1"}, 5*time.Second, 0)
		root.NoCache = true
		root.HTTPClient = &http.Client{Transport: panicRoundTripper{inBody: inBody}}
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("inBody=%v: the request did not panic", inBody)
				}
			}()
			_, _ = root.Get("/items", nil)
		}()
		if held := len(root.inflight); held != 0 {
			t.Fatalf("inBody=%v: %d slot(s) still held after the panic", inBody, held)
		}
	}
}

// The write observer never runs while its request holds a session slot.
func TestWriteObserverRunsWithoutASlot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/items" {
			w.Header().Set("Location", "/items/final")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	root := New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	root.NoCache = true
	var held []int
	root.OnWriteRequest = func(*http.Request) { held = append(held, len(root.inflight)) }
	if _, _, err := root.Post("/items", []map[string]any{{"itemType": "book"}}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(held, []int{0, 0}) {
		t.Fatalf("slots held while the observer ran, per hop: %v, want [0 0]", held)
	}
}

// A redirect hop is a new request: it waits out the Backoff the redirect
// response itself sent.
func TestRedirectHopWaitsForTheGate(t *testing.T) {
	var mu sync.Mutex
	var redirectedAt, followedAt time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/start" {
			redirectedAt = time.Now()
			w.Header().Set("Backoff", "1")
			http.Redirect(w, r, "/next", http.StatusFound)
			return
		}
		followedAt = time.Now()
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	root := New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	root.NoCache = true
	root.Quiet = true
	if _, err := root.Get("/start", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gap := followedAt.Sub(redirectedAt); gap < 950*time.Millisecond {
		t.Fatalf("redirect followed %v after a Backoff: 1 response", gap)
	}
}

// A canceled request never takes a session slot, including when it is
// canceled while it waits for a rate-limit token with a slot in hand.
func TestCanceledRequestHoldsNoSlot(t *testing.T) {
	root := New(&config.Config{BaseURL: "https://api.zotero.org/users/1"}, 5*time.Second, 0)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for range 200 {
		if release, err := root.acquireRequestSlot(canceled); err == nil {
			release()
			t.Fatal("a canceled request took a slot")
		}
	}

	paced := New(&config.Config{BaseURL: "https://api.zotero.org/users/1"}, 5*time.Second, 1)
	release, err := paced.acquireRequestSlot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	release()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if release, err := paced.acquireRequestSlot(ctx); err == nil {
		release()
		t.Fatal("a request canceled during its rate-limit wait took a slot")
	}
	if held := len(paced.inflight); held != 0 {
		t.Fatalf("%d slot(s) held after a canceled wait", held)
	}
}

// A 429 retry waits until the Retry-After deadline counted from the
// response headers, not that delay again after a slow body read.
func TestRateLimitRetryWaitsFromTheHeaders(t *testing.T) {
	var mu sync.Mutex
	var limitedAt, retriedAt time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		first := limitedAt.IsZero()
		if first {
			limitedAt = time.Now()
		} else {
			retriedAt = time.Now()
		}
		mu.Unlock()
		if !first {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		w.Header().Set("Retry-After", "1")
		w.Header().Set("Content-Length", "2")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("x"))
		w.(http.Flusher).Flush()
		time.Sleep(600 * time.Millisecond)
		_, _ = w.Write([]byte("y"))
	}))
	defer srv.Close()
	root := New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	root.NoCache = true
	root.Quiet = true
	if _, err := root.Get("/items", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	gap := retriedAt.Sub(limitedAt)
	if gap < 950*time.Millisecond || gap > 1400*time.Millisecond {
		t.Fatalf("retry sent %v after the 429 headers, want about the 1s Retry-After", gap)
	}
}
