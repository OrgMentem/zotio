// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package client

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"zotio/internal/config"
)

// Refusal stops reads, version reads, writes and clones before the network,
// and leaves only the preview of a write, which sends nothing.
func TestRefusalSendsNothing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("sent %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()
	refusal := errors.New("refused")
	c := New(&config.Config{BaseURL: srv.URL}, time.Second, 0)
	c.NoCache = true
	c.Refusal = refusal

	_, getErr := c.Get("/items", nil)
	_, probeErr := c.ProbeGet("/")
	_, _, versionErr := c.GetFromWriteBaseWithVersion("/items/ABCD2345", nil)
	_, _, postErr := c.Post("/items", map[string]any{})
	_, cloneErr := c.CloneForRead(srv.URL).Get("/items", nil)
	for name, err := range map[string]error{"get": getErr, "probe": probeErr, "version": versionErr, "post": postErr, "clone": cloneErr} {
		if !errors.Is(err, refusal) {
			t.Errorf("%s = %v, want the refusal", name, err)
		}
	}

	c.DryRun = true
	if _, _, err := c.Post("/items", map[string]any{}); err != nil {
		t.Errorf("previewed write = %v, want it rendered", err)
	}
	if _, err := c.Get("/items", nil); !errors.Is(err, refusal) {
		t.Errorf("read under dry-run = %v, want the refusal", err)
	}
}
