// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"zotio/internal/store"
)

func TestExportSnapshotV3WithholdsForeignResourcesOnBothPlanes(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	fixture.resourceLibrary = 654
	isolateSnapshotV3(t, fixture.serveTest(t))
	fixture.seed(t, "items", "collections", "searches")
	for _, source := range []string{"live", "local"} {
		_, lf := mustExportSnapshotV3(t, source, "library")
		if lf.Count != len(fixture.items) || lf.Source.Library != "users/321" {
			t.Fatalf("%s: wrong items or source: %+v", source, lf)
		}
		for _, section := range []*snapshotResourceSection{lf.Resources.Collections, lf.Resources.Searches} {
			if section.Coverage != "unavailable" || len(section.Objects) != 0 || !strings.Contains(section.Reason, "users/654") || !strings.Contains(section.Reason, "users/321") {
				t.Fatalf("%s: accepted a foreign resource: %+v", source, section)
			}
		}
	}
	if _, _, err := runSnapshotV3(t, "local", "collection:RUTT2222", "--output", filepath.Join(t.TempDir(), "collection.jsonl")); err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "users/654") {
		t.Fatalf("foreign collection could prove a scoped key: %v", err)
	}
}

func TestExportSnapshotV3WithholdsEmptyResourceStampedForAnotherLibrary(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	fixture.searches = nil
	isolateSnapshotV3(t, fixture.serveTest(t))
	fixture.seed(t, "items", "collections", "searches")
	stampSnapshotV3Feed(t, "searches", "https://example.invalid/users/654")
	_, lf := mustExportSnapshotV3(t, "local", "library")
	if lf.Resources.Collections.Coverage != "complete" || lf.Resources.Searches.Coverage != "unavailable" || !strings.Contains(lf.Resources.Searches.Reason, "users/654") {
		t.Fatalf("wrong resource readiness: %+v / %+v", lf.Resources.Collections, lf.Resources.Searches)
	}
}

func TestExportSnapshotV3VerifyPinsResourcesAndRecordedKeys(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	isolateSnapshotV3(t, fixture.serveTest(t))
	unlimited, _ := mustExportSnapshotV3(t, "live", "library")
	capped := filepath.Join(t.TempDir(), "capped.jsonl")
	if _, _, err := runSnapshotV3(t, "live", "--limit", "2", "--output", capped); err != nil {
		t.Fatal(err)
	}
	fixture.mu.Lock()
	fixture.collectionPageVersion = "18"
	fixture.mu.Unlock()
	for _, path := range []string{unlimited, capped} {
		if _, _, err := runSnapshotV3(t, "live", "verify", snapshotManifestPath(path), "--fail-on-drift"); err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "/collections Last-Modified-Version") {
			t.Fatalf("verified mixed item and collection versions: %v", err)
		}
	}
	fixture.mu.Lock()
	fixture.collectionPageVersion = "17"
	fixture.mu.Unlock()
	if _, _, err := runSnapshotV3(t, "live", "verify", snapshotManifestPath(capped), "--fail-on-drift"); err != nil {
		t.Fatalf("verify of an unchanged capped snapshot: %v", err)
	}
	fixture.mu.Lock()
	fixture.keyRead = false
	fixture.versionAfterKeyRead = "18"
	fixture.mu.Unlock()
	if _, _, err := runSnapshotV3(t, "live", "verify", snapshotManifestPath(capped), "--fail-on-drift"); err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "library identity probe Last-Modified-Version") {
		t.Fatalf("verified recorded items across a library change: %v", err)
	}
	fixture.mu.Lock()
	fixture.versionAfterKeyRead = ""
	fixture.items[0].data = strings.Replace(fixture.items[0].data, "{", `{"deleted":true,`, 1)
	fixture.mu.Unlock()
	stdout, _, err := runSnapshotV3(t, "live", "verify", snapshotManifestPath(capped))
	var report exportVerifyReport
	if decodeErr := json.Unmarshal([]byte(stdout), &report); err != nil || decodeErr != nil || report.Summary.Removed != 1 || report.Summary.Changed != 0 {
		t.Fatalf("verify with a trashed item = %v, decode %v, %s; want it removed", err, decodeErr, stdout)
	}
}

func TestExportSnapshotV3EmptyScopeProvesAliasIdentity(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	isolateSnapshotV3(t, strings.Replace(fixture.serveTest(t), snapshotV3Base, "/users/0", 1))
	for _, format := range []string{"jsonl", "csljson"} {
		output := filepath.Join(t.TempDir(), "empty."+format)
		if _, _, err := runSnapshotV3(t, "live", "tag:no-matches", "--format", format, "--output", output); err != nil {
			t.Fatal(err)
		}
		lf := snapshotV3Manifest(t, output)
		if lf.Count != 0 || lf.Source.Library != "users/321" {
			t.Fatalf("%s: empty scope lost its alias identity: %+v", format, lf.Source)
		}
		if _, _, err := runSnapshotV3(t, "live", "verify", snapshotManifestPath(output), "--fail-on-drift"); err != nil {
			t.Fatalf("verify empty %s: %v", format, err)
		}
	}
}

func TestExportSnapshotV3LibraryAllowsItemsOnlyMirror(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	isolateSnapshotV3(t, fixture.serveTest(t))
	fixture.seed(t, "items")
	_, lf := mustExportSnapshotV3(t, "local", "library")
	if lf.Count != len(fixture.items) || lf.Resources.Collections.Coverage != "unavailable" || !strings.Contains(lf.Resources.Collections.Reason, "no completed collections sync") {
		t.Fatalf("unexpected items-only capture: %+v / %+v", lf, lf.Resources.Collections)
	}
	if _, _, err := runSnapshotV3(t, "local", "collection:RUTT2222", "--output", filepath.Join(t.TempDir(), "scoped.jsonl")); err == nil || ExitCode(err) != 9 {
		t.Fatalf("collection scope used an unsynced key: %v", err)
	}
}

func TestExportSnapshotV3MirrorVerificationIgnoresChangedFeedVersions(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	isolateSnapshotV3(t, fixture.serveTest(t))
	fixture.seed(t, "items", "collections", "searches")
	stampSnapshotV3Feed(t, "items", "http://localhost:23119/api/users/0")
	output, _ := mustExportSnapshotV3(t, "local", "library")
	fixture.mu.Lock()
	fixture.objectVersion = 99
	fixture.mu.Unlock()
	fixture.seed(t, "items", "collections", "searches")
	stampSnapshotV3Feed(t, "items", "https://example.invalid/users/321")
	stdout, _, err := runSnapshotV3(t, "local", "verify", snapshotManifestPath(output), "--fail-on-drift")
	var report exportVerifyReport
	if decodeErr := json.Unmarshal([]byte(stdout), &report); err != nil || decodeErr != nil || report.Resources == nil {
		t.Fatalf("verify = %v, decode %v; %s", err, decodeErr, stdout)
	}
	if report.Summary.Unchanged != len(fixture.items) || report.Resources.Collections.Summary.Unchanged != len(fixture.collections) || report.Resources.Searches.Summary.Unchanged != len(fixture.searches) {
		t.Fatalf("mirror version churn was not ignored: %s", stdout)
	}
}

// A trash write keeps the live row beside the trash row until the next sync, and
// a trashed parent takes its children with it, as on the desktop.
func TestExportSnapshotV3MirrorLeavesOutJustTrashedItems(t *testing.T) {
	fixture := newSnapshotV3Fixture()
	isolateSnapshotV3(t, fixture.serveTest(t))
	fixture.seed(t, "items", "items-trash", "collections", "searches")
	db, err := store.OpenWithContext(t.Context(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	mirrorTrashedItem(db, localQueryStore{Store: db}, "ITEM2222")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for scope, want := range map[string][]string{
		"library":             {"ITEM5555", "ITEM6666"},
		"collection:RUTT2222": {"ITEM6666"},
	} {
		_, lf := mustExportSnapshotV3(t, "local", scope)
		keys := make([]string, 0, len(lf.Items))
		for _, item := range lf.Items {
			keys = append(keys, item.Key)
		}
		if !slices.Equal(keys, want) {
			t.Errorf("%s: archived %v, want %v", scope, keys, want)
		}
	}
}

func stampSnapshotV3Feed(t *testing.T, resource, source string) {
	t.Helper()
	db, err := store.OpenWithContext(t.Context(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.ResetLibraryVersionContext(t.Context(), resource, source, 17); err != nil {
		t.Fatal(err)
	}
}

func TestExportSnapshotV3TranslatorRebuildsAfterFinalCursor(t *testing.T) {
	requests := 0
	snapshotPublicationTestServer(t, &requests)
	output := filepath.Join(t.TempDir(), "citations.json")
	func() {
		previous := snapshotBetweenRenames
		snapshotBetweenRenames = func() error { return fmt.Errorf("interrupted publication") }
		defer func() { snapshotBetweenRenames = previous }()
		if err := runSnapshotFormat(output, "csljson", false); err == nil || !strings.Contains(err.Error(), "interrupted publication") {
			t.Fatalf("expected interrupted publication: %v", err)
		}
	}()
	// Remove the rendered file and pending manifest to move the fixture back
	// to the window after the final cursor but before the translator rename.
	for _, path := range []string{output, snapshotManifestPartialPath(output)} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	before := requests
	if err := runSnapshotFormat(output, "csljson", true); err != nil {
		t.Fatal(err)
	}
	if requests != before+1 {
		t.Fatalf("resuming fetched %d pages; expected only the library identity probe", requests-before)
	}
	assertSnapshotFormatContent(t, output, "csljson", 5)
	assertSnapshotFormatManifest(t, output, "csljson", 5)
}

func TestExportSnapshotV3CapabilityDoesNotRequireDesktopForLive(t *testing.T) {
	registry := registryByPath(buildCapabilityRegistry(RootCmd()))
	for _, path := range []string{"export snapshot", "export snapshot verify"} {
		entry := registry[path]
		foundLive := false
		for _, route := range entry.Routes {
			if route.Via == "live" {
				foundLive = true
				if len(route.Requires) != 0 {
					t.Errorf("%s claims live preconditions that a Web reader does not need: %v", path, route.Requires)
				}
			}
		}
		if !foundLive || len(entry.Requires) != 0 {
			t.Errorf("%s does not advertise an unconditional live route", path)
		}
	}
}
