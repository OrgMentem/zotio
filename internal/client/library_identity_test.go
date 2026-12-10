// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package client

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"zotio/internal/config"
)

func TestLibraryIdentity(t *testing.T) {
	for _, tc := range []struct{ url, want string }{
		{"https://api.zotero.org/users/111/items", "users/111"},
		{"http://localhost:8800/zotero/users/111/items/ABCD2345", "users/111"},
		{"https://api.zotero.org/groups/222/", "groups/222"},
		{"https://api.zotero.org/users/111/publications/items", "users/111"},
		{"https://api.zotero.org/users/111/proxy/groups/222/items", "groups/222"},
		{"https://api.zotero.org/users/111/items/ABCD2345/tags/users/333", "users/111"},
		{"https://api.zotero.org/keys/current", ""},
		{"https://api.zotero.org/%75sers/%31%31%31/items", "users/111"},
		{"https://api.zotero.org/users%2F111/items", ""},
		{"https://api.zotero.org/users/111%2F222/items", ""},
		{"https://api.zotero.org/users/0/items", ""},
		{"https://api.zotero.org/users/alice/items", ""},
		{"https://example.test/users/111/items", ""},
	} {
		t.Run(tc.url, func(t *testing.T) {
			u, err := url.Parse(tc.url)
			if err != nil {
				t.Fatal(err)
			}
			if got := LibraryIdentity(u); got != tc.want {
				t.Fatalf("LibraryIdentity(%s) = %q, want %q", u, got, tc.want)
			}
		})
	}
}

func TestWriteRedirectCannotCrossLibrary(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/zotero/users/111/items" {
			t.Errorf("unexpected request to redirected library: %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Location", "/zotero/users/333/items")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	c := New(&config.Config{BaseURL: server.URL + "/zotero/users/111"}, 0, 0)
	var writes []string
	c.OnWriteRequest = func(req *http.Request) { writes = append(writes, req.URL.Path) }
	_, _, err := c.Post("/items", []string{"example"})
	var redirect *LibraryRedirectError
	if !errors.As(err, &redirect) || IsAmbiguousWriteError(err) || redirect.From != "users/111" || redirect.To != "users/333" {
		t.Fatalf("POST error = %v, want definite library redirect refusal", err)
	}
	if !slices.Equal(writes, []string{"/zotero/users/111/items"}) {
		t.Fatalf("dispatched writes = %v, want only the original request", writes)
	}
}
