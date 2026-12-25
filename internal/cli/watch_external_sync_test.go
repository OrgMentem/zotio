// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/store"
)

// extRun runs cmd as another zotio process would, against the shared mirror.
func extRun(t *testing.T, cmd *cobra.Command, args ...string) error {
	t.Helper()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args)
	return cmd.Execute()
}

func extSync(t *testing.T, args ...string) {
	t.Helper()
	args = append([]string{"--resources", "items,collections,tags,schema"}, args...)
	if err := extRun(t, newSyncCmd(&rootFlags{timeout: 5 * time.Second}), args...); err != nil {
		t.Fatalf("external sync %v: %v", args, err)
	}
}

func extWatch(t *testing.T, wantRun bool, flags ...string) string {
	t.Helper()
	stderr, err := woRunWatch(t, flags...)
	if err != nil {
		t.Fatalf("watch: %v; stderr=%s", err, stderr)
	}
	if ran := strings.Contains(stderr, "workflow preview"); ran != wantRun {
		t.Fatalf("workflow ran = %t, want %t; stderr=%s", ran, wantRun, stderr)
	}
	if !wantRun && !strings.Contains(stderr, "library unchanged") {
		t.Fatalf("stderr = %q, want the unchanged skip", stderr)
	}
	return stderr
}

func extSpec(t *testing.T) []string {
	t.Helper()
	spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	return []string{"--workflow", spec, "--workflow-on-change"}
}

func TestWatchWorkflowOnChangeCountsAnotherProcessSync(t *testing.T) {
	updateItem := func(l *woLibrary) {
		l.version = 11
		l.items["ITEM2222"] = woItem("ITEM2222", 11, "First, revised", false)
	}
	tests := []struct {
		name    string
		change  func(*woLibrary)
		sync    func(*testing.T)
		wantRun bool
	}{
		// Tags and schema rows come back whole and move
		// sync_state.last_changed_at; that is not a change.
		{name: "unchanged sync", sync: func(t *testing.T) { extSync(t) }},
		{name: "unchanged full sync", sync: func(t *testing.T) { extSync(t, "--full") }},
		{name: "changed row, full sync", change: updateItem, wantRun: true, sync: func(t *testing.T) { extSync(t, "--full") }},
		{name: "item update", change: updateItem, wantRun: true, sync: func(t *testing.T) { extSync(t) }},
		{name: "erased collection", wantRun: true, sync: func(t *testing.T) { extSync(t) },
			change: func(l *woLibrary) { l.version = 11; delete(l.collections, "CXLL3333") }},
		{name: "purged trash row", wantRun: true, sync: func(t *testing.T) { extSync(t) },
			change: func(l *woLibrary) { l.version = 11; delete(l.trash, "TRSH2222") }},
		{name: "removed tag", wantRun: true, sync: func(t *testing.T) { extSync(t, "--full") },
			change: func(l *woLibrary) { l.tags = []string{woTag("theory")} }},
		{name: "item erased, full sync", wantRun: true, sync: func(t *testing.T) { extSync(t, "--full") },
			change: func(l *woLibrary) { l.version = 11; delete(l.items, "ITEM3333") }},
		{
			name: "failed sync that stored rows", wantRun: true,
			change: func(l *woLibrary) {
				l.version = 11
				delete(l.collections, "CXLL3333")
				l.failItems = true
			},
			sync: func(t *testing.T) {
				if err := extRun(t, newSyncCmd(&rootFlags{timeout: 5 * time.Second}), "--resources", "items,collections"); err == nil {
					t.Fatal("sync succeeded although items failed")
				}
			},
		},
		{
			name: "another database", change: updateItem, wantRun: true,
			sync: func(t *testing.T) {
				// The change reaches this mirror only through the watch cycle.
				extSync(t, "--db", filepath.Join(t.TempDir(), "other.db"))
			},
		},
		{
			name: "sync that died", wantRun: true,
			sync: func(t *testing.T) {
				dbPath, err := defaultDBPath("zotio")
				if err != nil {
					t.Fatal(err)
				}
				db, err := store.OpenWithContext(context.Background(), dbPath)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = db.Close() }()
				if _, _, _, err := trackSyncRun(context.Background(), db, []string{"items"}); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lib := woSeededLibrary(t)
			flags := extSpec(t)
			extWatch(t, false, flags...)
			if tt.change != nil {
				lib.mu.Lock()
				tt.change(lib)
				lib.mu.Unlock()
			}
			tt.sync(t)
			lib.mu.Lock()
			lib.failItems = false
			lib.mu.Unlock()

			stderr := extWatch(t, tt.wantRun, flags...)
			external := strings.Contains(stderr, "changes that another zotio process synced")
			if want := tt.wantRun && tt.name != "another database"; external != want {
				t.Fatalf("reported external changes = %t, want %t; stderr=%s", external, want, stderr)
			}
			extWatch(t, false, flags...)
		})
	}
}

// Two workflows watch one library: the cycle of one stores the change, and the
// other still owes its own run.
func TestWatchWorkflowOnChangeEachWorkflowSeesTheChange(t *testing.T) {
	lib := woSeededLibrary(t)
	first, second := extSpec(t), extSpec(t)
	extWatch(t, false, first...)
	extWatch(t, false, second...)
	lib.mu.Lock()
	lib.version = 11
	lib.items["ITEM2222"] = woItem("ITEM2222", 11, "First, revised", false)
	lib.mu.Unlock()
	extWatch(t, true, first...)
	extWatch(t, true, second...)
	extWatch(t, false, first...)
	extWatch(t, false, second...)
}

// Only the resources this watch syncs start its workflow.
func TestWatchWorkflowOnChangeIgnoresUnwatchedResources(t *testing.T) {
	lib := woSeededLibrary(t)
	flags := append([]string{"--once", "collections"}, extSpec(t)...)
	watch := func() string {
		cmd := newWatchCmd(&rootFlags{timeout: 5 * time.Second})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		var stderr bytes.Buffer
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&stderr)
		cmd.SetArgs(flags)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("watch: %v; stderr=%s", err, stderr.String())
		}
		return stderr.String()
	}
	watch()
	lib.mu.Lock()
	lib.version = 11
	lib.items["ITEM2222"] = woItem("ITEM2222", 11, "First, revised", false)
	lib.mu.Unlock()
	extSync(t)
	if stderr := watch(); !strings.Contains(stderr, "library unchanged") {
		t.Fatalf("an item change ran a collections workflow; stderr=%s", stderr)
	}
}

// A change that waits behind a failed cycle survives it.
func TestWatchWorkflowOnChangeExternalChangeWaitsForCompleteCycle(t *testing.T) {
	lib := woSeededLibrary(t)
	flags := extSpec(t)
	extWatch(t, false, flags...)
	lib.mu.Lock()
	lib.version = 11
	lib.items["ITEM2222"] = woItem("ITEM2222", 11, "First, revised", false)
	lib.mu.Unlock()
	extSync(t)
	lib.mu.Lock()
	lib.failItems = true
	lib.mu.Unlock()
	if stderr, err := woRunWatch(t, flags...); err == nil || strings.Contains(stderr, "workflow preview") {
		t.Fatalf("failed cycle: err=%v; stderr=%s", err, stderr)
	}
	lib.mu.Lock()
	lib.failItems = false
	lib.mu.Unlock()
	extWatch(t, true, flags...)
	extWatch(t, false, flags...)
}

// A sync step of the workflow must not start the workflow again.
func TestWatchWorkflowOnChangeIgnoresTheWorkflowsOwnSync(t *testing.T) {
	lib := woSeededLibrary(t)
	// Applied workflow steps take the read plane from the config file.
	apiBase := os.Getenv("ZOTERO_BASE_URL")
	t.Setenv("ZOTERO_BASE_URL", "")
	t.Setenv("ZOTERO_CONFIG", testConfigFile(t, apiBase))
	t.Setenv("ZOTERO_GROUP", "")
	change := func(version int) {
		lib.mu.Lock()
		defer lib.mu.Unlock()
		lib.version = version
		lib.items["ITEM2222"] = woItem("ITEM2222", version, "Revised", false)
	}
	spec := writeWorkflowWithRetryableDesktopStep(t, func() error {
		change(12)
		extSync(t)
		return nil
	})
	watch := func() string {
		cmd := newWatchCmd(&rootFlags{yes: true, timeout: 5 * time.Second})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		var stderr bytes.Buffer
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"--once", "items", "--workflow", spec, "--workflow-on-change"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("watch: %v; stderr=%s", err, stderr.String())
		}
		return stderr.String()
	}
	change(11)
	if stderr := watch(); !strings.Contains(stderr, "workflow apply ok") {
		t.Fatalf("workflow did not run; stderr=%s", stderr)
	}
	if stderr := watch(); !strings.Contains(stderr, "library unchanged") {
		t.Fatalf("the workflow's own sync started it again; stderr=%s", stderr)
	}
}

func TestSyncRowChangedIgnoresOnlyARestoredVersion(t *testing.T) {
	row := func(data string) syncRowImage { return syncRowImage{known: true, present: true, data: data} }
	stripped := row(`{"key":"A","data":{"key":"A","title":"One"}}`)
	v1 := row(`{"key":"A","version":1,"data":{"key":"A","version":1,"title":"One"}}`)
	tests := []struct {
		name          string
		before, after syncRowImage
		want          bool
	}{
		{"identical", v1, v1, false},
		{"version restored", stripped, v1, false},
		{"version restored with new content", stripped, row(`{"key":"A","version":2,"data":{"key":"A","version":2,"title":"Two"}}`), true},
		{"version moved", v1, row(`{"key":"A","version":2,"data":{"key":"A","version":2,"title":"One"}}`), true},
		{"added", syncRowImage{known: true}, v1, true},
		{"removed", v1, syncRowImage{known: true}, true},
		{"unreadable", syncRowImage{}, v1, true},
		{"not an object", row(`["a"]`), row(`["b"]`), true},
	}
	for _, tt := range tests {
		if got := syncRowChanged(tt.before, tt.after); got != tt.want {
			t.Errorf("%s: changed = %t, want %t", tt.name, got, tt.want)
		}
	}
}
