// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package client

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"zotio/internal/config"
)

func TestOnWriteRequestObservesDispatchedWritesOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/users/111/items" && req.Method == http.MethodPost {
			w.Header().Set("Location", "/users/111/items/final")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	c := New(&config.Config{BaseURL: server.URL + "/users/111"}, 0, 0)
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	c.HTTPClient.Transport = transport
	var sent []string
	c.OnWriteRequest = func(req *http.Request) { sent = append(sent, req.Method+" "+req.URL.Path) }
	if _, err := c.Get("/items", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Post("/items", []string{"example"}); err != nil {
		t.Fatal(err)
	}
	c.DryRun = true
	if _, _, err := c.Post("/items", []string{"preview"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"POST /users/111/items", "POST /users/111/items/final"}
	if !slices.Equal(sent, want) || c.HTTPClient.Transport != transport {
		t.Fatalf("observed %v, want %v without replacing the stored transport", sent, want)
	}
}
