// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// On 2026-12-06 `items get --data-source live` kept returning version 4025
// after a move had made it 4040: the read came from the response cache.
// --data-source live must reach the API on every read.
func TestDataSourceLiveBypassesResponseCache(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var version atomic.Int32
	version.Store(4025)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"key":"ITEMKEY1","version":%d}`, version.Load())
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	read := func(dataSource string) string {
		t.Helper()
		c, err := (&rootFlags{dataSource: dataSource}).newClient()
		if err != nil {
			t.Fatal(err)
		}
		data, err := c.GetContext(context.Background(), "/items/ITEMKEY1", nil)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	read("auto") // caches version 4025
	version.Store(4040)
	if got := read("auto"); !strings.Contains(got, "4025") {
		t.Fatalf("auto read = %s; the fixture expects the cache to hold 4025", got)
	}
	if got := read("live"); !strings.Contains(got, "4040") {
		t.Fatalf("live read = %s, want the current version 4040", got)
	}
}

// Zotero desktop changes without zotio's knowledge (its sync, the connector,
// the user's edits), so a cached desktop read outlives the state it showed.
func TestDesktopLocalAPIReadsAreNotCached(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", "http://localhost:23119/api/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	c, err := (&rootFlags{}).newClient()
	if err != nil {
		t.Fatal(err)
	}
	if !c.NoCache {
		t.Fatal("a desktop local API client caches reads")
	}
}
