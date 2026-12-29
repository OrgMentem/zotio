// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// woObject is one versioned Zotero object the fake read plane serves.
type woObject struct {
	version int
	body    string
}

// woLibrary is a fake Zotero read plane. Versioned listings honor since and
// answer format=keys like the real planes. Tags and the global item-type
// schema carry no version and come back whole on every pass, as they do on
// the local desktop plane, so an unchanged library still re-sends them.
type woLibrary struct {
	mu          sync.Mutex
	version     int
	items       map[string]woObject
	trash       map[string]woObject
	collections map[string]woObject
	tags        []string
	failItems   bool
	failAll     bool
	requests    atomic.Int64
}

func woItem(key string, version int, title string, trashed bool) woObject {
	deleted := ""
	if trashed {
		deleted = `,"deleted":1`
	}
	return woObject{version: version, body: fmt.Sprintf(
		`{"key":%q,"version":%d,"data":{"key":%q,"version":%d,"itemType":"book","title":%q%s}}`,
		key, version, key, version, title, deleted)}
}

func woCollection(key string, version int, name string) woObject {
	return woObject{version: version, body: fmt.Sprintf(
		`{"key":%q,"version":%d,"data":{"key":%q,"version":%d,"name":%q}}`,
		key, version, key, version, name)}
}

func woTag(name string) string {
	return fmt.Sprintf(`{"tag":%q,"meta":{"type":0,"numItems":1}}`, name)
}

func (l *woLibrary) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.requests.Add(1)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failAll || (l.failItems && r.URL.Path == "/users/0/items") {
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/users/0/deleted" {
		w.Header().Set("Last-Modified-Version", strconv.Itoa(l.version))
		if serveTestDeletedFeed(w, r) {
			return
		}
	}
	switch r.URL.Path {
	case "/users/0/items":
		l.serveObjects(w, r, l.items)
	case "/users/0/items/trash":
		l.serveObjects(w, r, l.trash)
	case "/users/0/collections":
		l.serveObjects(w, r, l.collections)
	case "/users/0/tags":
		_, _ = fmt.Fprint(w, "["+strings.Join(l.tags, ",")+"]")
	case "/itemTypes":
		_, _ = fmt.Fprint(w, `[{"itemType":"book","localized":"Book"}]`)
	default:
		http.NotFound(w, r)
	}
}

func (l *woLibrary) serveObjects(w http.ResponseWriter, r *http.Request, objects map[string]woObject) {
	keys := make([]string, 0, len(objects))
	for key := range objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	w.Header().Set("Last-Modified-Version", strconv.Itoa(l.version))
	if r.URL.Query().Get("format") == "keys" {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
		_, _ = fmt.Fprint(w, strings.Join(keys, "\n"))
		return
	}
	since, _ := strconv.Atoi(r.URL.Query().Get("since"))
	bodies := make([]string, 0, len(keys))
	for _, key := range keys {
		if objects[key].version > since {
			bodies = append(bodies, objects[key].body)
		}
	}
	_, _ = fmt.Fprint(w, "["+strings.Join(bodies, ",")+"]")
}

// woServe starts lib as the configured read plane with a private mirror.
func woServe(t *testing.T, lib *woLibrary) {
	t.Helper()
	srv := httptest.NewServer(lib)
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_DATA_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_HOME", "")
	t.Setenv("ZOTIO_DEMO", "")
}

// woRunWatch runs one watch cycle over items, collections (items-trash
// follows items), tags, and the item-type schema.
func woRunWatch(t *testing.T, flags ...string) (string, error) {
	t.Helper()
	cmd := newWatchCmd(&rootFlags{timeout: 5 * time.Second})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(&bytes.Buffer{})
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"--once", "items", "collections", "tags", "schema"}, flags...))
	err := cmd.Execute()
	return stderr.String(), err
}

// woSeededLibrary serves a small library and mirrors it with one plain watch
// cycle, so each case starts from a synced mirror and an unchanged plane.
func woSeededLibrary(t *testing.T) *woLibrary {
	t.Helper()
	syncTestWithHumanFriendly(t, false)
	fastRetryBackoff(t)
	lib := &woLibrary{
		version: 10,
		items: map[string]woObject{
			"ITEM2222": woItem("ITEM2222", 5, "First", false),
			"ITEM3333": woItem("ITEM3333", 6, "Second", false),
		},
		trash: map[string]woObject{"TRSH2222": woItem("TRSH2222", 7, "Trashed", true)},
		collections: map[string]woObject{
			"CXLL2222": woCollection("CXLL2222", 8, "Kept"),
			"CXLL3333": woCollection("CXLL3333", 9, "Erased later"),
		},
		tags: []string{woTag("method")},
	}
	woServe(t, lib)
	if stderr, err := woRunWatch(t); err != nil {
		t.Fatalf("seeding watch cycle: %v; stderr=%s", err, stderr)
	}
	return lib
}

func TestWatchWorkflowOnChangeRunsOnlyAfterCompleteChangedCycles(t *testing.T) {
	tests := []struct {
		name     string
		change   func(*woLibrary)
		onChange bool
		wantRun  bool
		wantErr  bool
	}{
		{
			// Tags and schema rows are re-sent whole and must not read as
			// changes; only the versioned listings are empty here.
			name:     "unchanged cycle skips",
			onChange: true,
		},
		{
			name:     "item update runs",
			onChange: true,
			wantRun:  true,
			change: func(l *woLibrary) {
				l.version = 11
				l.items["ITEM2222"] = woItem("ITEM2222", 11, "First, revised", false)
			},
		},
		{
			name:     "new unversioned tag runs",
			onChange: true,
			wantRun:  true,
			change:   func(l *woLibrary) { l.tags = append(l.tags, woTag("theory")) },
		},
		{
			name:     "purged trash row runs",
			onChange: true,
			wantRun:  true,
			change: func(l *woLibrary) {
				l.version = 11
				delete(l.trash, "TRSH2222")
			},
		},
		{
			name:     "erased collection runs",
			onChange: true,
			wantRun:  true,
			change: func(l *woLibrary) {
				l.version = 11
				delete(l.collections, "CXLL3333")
			},
		},
		{
			// Items are critical, so sync returns an error even though the
			// collection reap lands. The incomplete cycle must not run workflows.
			name:     "partially failed sync skips despite a change",
			onChange: true,
			wantErr:  true,
			change: func(l *woLibrary) {
				l.version = 11
				delete(l.collections, "CXLL3333")
				l.failItems = true
			},
		},
		{
			name:     "failed sync skips",
			onChange: true,
			wantErr:  true,
			change: func(l *woLibrary) {
				l.version = 11
				l.items["ITEM2222"] = woItem("ITEM2222", 11, "First, revised", false)
				l.failAll = true
			},
		},
		{
			name:    "default runs after an unchanged cycle",
			wantRun: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lib := woSeededLibrary(t)
			if tt.change != nil {
				lib.mu.Lock()
				tt.change(lib)
				lib.mu.Unlock()
			}
			spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
				{Args: []string{"version"}},
			}})
			flags := []string{"--workflow", spec}
			if tt.onChange {
				flags = append(flags, "--workflow-on-change")
			}

			stderr, err := woRunWatch(t, flags...)
			if (err != nil) != tt.wantErr {
				t.Fatalf("watch error = %v, want error %t; stderr=%s", err, tt.wantErr, stderr)
			}
			if ran := strings.Contains(stderr, "workflow preview"); ran != tt.wantRun {
				t.Fatalf("workflow ran = %t, want %t; stderr=%s", ran, tt.wantRun, stderr)
			}
			if tt.onChange && !tt.wantRun && !tt.wantErr && !strings.Contains(stderr, "workflow skipped") {
				t.Errorf("stderr = %q, want a skipped-workflow line", stderr)
			}
		})
	}
}

func TestWatchWorkflowOnChangeRequiresWorkflow(t *testing.T) {
	lib := &woLibrary{}
	woServe(t, lib)

	_, err := woRunWatch(t, "--workflow-on-change")
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("watch --workflow-on-change error = %v (exit %d), want usage error exit 2", err, ExitCode(err))
	}
	if got := lib.requests.Load(); got != 0 {
		t.Fatalf("watch sent %d API requests, want none before the usage check", got)
	}
}

// A cycle that commits rows but does not complete (items failed, a collection
// was reaped) owes the workflow for those rows. A later watch process starts
// with no memory, so the obligation has to survive on disk: a scheduled
// --once run must not read the already-stored change as "library unchanged".
func TestWatchWorkflowOnChangeOwedChangesSurviveAcrossProcesses(t *testing.T) {
	lib := woSeededLibrary(t)
	lib.mu.Lock()
	lib.version = 11
	delete(lib.collections, "CXLL3333")
	lib.failItems = true
	lib.mu.Unlock()
	spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})
	flags := []string{"--workflow", spec, "--workflow-on-change"}

	stderr, err := woRunWatch(t, flags...)
	if ExitCode(err) != 13 {
		t.Fatalf("partial cycle: %v (exit %d), want critical-resource exit 13; stderr=%s", err, ExitCode(err), stderr)
	}
	if strings.Contains(stderr, "workflow preview") || !strings.Contains(stderr, "cycle error") {
		t.Fatalf("partial cycle must report its error without running the workflow; stderr=%s", stderr)
	}

	// A new process, every resource healthy, nothing new upstream.
	lib.mu.Lock()
	lib.failItems = false
	lib.mu.Unlock()
	stderr, err = woRunWatch(t, flags...)
	if err != nil {
		t.Fatalf("healthy cycle: %v; stderr=%s", err, stderr)
	}
	if !strings.Contains(stderr, "workflow preview") {
		t.Fatalf("the owed workflow did not run after the next complete cycle; stderr=%s", stderr)
	}

	// Discharged: a third, still-unchanged process skips again.
	stderr, err = woRunWatch(t, flags...)
	if err != nil {
		t.Fatalf("third cycle: %v; stderr=%s", err, stderr)
	}
	if strings.Contains(stderr, "workflow preview") || !strings.Contains(stderr, "library unchanged") {
		t.Fatalf("an unchanged library ran an already-handled workflow; stderr=%s", stderr)
	}
}

func TestWatchWorkflowOnChangeTreatsNullMarkerAsUnknown(t *testing.T) {
	woSeededLibrary(t)
	flags := extSpec(t)
	path, err := watchWorkflowOwedPath(flags[1])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`null`), 0o600); err != nil {
		t.Fatal(err)
	}
	if stderr := extWatch(t, true, flags...); !strings.Contains(stderr, "workflow marker unusable") {
		t.Fatalf("missing marker warning: %s", stderr)
	}
	extWatch(t, false, flags...)
}

// A watcher killed inside a cycle leaves its in-flight marker. Rows it may have
// stored were never counted, so the next process owes the workflow.
func TestWatchWorkflowOnChangeRunsForACycleKilledMidway(t *testing.T) {
	woSeededLibrary(t)
	spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})
	owedPath, err := watchWorkflowOwedPath(spec)
	if err != nil {
		t.Fatalf("watchWorkflowOwedPath: %v", err)
	}
	if err := os.WriteFile(owedPath, []byte(`{"upserted":0,"deleted":0,"in_flight":true}`), 0o600); err != nil {
		t.Fatalf("seeding the marker a killed process leaves: %v", err)
	}

	stderr, err := woRunWatch(t, "--workflow", spec, "--workflow-on-change")
	if err != nil {
		t.Fatalf("watch: %v; stderr=%s", err, stderr)
	}
	if !strings.Contains(stderr, "workflow preview") {
		t.Fatalf("the workflow owed by a killed cycle did not run; stderr=%s", stderr)
	}
	if owed, err := loadWatchWorkflowOwed(owedPath); err != nil || owed.changed() || owed.RunID != "" {
		t.Fatalf("marker still owes a run after the workflow ran: %+v, %v", owed, err)
	}
}

// A watcher killed after its workflow completed but before it cleared the owed
// marker finds a marker that names a completed run. The next process clears the
// marker and runs nothing; replaying it would repeat the workflow's side
// effects.
func TestWatchWorkflowOnChangeDoesNotReplayACompletedRun(t *testing.T) {
	woSeededLibrary(t)
	spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})
	owedPath, err := watchWorkflowOwedPath(spec)
	if err != nil {
		t.Fatalf("watchWorkflowOwedPath: %v", err)
	}
	if err := os.WriteFile(owedPath, []byte(`{"upserted":1,"deleted":0,"run_id":"run-done"}`), 0o600); err != nil {
		t.Fatalf("seeding the marker a killed process leaves: %v", err)
	}
	checkpointPath := workflowRunCompletionPath(spec, "run-done")
	if err := writeWorkflowRunCheckpoint(checkpointPath, workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "run-done", Done: true,
	}); err != nil {
		t.Fatalf("seeding the completed checkpoint: %v", err)
	}
	// The run also died before it removed its own checkpoint.
	orphanPath := workflowRunCheckpointPath(spec)
	if err := writeWorkflowRunCheckpoint(orphanPath, workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "run-done",
	}); err != nil {
		t.Fatalf("seeding the orphan checkpoint: %v", err)
	}

	stderr, err := woRunWatch(t, "--workflow", spec, "--workflow-on-change")
	if err != nil {
		t.Fatalf("watch: %v; stderr=%s", err, stderr)
	}
	if strings.Contains(stderr, "workflow preview") || strings.Contains(stderr, "workflow apply") {
		t.Fatalf("the completed run was replayed; stderr=%s", stderr)
	}
	if !strings.Contains(stderr, "had already completed") {
		t.Fatalf("stderr = %q, want the completed run reported", stderr)
	}
	if owed, err := loadWatchWorkflowOwed(owedPath); err != nil || owed.changed() || owed.RunID != "" {
		t.Fatalf("marker still owes a run: %+v, %v", owed, err)
	}
	if _, statErr := os.Stat(checkpointPath); !os.IsNotExist(statErr) {
		t.Fatalf("completion record still present: %v", statErr)
	}
	if _, statErr := os.Stat(orphanPath); !os.IsNotExist(statErr) {
		t.Fatalf("orphan checkpoint still present: %v", statErr)
	}
}

// The completion record stays until the marker's removal is durable: if the
// directory sync fails, power loss could revive the marker and the record is
// then the only thing that stops a replay.
func TestWatchWorkflowOnChangeKeepsCompletionRecordWhenMarkerRemovalIsNotDurable(t *testing.T) {
	woSeededLibrary(t)
	spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})
	owedPath, err := watchWorkflowOwedPath(spec)
	if err != nil {
		t.Fatalf("watchWorkflowOwedPath: %v", err)
	}
	if err := os.WriteFile(owedPath, []byte(`{"upserted":1,"deleted":0,"run_id":"run-done"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	recordPath := workflowRunCompletionPath(spec, "run-done")
	if err := writeWorkflowRunCheckpoint(recordPath, workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "run-done", Done: true,
	}); err != nil {
		t.Fatal(err)
	}

	old := ackSyncDir
	t.Cleanup(func() { ackSyncDir = old })
	ackSyncDir = func(string) error { return fmt.Errorf("fsync failed") }
	stderr, err := woRunWatch(t, "--workflow", spec, "--workflow-on-change")
	if err == nil {
		t.Fatalf("watch succeeded although the marker removal was not durable; stderr=%s", stderr)
	}
	if _, statErr := os.Stat(recordPath); statErr != nil {
		t.Fatalf("completion record removed before the marker removal was durable: %v", statErr)
	}
}

func TestWatchManualResumeLeavesLaterChangesPending(t *testing.T) {
	lib := woSeededLibrary(t)
	base := os.Getenv("ZOTERO_BASE_URL")
	t.Setenv("ZOTERO_BASE_URL", "")
	t.Setenv("ZOTERO_CONFIG", testConfigFile(t, base))
	t.Setenv("ZOTERO_GROUP", "")
	fail := true
	attempts := 0
	path := writeWorkflowWithRetryableDesktopStep(t, func() error {
		attempts++
		if fail {
			return errors.New("simulated wait failure")
		}
		return nil
	})
	change := func(key string) {
		lib.mu.Lock()
		defer lib.mu.Unlock()
		lib.version++
		lib.items[key] = woItem(key, lib.version, key, false)
	}
	watch := func() (string, error) {
		cmd := newWatchCmd(&rootFlags{yes: true, timeout: 5 * time.Second})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		var stderr bytes.Buffer
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"--once", "items", "collections", "tags", "schema", "--workflow", path, "--workflow-on-change"})
		err := cmd.ExecuteContext(t.Context())
		return stderr.String(), err
	}
	change("ITEM4444")
	if stderr, err := watch(); err == nil || attempts != 1 {
		t.Fatalf("first watch = %v, %d attempts; stderr=%s", err, attempts, stderr)
	}
	change("ITEM5555")
	requests := lib.requests.Load()
	if stderr, err := watch(); !errors.Is(err, errWorkflowRunIncomplete) || lib.requests.Load() != requests {
		t.Fatalf("watch while workflow awaits resume = %v; want later changes held; stderr=%s", err, stderr)
	}
	fail = false
	if _, stderr, err := runWorkflowRunTestCmdAtPath(t, path, true, true); err != nil || attempts != 2 {
		t.Fatalf("manual resume = %v, %d attempts; stderr=%s", err, attempts, stderr)
	}
	if stderr, err := watch(); err != nil || attempts != 3 || !strings.Contains(stderr, "had already completed") ||
		!strings.Contains(stderr, "library changed: 1 upserted") {
		t.Fatalf("watch after resume = %v, %d attempts; want one new change to run; stderr=%s", err, attempts, stderr)
	}
}
