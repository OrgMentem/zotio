// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zotio/internal/cliutil"
)

// watchHealthLibrary serves one DOI-bearing item, so a watch cycle's sync
// leaves the retraction check exactly one lookup, answered by crossref.
func watchHealthLibrary(t *testing.T, crossref http.HandlerFunc) {
	t.Helper()
	item := watchRetractionItem("RET", "10.777/ret", 1)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Last-Modified-Version", "1")
		if strings.HasSuffix(r.URL.Path, "/items") {
			w.Header().Set("Total-Results", "1")
			_, _ = io.WriteString(w, "["+string(item)+"]")
			return
		}
		w.Header().Set("Total-Results", "0")
		_, _ = io.WriteString(w, `[]`)
	}))
	t.Cleanup(api.Close)
	works := httptest.NewServer(crossref)
	t.Cleanup(works.Close)
	withBase(t, &crossrefRetractionBaseURL, works.URL)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_HOME", "")
	t.Setenv("ZOTERO_DATA_DIR", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_BASE_URL", api.URL+"/users/0")
	t.Setenv("ZOTIO_DEMO", "")
	syncTestWithHumanFriendly(t, false)
}

var watchHealthOnceArgs = []string{"watch", "items", "--once", "--health", "--health-for", "citation", "--health-check-retractions"}

func TestWatchHealthLookupsRunWithoutWriterLock(t *testing.T) {
	var lookups atomic.Int32
	watchHealthLibrary(t, func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		path, err := installationWriterLockPath(nil)
		if err != nil {
			t.Errorf("lock path: %v", err)
		}
		lock, err := cliutil.AcquireWriterLock(path, "another writer during the health step")
		if err != nil {
			t.Errorf("another writer is locked out during the health lookups: %v", err)
		} else if err := lock.Release(); err != nil {
			t.Errorf("release: %v", err)
		}
		_, _ = io.WriteString(w, `{"message":{"DOI":"10.777/ret"}}`)
	})
	root := RootCmd()
	log := &watchtailLog{lines: make(chan string, 100)}
	root.SetOut(log)
	root.SetErr(log)
	root.SetArgs(watchHealthOnceArgs)
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("watch --once: %v; output=%s", err, log.text())
	}
	if lookups.Load() != 1 {
		t.Fatalf("CrossRef lookups = %d, want 1; output=%s", lookups.Load(), log.text())
	}
	out := log.text()
	health, complete := strings.Index(out, "[health] baseline"), strings.Index(out, "cycle complete")
	if health < 0 || complete < health {
		t.Errorf("output = %q, want the health report before the cycle's completion line", out)
	}
}

func TestWatchStopDuringHealthLookups(t *testing.T) {
	blocked := make(chan struct{}, 1)
	watchHealthLibrary(t, func(w http.ResponseWriter, r *http.Request) {
		blocked <- struct{}{}
		<-r.Context().Done()
	})
	api := &pollingStopAPI{blocked: blocked}
	out, err := api.runUntilBlocked(t, watchHealthOnceArgs...)
	if err == nil {
		t.Errorf("watch --once stopped during its health check returned nil; output=%s", out)
	}
	if strings.Contains(out, "[health]") {
		t.Errorf("a stopped health check reported a partial result: %s", out)
	}
}

func TestWatchHealthPreprintCacheSaveWaitsForTheLockAndMerges(t *testing.T) {
	stateDir := seedWatchPreprintEnv(t, []json.RawMessage{watchPreprintItem("PRE1", "2401.00001")})
	providers := newFakePreprintProviders(t)
	clock := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	monitor := newWatchPreprintMonitor(t, &clock, "")
	cmd, _, errOut := watchPreprintCmd()

	lockPath, err := installationWriterLockPath(nil)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := cliutil.AcquireWriterLock(lockPath, "another writer")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(stateDir, watchPreprintCacheName)
	monitor.run(context.Background(), cmd, clock)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("cache published while another writer held the lock: %v", err)
	}
	if !strings.Contains(errOut.String(), "the recheck cache was not saved") {
		t.Errorf("stderr = %q, want the deferred save reported", errOut.String())
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}

	// Meanwhile another watcher published an answer of its own, and an older
	// one for the preprint this process has just looked up.
	other := &watchPreprintCache{path: path, entries: map[string]watchPreprintEntry{}}
	other.set("2402.00002", watchPreprintEntry{CheckedAt: clock})
	other.set("2401.00001", watchPreprintEntry{Published: true, DOI: "10.1/old", CheckedAt: clock.Add(-time.Hour)})
	if err := other.save(); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Minute)
	monitor.run(context.Background(), cmd, clock)

	saved, err := loadWatchPreprintCache(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := saved.get("2402.00002"); !ok {
		t.Errorf("saved = %+v, lost the other watcher's answer", saved.entries)
	}
	if entry, ok := saved.get("2401.00001"); !ok || entry.Published {
		t.Errorf("saved = %+v, want this process's newer answer", saved.entries)
	}
	if got := providers.hits("2401.00001"); got != 1 {
		t.Errorf("lookups = %d, want the answer kept in memory across the busy save", got)
	}
}
