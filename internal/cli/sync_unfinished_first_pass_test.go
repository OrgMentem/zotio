// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/store"
)

// A first items sync that stops at --max-pages leaves a prefix of the library
// in the mirror, without a completed-pass timestamp. Gates and init must not
// treat that prefix as a finished mirror; --require-fresh must reject it too.
func TestUnfinishedFirstItemsSyncIsIncompleteNotReady(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTIO_DEMO", "")
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })

	const total = 250 // three pages of up to 100
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/users/0/items" {
			fmt.Fprint(w, `[]`)
			return
		}
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		var items []string
		for i := start; i < start+100 && i < total; i++ {
			items = append(items, fmt.Sprintf(`{"key":"K%05d","version":%d,"data":{"key":"K%05d","version":%d,"itemType":"book","title":"T%d"}}`, i, i+1, i, i+1, i))
		}
		fmt.Fprintf(w, "[%s]", strings.Join(items, ","))
	}))
	t.Cleanup(srv.Close)
	config := testConfigFile(t, srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", config)
	dbPath := helpersTestDefaultDBPath(t, "zotio")

	runSync := func(args ...string) error {
		cmd := newSyncCmd(&rootFlags{configPath: config, timeout: 5 * time.Second})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(append([]string{"--resources", "items", "--db", dbPath}, args...))
		return cmd.Execute()
	}
	needsFirstSync := func() bool {
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		needs, err := localStoreNeedsFirstSync(cmd, "zotio")
		if err != nil {
			t.Fatalf("localStoreNeedsFirstSync: %v", err)
		}
		return needs
	}

	err := runSync("--max-pages", "1")
	if code := ExitCode(err); code != 13 {
		t.Fatalf("sync stopped at --max-pages: exit = %d (%v), want 13", code, err)
	}
	if !needsFirstSync() {
		t.Fatal("init treats a store holding one of three items pages as ready")
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"fail-on", []string{"--for", "citation", "--fail-on", "high"}},
		{"badge", []string{"--badge"}},
		{"require-fresh", []string{"--require-fresh", "24h"}},
	} {
		_, _, healthErr := hsRunHealthCmd(t, &rootFlags{}, tc.args...)
		want := 9
		if tc.name == "require-fresh" {
			want = 12 // No completed pass exists from which to establish freshness.
		}
		if code := ExitCode(healthErr); code != want {
			t.Errorf("health %s over an unfinished first pass: exit = %d (%v), want %d", tc.name, code, healthErr, want)
		}
	}

	if err := runSync("--max-pages", "0"); err != nil {
		t.Fatalf("resumed sync: %v", err)
	}
	if needsFirstSync() {
		t.Fatal("init still wants a first sync after the pass finished")
	}
	_, _, healthErr := hsRunHealthCmd(t, &rootFlags{}, "--for", "citation", "--fail-on", "high")
	if code := ExitCode(healthErr); code == 9 {
		t.Fatalf("health refused a finished mirror: %v", healthErr)
	}
}

// Rerunning a capped first pass must reach the end of the library: the error it
// exits with says so.
func TestCappedFirstItemsSyncResumesUntilComplete(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	const total = 250
	var mu sync.Mutex
	var starts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveTestDeletedFeed(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Last-Modified-Version", "300")
		if r.URL.Path != "/users/0/items" {
			w.Header().Set("Total-Results", "0")
			fmt.Fprint(w, `[]`)
			return
		}
		mu.Lock()
		starts = append(starts, r.URL.Query().Get("start"))
		mu.Unlock()
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		var items []string
		for i := start; i < min(start+100, total); i++ {
			items = append(items, fmt.Sprintf(`{"key":"K%05d","version":%d,"data":{"key":"K%05d","version":%d,"itemType":"book"}}`, i, i+1, i, i+1))
		}
		w.Header().Set("Total-Results", strconv.Itoa(total))
		fmt.Fprintf(w, "[%s]", strings.Join(items, ","))
	}))
	t.Cleanup(srv.Close)
	dbPath := filepath.Join(t.TempDir(), "data.db")
	for run, wantExit := range []int{13, 13, 0} {
		if _, err := runDeletedFeedSync(t, srv.URL+"/users/0", dbPath, "--resources", "items", "--max-pages", "1"); (err == nil) != (wantExit == 0) || err != nil && ExitCode(err) != wantExit {
			t.Fatalf("run %d: error = %v, want exit %d", run+1, err, wantExit)
		}
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if row, err := db.Get("items", "K00005"); err != nil || !strings.Contains(string(row), `"version":6`) {
		t.Errorf("row of the first run = %s, %v; want it to keep version 6", row, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(starts, ","); got != "0,100,200" {
		t.Errorf("item pages read at %s, want 0,100,200", got)
	}
}
