// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestItemsChildrenRefusesDesktopLibraryWhenParentVanishes(t *testing.T) {
	rootflagsIsolate(t)
	const parent = "/api/users/0/items/ABCD2345"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case parent + "/children":
			_, _ = io.WriteString(w, `[{"key":"OTHER234","data":{"itemType":"book"}}]`)
		case parent:
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newTestFileClient(t, srv, "http://127.0.0.1:23119/api/users/0")
	c.NoCache = true
	data, err := liveItemChildren(t.Context(), c, "/items/ABCD2345/children", nil, "ABCD2345")
	if err == nil || data != nil || ExitCode(classifyAPIError(err, &rootFlags{})) != 3 {
		t.Fatalf("children = %s, %v; want not found without unrelated rows", data, err)
	}
}
