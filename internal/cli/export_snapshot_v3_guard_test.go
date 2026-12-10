// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"zotio/internal/store"
)

func TestExportSnapshotV3MirrorAcceptsStampedCursorAndUsesOldestSync(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	isolateSnapshotV3(t, closed.URL+"/users/0")
	fixture.seed(t, "items", "collections", "searches")
	db, err := store.OpenWithContext(t.Context(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oldest := time.Date(2026, 1, 1, 2, 3, 4, 0, time.UTC)
	for _, resource := range []string{"items", "collections", "searches"} {
		if err := db.SaveSyncResumeStateContext(t.Context(), resource, "0", "existing sync scope", 0); err != nil {
			t.Fatal(err)
		}
		if err := db.SaveLibraryVersionContext(t.Context(), resource, "http://localhost:23119/api/users/0", 4046); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.DB().ExecContext(t.Context(), "UPDATE sync_state SET last_synced_at = ? WHERE resource_type = 'searches'", oldest); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"local", "auto"} {
		_, lf := mustExportSnapshotV3(t, source, "library")
		if lf.Count != len(fixture.items) || lf.Resources.Collections.Count != len(fixture.collections) || lf.Resources.Searches.Count != len(fixture.searches) || lf.Source.SyncedAt != oldest.Format(time.RFC3339) {
			t.Fatalf("%s: wrong stamped sync coverage or timestamp: %+v / %+v", source, lf, lf.Source)
		}
	}
}

func TestExportSnapshotV3RefusesSpecialTagsBeforeSourceSelection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("invalid tag made an API request: %s", r.URL)
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	isolateSnapshotV3(t, server.URL+snapshotV3Base)
	for _, plane := range []string{"local", "live"} {
		for _, scope := range []string{"tag:-x", "tag:a||b", "collection:RUTT2222 AND tag:a||b"} {
			if _, _, err := runSnapshotV3(t, plane, scope, "--output", filepath.Join(t.TempDir(), "snapshot.jsonl")); err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "literal tag") {
				t.Fatalf("%s %s: %v", plane, scope, err)
			}
		}
	}
}

func TestExportSnapshotV3PinsAuxiliaryPagesToItemsOnCaptureAndResume(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	fixture.collectionPageVersion = "18"
	isolateSnapshotV3(t, fixture.serveTest(t))
	output := filepath.Join(t.TempDir(), "versioned.jsonl")
	args := []string{"--output", output, "--page-size", "2"}
	for _, retry := range [][]string{args, append(args, "--resume")} {
		if _, _, err := runSnapshotV3(t, "live", retry...); err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "/collections Last-Modified-Version 17, then 18") {
			t.Fatalf("%v: %v", retry, err)
		}
		if _, err := os.Stat(output); !os.IsNotExist(err) {
			t.Fatalf("published a mixed generation: %v", err)
		}
	}
	fixture.mu.Lock()
	fixture.collectionPageVersion = "17"
	fixture.mu.Unlock()
	if _, _, err := runSnapshotV3(t, "live", append(args, "--resume")...); err != nil {
		t.Fatal(err)
	}
}

func TestExportSnapshotV3UnknownIdentityCannotContinueOrVerify(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	fixture.library, fixture.failItemsAfter = 0, 1
	isolateSnapshotV3(t, strings.Replace(fixture.serveTest(t), snapshotV3Base, "/users/0", 1))
	output := filepath.Join(t.TempDir(), "unknown.jsonl")
	args := []string{"--output", output, "--page-size", "1"}
	if _, _, err := runSnapshotV3(t, "live", args...); err == nil {
		t.Fatal("expected interrupted export")
	}
	staged := []string{snapshotPartialPath(output), snapshotCheckpointPath(output)}
	before := snapshotV3FileContents(t, staged)
	if _, _, err := runSnapshotV3(t, "live", append(args, "--resume", "--group", "123")...); err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "no proven library identity") {
		t.Fatalf("unknown checkpoint continued under --group: %v", err)
	}
	if !slices.Equal(before, snapshotV3FileContents(t, staged)) {
		t.Fatal("refusal changed staged data")
	}
	fixture.mu.Lock()
	fixture.failItemsAfter = 0
	fixture.mu.Unlock()
	interruptSnapshotPublication(t, output)
	if _, _, err := runSnapshotV3(t, "live", "--output", output, "--resume"); err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "no proven library identity") {
		t.Fatalf("unknown staged manifest recovered: %v", err)
	}
	if _, _, err := runSnapshotV3(t, "live", "verify", snapshotManifestPartialPath(output)); err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "no proven library identity") {
		t.Fatalf("unknown manifest verified: %v", err)
	}
}

func TestExportSnapshotV3MirrorRefusesConfiguredIdentityMismatch(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	live := fixture.serveTest(t)
	isolateSnapshotV3(t, live)
	fixture.seed(t, "items", "collections", "searches")
	output, _ := mustExportSnapshotV3(t, "live", "library")
	t.Setenv("ZOTERO_BASE_URL", strings.Replace(live, snapshotV3Base, "/users/654", 1))
	// The tag selects no items. The mirror must still prove its identity before
	// writing an empty archive for the newly configured library.
	for _, args := range [][]string{
		{"tag:no-matches", "--output", filepath.Join(t.TempDir(), "wrong.jsonl")},
		{"verify", snapshotManifestPath(output)},
	} {
		if _, _, err := runSnapshotV3(t, "local", args...); err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "users/321") || !strings.Contains(err.Error(), "users/654") {
			t.Fatalf("mirror used under a different selection: %v", err)
		}
	}
}

func interruptSnapshotPublication(t *testing.T, output string) {
	t.Helper()
	previous := snapshotBetweenRenames
	snapshotBetweenRenames = func() error { return fmt.Errorf("interrupted publication") }
	defer func() { snapshotBetweenRenames = previous }()
	if _, _, err := runSnapshotV3(t, "live", "--output", output); err == nil || !strings.Contains(err.Error(), "interrupted publication") {
		t.Fatalf("expected interrupted publication, got %v", err)
	}
}

func TestExportSnapshotV3ResumeClearsCheckpointAfterBothRenames(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	isolateSnapshotV3(t, fixture.serveTest(t))
	output := filepath.Join(t.TempDir(), "completed.jsonl")
	interruptSnapshotPublication(t, output)
	manifest := snapshotManifestPath(output)
	if err := os.Rename(snapshotManifestPartialPath(output), manifest); err != nil {
		t.Fatal(err)
	}
	before := snapshotV3FileContents(t, []string{output, manifest})
	changed := strings.Replace(before[0], "Direct", "Edited", 1)
	if err := os.WriteFile(output, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runSnapshotV3(t, "live", "--output", output, "--resume"); err == nil || !strings.Contains(err.Error(), "does not match its manifest") {
		t.Fatalf("changed published data accepted: %v", err)
	}
	if err := os.WriteFile(output, []byte(before[0]), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, _, err := runSnapshotV3(t, "live", "--output", output, "--resume")
	if err != nil || !strings.Contains(stdout, `"recovered": true`) {
		t.Fatalf("published recovery = %v; %s", err, stdout)
	}
	if _, err := os.Stat(snapshotCheckpointPath(output)); !os.IsNotExist(err) {
		t.Fatalf("stale completed checkpoint remains: %v", err)
	}
	if !slices.Equal(before, snapshotV3FileContents(t, []string{output, manifest})) {
		t.Fatal("recovery rewrote the published pair")
	}
}

func TestExportSnapshotV3VerifyIgnoresCrossPlaneVersionChurn(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	isolateSnapshotV3(t, fixture.serveTest(t))
	output, _ := mustExportSnapshotV3(t, "live", "library")
	fixture.mu.Lock()
	fixture.objectVersion = 99
	fixture.mu.Unlock()
	fixture.seed(t, "items", "collections", "searches")
	stdout, _, err := runSnapshotV3(t, "local", "verify", snapshotManifestPath(output), "--fail-on-drift")
	var report exportVerifyReport
	if decodeErr := json.Unmarshal([]byte(stdout), &report); err != nil || decodeErr != nil || report.Resources == nil {
		t.Fatalf("verify = %v, decode %v; %s", err, decodeErr, stdout)
	}
	if report.Summary.Unchanged != len(fixture.items) || report.Resources.Collections.Summary.Unchanged != len(fixture.collections) || report.Resources.Searches.Summary.Unchanged != len(fixture.searches) {
		t.Fatalf("cross-plane version churn was not ignored: %s", stdout)
	}
}

func TestExportSnapshotV3RecordedKeyMissingEndpointDoesNotReportRemovals(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	isolateSnapshotV3(t, fixture.serveTest(t))
	fixture.seed(t, "items", "collections", "searches")
	output := filepath.Join(t.TempDir(), "capped.jsonl")
	if _, _, err := runSnapshotV3(t, "live", "--output", output, "--limit", "2"); err != nil {
		t.Fatal(err)
	}
	fixture.mu.Lock()
	fixture.recordedKeyEndpointUnavailable = true
	fixture.mu.Unlock()
	args := []string{"verify", snapshotManifestPath(output), "--fail-on-drift"}
	if stdout, _, err := runSnapshotV3(t, "live", args...); err == nil || !isNoEndpointError(err) || strings.Contains(stdout, `"summary"`) {
		t.Fatalf("live verify = %v; %s", err, stdout)
	}
	stdout, stderr, err := runSnapshotV3(t, "auto", args...)
	var report exportVerifyReport
	if decodeErr := json.Unmarshal([]byte(stdout), &report); err != nil || decodeErr != nil || !strings.Contains(stderr, "using the local mirror") || report.Summary != (exportVerifySummary{Unchanged: 2}) {
		t.Fatalf("auto verify = %v, decode %v; %s / %s", err, decodeErr, stdout, stderr)
	}
}
