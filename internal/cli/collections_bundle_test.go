// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zotio/internal/cliutil"
	"zotio/internal/store"
)

func TestCollectionsBundleWritesResearchPackage(t *testing.T) {
	seedCollectionBundleStore(t)

	outDir := filepath.Join(t.TempDir(), "bundle")
	flags := &rootFlags{}
	cmd := newCollectionsCmd(flags)
	cmd.SetArgs([]string{"bundle", "COL", "--output-dir", outDir})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("bundle: %v", err)
	}
	// Piped stdout carries the same JSON manifest as --json; prose is for a TTY.
	var manifest collectionBundleManifest
	if err := json.Unmarshal(out.Bytes(), &manifest); err != nil {
		t.Fatalf("decode manifest %q: %v", out.String(), err)
	}
	if manifest.ItemCount != 2 {
		t.Fatalf("manifest = %+v, want item count 2", manifest)
	}

	synthesis := readBundleTestFile(t, outDir, "synthesis.md")
	annotations := readBundleTestFile(t, outDir, "annotations.md")
	bibliography := readBundleTestFile(t, outDir, "bibliography.json")

	for _, want := range []string{"Attention Is All You Need", "Graph Retrieval for Notes", "K1", "K2", collectionSynthesisPrompt(2)} {
		if !strings.Contains(synthesis, want) {
			t.Errorf("synthesis.md missing %q:\n%s", want, synthesis)
		}
	}
	for _, want := range []string{"Attention Is All You Need", "K1", "self-attention is the key observation"} {
		if !strings.Contains(annotations, want) {
			t.Errorf("annotations.md missing %q:\n%s", want, annotations)
		}
	}
	for _, want := range []string{"K1", "K2", "Attention Is All You Need", "Graph Retrieval for Notes"} {
		if !strings.Contains(bibliography, want) {
			t.Errorf("bibliography.json missing %q:\n%s", want, bibliography)
		}
	}

	for _, name := range []string{"synthesis.md", "annotations.md", "bibliography.json"} {
		assertFileMode(t, filepath.Join(outDir, name), 0o600)
	}
}

func TestCollectionsBundleSameOutputReturnsBusyAndPreservesFirstArtifacts(t *testing.T) {
	seedCollectionBundleStore(t)
	outDir := filepath.Join(t.TempDir(), "bundle")
	canonicalOut, err := canonicalOutputPath(outDir)
	if err != nil {
		t.Fatalf("canonical output: %v", err)
	}

	firstFlags := &rootFlags{}
	first := newCollectionsBundleCmd(firstFlags)
	first.SetContext(context.Background())
	first.SetArgs([]string{"COL", "--output-dir", outDir})
	first.SetOut(&bytes.Buffer{})
	first.SetErr(&bytes.Buffer{})
	err = withPathWriterLock(first, canonicalOut+".lock", "collections bundle", func() error {
		second := newCollectionsCmd(&rootFlags{})
		second.SetArgs([]string{"bundle", "COL", "--output-dir", outDir})
		second.SetOut(&bytes.Buffer{})
		second.SetErr(&bytes.Buffer{})
		busyErr := second.Execute()
		switch {
		case busyErr == nil:
			return errors.New("second bundle succeeded; want busy precondition exit 9")
		case ExitCode(busyErr) != 9:
			return fmt.Errorf("second bundle exit = %d, want busy precondition exit 9: %w", ExitCode(busyErr), busyErr)
		}
		return first.Execute()
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"synthesis.md", "annotations.md", "bibliography.json"} {
		if data := readBundleTestFile(t, outDir, name); !strings.Contains(data, "Attention Is All You Need") {
			t.Fatalf("%s does not contain the first fixture: %q", name, data)
		}
	}
}

func TestCollectionsBundleRefusesBusyMembersBeforeReplacingArtifacts(t *testing.T) {
	seedCollectionBundleStore(t)
	outDir := t.TempDir()
	const previous = "previous synthesis\n"
	if err := os.WriteFile(filepath.Join(outDir, "synthesis.md"), []byte(previous), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"annotations.md", "bibliography.json", "synthesis.md", "zotio-bundle.json"} {
		t.Run(name, func(t *testing.T) {
			holdOutputWriterLock(t, filepath.Join(outDir, name))
			cmd := newCollectionsBundleCmd(&rootFlags{})
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetArgs([]string{"COL", "--output-dir", outDir})
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			err := cmd.Execute()
			var busy *cliutil.WriterLockBusyError
			if !errors.As(err, &busy) || ExitCode(err) != 9 || filepath.Base(busy.Path) != name+".lock" {
				t.Fatalf("bundle with locked %s: error = %v (exit %d), want busy precondition for the member", name, err, ExitCode(err))
			}
			if got := readBundleTestFile(t, outDir, "synthesis.md"); got != previous {
				t.Fatalf("bundle overwrote the previous synthesis: %q", got)
			}
		})
	}
}

func TestCollectionsBundleIncludesStoredFulltext(t *testing.T) {
	seedCollectionBundleStore(t)

	outDir := filepath.Join(t.TempDir(), "bundle")
	cmd := newCollectionsCmd(&rootFlags{})
	cmd.SetArgs([]string{"bundle", "COL", "--output-dir", outDir})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("bundle: %v", err)
	}

	if synthesis := readBundleTestFile(t, outDir, "synthesis.md"); !strings.Contains(synthesis, "transformer full text") {
		t.Fatalf("synthesis.md missing stored fulltext:\n%s", synthesis)
	}
}

func TestCollectionsBundlePropagatesFulltextReadError(t *testing.T) {
	db := seedCollectionBundleStoreOpen(t)
	defer db.Close()

	if _, err := db.DB().Exec(`ALTER TABLE resources RENAME TO resources_original`); err != nil {
		t.Fatalf("rename resources table: %v", err)
	}
	if _, err := db.DB().Exec(`
		CREATE TABLE resources (
			id TEXT NOT NULL,
			resource_type TEXT NOT NULL,
			data JSON,
			parent_key TEXT,
			item_type TEXT,
			annotation_color TEXT,
			item_date TEXT,
			synced_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (resource_type, id)
		)
	`); err != nil {
		t.Fatalf("create nullable resources table: %v", err)
	}
	if _, err := db.DB().Exec(`
		INSERT INTO resources (id, resource_type, data, parent_key, item_type, annotation_color, item_date, synced_at, updated_at)
		SELECT id, resource_type, data, parent_key, item_type, annotation_color, item_date, synced_at, updated_at
		FROM resources_original
	`); err != nil {
		t.Fatalf("copy resources: %v", err)
	}
	if _, err := db.DB().Exec(`DROP TABLE resources_original`); err != nil {
		t.Fatalf("drop original resources table: %v", err)
	}
	if _, err := db.DB().Exec(`UPDATE resources SET data = NULL WHERE resource_type = 'fulltext' AND id = 'ATT1'`); err != nil {
		t.Fatalf("corrupt stored fulltext: %v", err)
	}

	outDir := filepath.Join(t.TempDir(), "bundle")
	if _, err := writeCollectionBundle(context.Background(), db, "COL", outDir, false); err == nil {
		t.Fatal("writeCollectionBundle succeeded after fulltext read failure")
	} else if !strings.Contains(err.Error(), "reading collection fulltext") {
		t.Fatalf("writeCollectionBundle error = %v, want fulltext read error", err)
	}
	if _, err := os.Stat(outDir); !os.IsNotExist(err) {
		t.Errorf("bundle output directory exists after fulltext read failure: %v", err)
	}
}

func TestCollectionsBundleJSONManifest(t *testing.T) {
	seedCollectionBundleStore(t)

	outDir := filepath.Join(t.TempDir(), "bundle")
	flags := &rootFlags{asJSON: true}
	cmd := newCollectionsCmd(flags)
	cmd.SetArgs([]string{"bundle", "COL", "--output-dir", outDir})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("bundle json: %v", err)
	}

	var manifest collectionBundleManifest
	if err := json.Unmarshal(out.Bytes(), &manifest); err != nil {
		t.Fatalf("decode manifest %q: %v", out.String(), err)
	}
	if manifest.Collection != "COL" || manifest.ItemCount != 2 || manifest.Out != outDir {
		t.Fatalf("manifest = %+v", manifest)
	}
	if strings.Join(manifest.Files, ",") != "synthesis.md,annotations.md,bibliography.json" {
		t.Fatalf("files = %v", manifest.Files)
	}
}

func seedCollectionBundleStore(t *testing.T) {
	t.Helper()
	db := seedCollectionBundleStoreOpen(t)
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

func seedCollectionBundleStoreOpen(t *testing.T) *store.Store {
	t.Helper()
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	collections := []json.RawMessage{
		json.RawMessage(`{"key":"COL","version":1,"data":{"key":"COL","name":"Reading List"}}`),
	}
	if _, _, err := db.UpsertBatch("collections", collections); err != nil {
		t.Fatalf("seed collections: %v", err)
	}
	if err := db.SaveSyncState("collections", "", len(collections)); err != nil {
		t.Fatalf("save collections sync state: %v", err)
	}

	items := []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":2,"data":{"key":"K1","itemType":"journalArticle","title":"Attention Is All You Need","creators":[{"lastName":"Vaswani","firstName":"Ashish","creatorType":"author"}],"date":"2017","publicationTitle":"NeurIPS","abstractNote":"We propose the Transformer architecture.","collections":["COL"]}}`),
		json.RawMessage(`{"key":"K2","version":3,"data":{"key":"K2","itemType":"journalArticle","title":"Graph Retrieval for Notes","creators":[{"lastName":"Rivera","firstName":"Maya","creatorType":"author"}],"date":"2024","publicationTitle":"Notebook Systems","abstractNote":"Graph retrieval improves research recall.","collections":["COL"]}}`),
		json.RawMessage(`{"key":"ATT1","version":4,"data":{"key":"ATT1","itemType":"attachment","title":"K1 PDF","parentItem":"K1","contentType":"application/pdf"}}`),
		json.RawMessage(`{"key":"ANN1","version":5,"data":{"key":"ANN1","itemType":"annotation","parentItem":"ATT1","annotationType":"highlight","annotationText":"self-attention is the key observation","annotationComment":"central claim","annotationPageLabel":"3","dateAdded":"2026-01-02T03:04:05Z"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	if err := db.SaveSyncState("items", "", len(items)); err != nil {
		t.Fatalf("save items sync state: %v", err)
	}
	if _, err := db.UpsertKeyed("fulltext", []string{"ATT1"}, []json.RawMessage{
		json.RawMessage(`{"content":"transformer full text"}`),
	}); err != nil {
		t.Fatalf("seed fulltext: %v", err)
	}
	return db
}

func readBundleTestFile(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(data)
}

func assertFileMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %o, want %o", path, got, want)
	}
}

// Without a synced mirror the bundle command must fail as a precondition
// (exit 9) instead of printing an instruction and exiting 0: scripts treat
// exit 0 as a produced package.
func TestCollectionsBundleRequiresSyncedStore(t *testing.T) {
	restore := SnapshotGlobals()
	defer restore()
	setActiveGroupID("")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_HOME", "")
	t.Setenv("ZOTERO_DATA_DIR", "")
	t.Setenv("ZOTIO_DEMO", "")
	outDir := filepath.Join(t.TempDir(), "bundle")
	cmd := newCollectionsCmd(&rootFlags{})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"bundle", "COL", "--output-dir", outDir})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("bundle against an unsynced store = nil error, want a precondition error")
	}
	if got := ExitCode(err); got != 9 {
		t.Fatalf("exit code = %d, want 9 (precondition); err=%v", got, err)
	}
	if !strings.Contains(err.Error(), "zotio sync") {
		t.Fatalf("error = %q, want the sync remediation", err.Error())
	}
	if _, statErr := os.Stat(outDir); !os.IsNotExist(statErr) {
		t.Fatalf("bundle output exists despite missing mirror: %v", statErr)
	}
}

// An opened but empty mirror has never synced any items, so it is the same
// missing prerequisite as no mirror at all.
func TestCollectionsBundleEmptyStoreRequiresSync(t *testing.T) {
	restore := SnapshotGlobals()
	defer restore()
	setActiveGroupID("")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_HOME", "")
	t.Setenv("ZOTERO_DATA_DIR", "")
	t.Setenv("ZOTIO_DEMO", "")
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open empty store: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	outDir := filepath.Join(t.TempDir(), "bundle")
	cmd := newCollectionsCmd(&rootFlags{})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"bundle", "COL", "--output-dir", outDir})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err = cmd.Execute()
	if err == nil {
		t.Fatal("bundle against an empty store = nil error, want a precondition error")
	}
	if got := ExitCode(err); got != 9 {
		t.Fatalf("exit code = %d, want 9 (precondition); err=%v", got, err)
	}
	if _, statErr := os.Stat(outDir); !os.IsNotExist(statErr) {
		t.Fatalf("bundle output exists despite empty mirror: %v", statErr)
	}
}

func TestCollectionsBundleCompletedEmptyItemsSync(t *testing.T) {
	seedCommandMirror(t, true)
	dir := filepath.Join(t.TempDir(), "bundle")
	got := owRunBundleJSON(t, &rootFlags{asJSON: true}, dir)
	if got.ItemCount != 0 || strings.TrimSpace(readBundleTestFile(t, dir, "bibliography.json")) != "[]" {
		t.Fatalf("expected an empty package, got %+v", got)
	}
}

func TestCollectionsBundleDryRunRefusesLockPath(t *testing.T) {
	seedCollectionBundleStore(t)
	dir := filepath.Join(t.TempDir(), "bundle.lock")
	cmd := newCollectionsBundleCmd(&rootFlags{dryRun: true})
	_, err := runSemanticsCmd(cmd, "", "COL", "--output-dir", dir)
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("preview error = %v, want a usage error for the reserved path", err)
	}
}

// A ready mirror with a collection that holds no items is a valid empty
// bundle, not a missing prerequisite: success is reserved for written output.
func TestCollectionsBundleEmptyCollectionWritesEmptyBundle(t *testing.T) {
	db := seedCollectionBundleStoreOpen(t)
	if _, _, err := db.UpsertBatch("collections", []json.RawMessage{
		json.RawMessage(`{"key":"EMPT","version":1,"data":{"key":"EMPT","name":"Empty"}}`),
	}); err != nil {
		t.Fatalf("seed empty collection: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	outDir := filepath.Join(t.TempDir(), "bundle")
	cmd := newCollectionsCmd(&rootFlags{})
	cmd.SetArgs([]string{"bundle", "EMPT", "--output-dir", outDir})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("bundle empty collection: %v", err)
	}
	for _, name := range []string{"synthesis.md", "annotations.md", "bibliography.json"} {
		assertFileMode(t, filepath.Join(outDir, name), 0o600)
	}
}

// An unknown collection key is exit 3 before anything is created: no package
// and no <output-dir>.lock sibling.
func TestCollectionsBundleUnknownCollectionIsNotFound(t *testing.T) {
	seedCollectionBundleStore(t)
	outDir := filepath.Join(t.TempDir(), "bundle")
	cmd := newCollectionsCmd(&rootFlags{})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"bundle", "MISSING", "--output-dir", outDir})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil || ExitCode(err) != 3 {
		t.Fatalf("bundle of an unknown collection: error = %v, exit=%d; want not found (exit 3)", err, ExitCode(err))
	}
	for _, path := range []string{outDir, outDir + ".lock"} {
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Fatalf("%s exists after a refused bundle: %v", path, statErr)
		}
	}
}

func TestCollectionsBundleBibliographyListsWorksOnly(t *testing.T) {
	got := collectionBundleBibliography([]summarizeBundle{{Key: "NOTE2345", ItemType: "note"}, {Key: "FILE2345", ItemType: "attachment"}, {Key: "BOOK2345", ItemType: "book", Citation: "Doe"}})
	if len(got) != 1 || got[0].Key != "BOOK2345" {
		t.Fatalf("bibliography = %+v, want the book only", got)
	}
}
