// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// verifies mutating request failures preserve uncertain write outcomes.

package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMutatingRequestCanceledBeforeDispatchIsNotAmbiguous(t *testing.T) {
	var calls int32
	transport := clientRoundTripFunc(func(*http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		return nil, errors.New("unexpected dispatch")
	})
	c := clientTestNewClient(t, "https://example.test")
	c.NoCache = true
	c.HTTPClient = &http.Client{Transport: transport}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _, err := c.doRequest(ctx, http.MethodPost, "/items", nil, map[string]any{"title": "updated"}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context cancellation", err)
	}
	if IsAmbiguousWriteError(err) {
		t.Fatalf("error type = %T, want a non-ambiguous cancellation before dispatch", err)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("transport calls = %d, want 0", got)
	}
}

func TestMutatingRequestCanceledAfterDispatchIsAmbiguous(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls int32
	transport := clientRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		cancel()
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	c := clientTestNewClient(t, "https://example.test")
	c.NoCache = true
	c.HTTPClient = &http.Client{Transport: transport}

	_, _, _, err := c.doRequest(ctx, http.MethodPost, "/items", nil, map[string]any{"title": "updated"}, nil)
	if !IsAmbiguousWriteError(err) {
		t.Fatalf("error type = %T, want *AmbiguousWriteError after dispatch", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want wrapped context cancellation", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("transport calls = %d, want 1", got)
	}
}

func TestMutatingTransportFailureIsAmbiguous(t *testing.T) {
	dropped := errors.New("connection dropped")
	var calls int32
	transport := clientRoundTripFunc(func(*http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		return nil, dropped
	})
	c := clientTestNewClient(t, "https://example.test")
	c.NoCache = true
	c.HTTPClient = &http.Client{Transport: transport}

	_, _, _, err := c.doRequest(context.Background(), http.MethodPost, "/items", nil, map[string]any{"title": "updated"}, nil)
	if !IsAmbiguousWriteError(err) {
		t.Fatalf("error type = %T, want *AmbiguousWriteError after transport failure", err)
	}
	if !errors.Is(err, dropped) {
		t.Fatalf("error = %v, want wrapped transport failure", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("transport calls = %d, want 1", got)
	}
}

func TestMutatingResponseReadFailureIsAmbiguous(t *testing.T) {
	readFailure := errors.New("response body dropped")
	var calls int32
	transport := clientRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(errorReader{err: readFailure}),
			Request:    req,
		}, nil
	})
	c := clientTestNewClient(t, "https://example.test")
	c.NoCache = true
	c.HTTPClient = &http.Client{Transport: transport}

	_, _, _, err := c.doRequest(context.Background(), http.MethodPost, "/items", nil, map[string]any{"title": "updated"}, nil)
	if !IsAmbiguousWriteError(err) {
		t.Fatalf("error type = %T, want *AmbiguousWriteError after response read failure", err)
	}
	if !errors.Is(err, readFailure) {
		t.Fatalf("error = %v, want wrapped response read failure", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("transport calls = %d, want 1", got)
	}
}

type errorReader struct {
	err error
}

func (r errorReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestConditionalWrite5xxIsAmbiguousButClientErrorIsNot(t *testing.T) {
	for _, tc := range []struct {
		status        int
		wantAmbiguous bool
	}{
		{http.StatusBadGateway, true},
		{http.StatusInternalServerError, true},
		{http.StatusNotImplemented, false},
		{http.StatusPreconditionFailed, false},
		{http.StatusBadRequest, false},
	} {
		var calls int32
		transport := clientRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			return &http.Response{
				StatusCode: tc.status,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("rejected")),
				Request:    req,
			}, nil
		})
		c := clientTestNewClient(t, "https://example.test")
		c.NoCache = true
		c.HTTPClient = &http.Client{Transport: transport}

		_, status, err := c.PatchWithHeaders("/items/ABCD", map[string]any{"title": "x"},
			map[string]string{"If-Unmodified-Since-Version": "7"})
		if got := IsAmbiguousWriteError(err); got != tc.wantAmbiguous {
			t.Errorf("HTTP %d: ambiguous = %v, want %v (err %v)", tc.status, got, tc.wantAmbiguous, err)
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status || status != tc.status {
			t.Errorf("HTTP %d: err %v status %d does not carry the server's status", tc.status, err, status)
		}
		if got := atomic.LoadInt32(&calls); got != 1 {
			t.Errorf("HTTP %d: transport calls = %d, want 1 (a conditional write is never replayed)", tc.status, got)
		}
	}
}

// Zotero commits each object of a batch on its own and stores the write token
// only after the whole request, so a replayed tokened create can duplicate.
func TestTokenedCreateIsNotReplayedAfterServerError(t *testing.T) {
	t.Cleanup(SetRetryBackoffBaseForTest(time.Millisecond))
	for _, tc := range []struct {
		name       string
		status     int
		retryAfter string
	}{
		{name: "gateway timeout", status: http.StatusGatewayTimeout},
		{name: "503 without Retry-After", status: http.StatusServiceUnavailable},
		{name: "gateway error with Retry-After", status: http.StatusBadGateway, retryAfter: "0"},
		{name: "503 with Retry-After", status: http.StatusServiceUnavailable, retryAfter: "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(tc.status)
					return
				}
				_, _ = w.Write([]byte(`{"success":{"0":"ABCD2345","1":"ABCD2346"}}`))
			}))
			defer srv.Close()
			c := clientTestNewClient(t, srv.URL)
			c.NoCache = true
			c.Quiet = true

			_, _, err := c.PostWithHeaders("/items",
				[]map[string]any{{"itemType": "book"}, {"itemType": "note"}},
				map[string]string{"Zotero-Write-Token": "0123456789abcdef0123456789abcdef"})
			if got := requests.Load(); got != 1 {
				t.Errorf("requests = %d, want 1", got)
			}
			if !IsAmbiguousWriteError(err) {
				t.Errorf("error = %v, want an ambiguous write", err)
			}
		})
	}
}
