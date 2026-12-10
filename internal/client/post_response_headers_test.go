// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package client

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"zotio/internal/config"
)

func TestPostWithResponseHeadersRetainsGuardAndReturnsVersion(t *testing.T) {
	t.Cleanup(SetRetryBackoffBaseForTest(time.Millisecond))
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/items" || r.Header.Get("If-Unmodified-Since-Version") != "40" {
			t.Errorf("request = %s %s with headers %v", r.Method, r.URL.Path, r.Header)
		}
		var rows []map[string]any
		if err := json.NewDecoder(r.Body).Decode(&rows); err != nil || len(rows) != 1 || rows[0]["version"] != float64(17) {
			t.Errorf("body = %v, err = %v; want version 17", rows, err)
		}
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Last-Modified-Version", "41")
		fmt.Fprint(w, `{"success":{"0":"ABCD2345"}}`)
	}))
	t.Cleanup(srv.Close)
	c := New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	body, code, headers, err := c.PostWithResponseHeaders("/items", []map[string]any{{"key": "ABCD2345", "version": 17, "deleted": 1}},
		map[string]string{"If-Unmodified-Since-Version": "40"})
	if err != nil || requests.Load() != 2 || code != http.StatusOK || headers.Get("Last-Modified-Version") != "41" || string(body) != `{"success":{"0":"ABCD2345"}}` {
		t.Fatalf("body=%s status=%d headers=%v err=%v attempts=%d", body, code, headers, err, requests.Load())
	}
}

func TestPostWithResponseHeadersDoesNotDialInVerifyMode(t *testing.T) {
	t.Setenv("ZOTIO_VERIFY", "1")
	t.Setenv("ZOTIO_VERIFY_LIVE_HTTP", "")
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	c := New(&config.Config{BaseURL: srv.URL}, time.Second, 0)
	_, _, _, err := c.PostWithResponseHeaders("/items", []map[string]any{{"key": "ABCD2345", "version": 17, "deleted": 1}}, nil)
	if err != nil || requests.Load() != 0 {
		t.Fatalf("verify-mode write made %d requests; error = %v", requests.Load(), err)
	}
}
