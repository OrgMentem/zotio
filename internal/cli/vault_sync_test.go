// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/store"
)

func seedVaultStore(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":1,"data":{"key":"K1","itemType":"journalArticle","title":"Attention Is All You Need","citationKey":"vaswani2017","abstractNote":"We propose the Transformer.","date":"2017-06-12","DOI":"10.5555/attn","url":"https://arxiv.org/abs/1706.03762","collections":["COL1"],"creators":[{"firstName":"Ashish","lastName":"Vaswani","creatorType":"author"}]}}`),
		json.RawMessage(`{"key":"ATT1","version":1,"data":{"key":"ATT1","itemType":"attachment","parentItem":"K1","contentType":"application/pdf"}}`),
		json.RawMessage(`{"key":"AN1","version":1,"data":{"key":"AN1","itemType":"annotation","parentItem":"ATT1","annotationText":"the dominant models","annotationComment":"key claim","annotationPageLabel":"5"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_ = db.Close()
}

// A vault note's filename comes from the citekey, so losing a colon-tight
// pinned key is not a blank frontmatter field: vaultFilename falls back to the
// raw Zotero item key, which renames every note in a Zotero-pinned library and
// is the collision damage `library health --for vault` exists to predict.
// Both Extra spellings are asserted so the fix cannot be a swap.
func TestVaultItemMetaResolvesBothExtraCiteKeySpellingsIntoFilename(t *testing.T) {
	tests := []struct {
		name  string
		extra string
		want  string
	}{
		{name: "colon-tight", extra: "Citation Key:tight2023", want: "tight2023"},
		{name: "spaced", extra: "Citation Key: spaced2023", want: "spaced2023"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{
				"key": "ITEMKEY01",
				"data": map[string]any{
					"key":      "ITEMKEY01",
					"itemType": "journalArticle",
					"title":    "Tight Pinned Key",
					"extra":    "prior note\n" + tc.extra,
				},
			})
			if err != nil {
				t.Fatalf("marshal item: %v", err)
			}
			meta := vaultItemMeta(raw)
			if meta.CiteKey != tc.want {
				t.Errorf("vaultItemMeta CiteKey = %q, want %q", meta.CiteKey, tc.want)
			}
			if got, want := vaultFilename(meta), tc.want+".md"; got != want {
				t.Fatalf("vaultFilename = %q, want %q (falling back to the item key renames the note)", got, want)
			}
		})
	}
}

func runVaultSync(t *testing.T, flags *rootFlags, args []string) string {
	t.Helper()
	cmd := newVaultSyncCmd(flags)
	cmd.SetArgs(args)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("vault sync %v: %v", args, err)
	}
	return out.String()
}

func TestVaultSyncSameDirectoryReturnsBusyWhileDryRunRemainsAvailable(t *testing.T) {
	seedVaultStore(t)
	vault := filepath.Join(t.TempDir(), "vault")
	started, release := blockFirstVaultSyncAfterLock(t)

	first := startVaultSyncForLockTest(&rootFlags{yes: true, maxChanges: -1, allowDestructive: true}, []string{"--vault", vault})
	waitForVaultLock(t, started)

	second := newVaultSyncCmd(&rootFlags{yes: true, maxChanges: -1, allowDestructive: true})
	second.SilenceErrors, second.SilenceUsage = true, true
	second.SetArgs([]string{"--vault", vault})
	if err := second.Execute(); err == nil || ExitCode(err) != 9 {
		t.Fatalf("second sync error = %v, exit = %d; want busy precondition exit 9", err, ExitCode(err))
	}

	dryRun := startVaultSyncForLockTest(&rootFlags{dryRun: true, maxChanges: -1, allowDestructive: true}, []string{"--vault", vault})
	select {
	case err := <-dryRun:
		if err != nil {
			t.Fatalf("dry-run sync while writer held: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("dry-run sync blocked behind vault writer")
	}

	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first sync: %v", err)
	}
}

func TestVaultSyncBlocksOtherLiveVaultTransactions(t *testing.T) {
	seedVaultStore(t)
	vault := filepath.Join(t.TempDir(), "vault")
	started, release := blockFirstVaultSyncAfterLock(t)
	first := startVaultSyncForLockTest(&rootFlags{yes: true, maxChanges: -1, allowDestructive: true}, []string{"--vault", vault})
	waitForVaultLock(t, started)

	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
		args []string
	}{
		// push, pull, and resolve only take the vault lock when applying, so
		// they must be --yes here to contend for it.
		{name: "push", cmd: newVaultPushCmd(&rootFlags{yes: true, maxChanges: -1, allowDestructive: true}), args: []string{"--vault", vault}},
		{name: "pull", cmd: newVaultPullCmd(&rootFlags{yes: true, maxChanges: -1, allowDestructive: true}), args: []string{"--vault", vault}},
		{name: "resolve", cmd: newVaultResolveCmd(&rootFlags{yes: true, maxChanges: -1, allowDestructive: true}), args: []string{"K1", "--keep-vault", "--vault", vault}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.cmd.SilenceErrors, tc.cmd.SilenceUsage = true, true
			tc.cmd.SetArgs(tc.args)
			if err := tc.cmd.Execute(); err == nil || ExitCode(err) != 9 {
				t.Fatalf("%s error = %v, exit = %d; want busy precondition exit 9", tc.name, err, ExitCode(err))
			}
		})
	}

	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first sync: %v", err)
	}
}

func TestVaultSyncDifferentDirectoriesRunConcurrently(t *testing.T) {
	seedVaultStore(t)
	started, release := blockFirstVaultSyncAfterLock(t)

	first := startVaultSyncForLockTest(&rootFlags{yes: true, maxChanges: -1, allowDestructive: true}, []string{"--vault", filepath.Join(t.TempDir(), "first")})
	waitForVaultLock(t, started)
	second := startVaultSyncForLockTest(&rootFlags{yes: true, maxChanges: -1, allowDestructive: true}, []string{"--vault", filepath.Join(t.TempDir(), "second")})
	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("second vault sync: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("different vault directory blocked behind first writer")
	}

	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first vault sync: %v", err)
	}
}

func TestVaultSyncDifferentConfigsSameDirectoryConflict(t *testing.T) {
	seedVaultStore(t)
	vault := filepath.Join(t.TempDir(), "vault")
	configA := filepath.Join(t.TempDir(), "one.toml")
	configB := filepath.Join(t.TempDir(), "two.toml")
	writeFile(t, configA, fmt.Sprintf("[vault]\nroot = %q\n", vault))
	writeFile(t, configB, fmt.Sprintf("[vault]\nroot = %q\n", vault))
	started, release := blockFirstVaultSyncAfterLock(t)

	first := startVaultSyncForLockTest(&rootFlags{configPath: configA, yes: true, maxChanges: -1, allowDestructive: true}, nil)
	waitForVaultLock(t, started)
	second := newVaultSyncCmd(&rootFlags{configPath: configB, yes: true, maxChanges: -1, allowDestructive: true})
	second.SilenceErrors, second.SilenceUsage = true, true
	if err := second.Execute(); err == nil || ExitCode(err) != 9 {
		t.Fatalf("second config sync error = %v, exit = %d; want busy precondition exit 9", err, ExitCode(err))
	}

	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first config sync: %v", err)
	}
}

func startVaultSyncForLockTest(flags *rootFlags, args []string) <-chan error {
	cmd := newVaultSyncCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs(args)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()
	return done
}

func blockFirstVaultSyncAfterLock(t *testing.T) (<-chan struct{}, chan<- struct{}) {
	t.Helper()
	started := make(chan struct{})
	release := make(chan struct{})
	oldHook := vaultSyncAfterLock
	var mu sync.Mutex
	first := true
	vaultSyncAfterLock = func() {
		mu.Lock()
		block := first
		first = false
		mu.Unlock()
		if block {
			close(started)
			<-release
		}
	}
	t.Cleanup(func() { vaultSyncAfterLock = oldHook })
	return started, release
}

func waitForVaultLock(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("vault sync did not acquire its output lock")
	}
}

func TestVaultSyncCreatesObsidianNote(t *testing.T) {
	seedVaultStore(t)
	vault := filepath.Join(t.TempDir(), "vault")

	out := runVaultSync(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, []string{"--vault", vault})
	var report struct {
		Counts  map[string]int `json:"counts"`
		Results []vaultSyncResult
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode report %q: %v", out, err)
	}
	if report.Counts["created"] != 1 {
		t.Fatalf("created = %d, want 1 (attachment/annotation excluded)", report.Counts["created"])
	}

	body, err := os.ReadFile(filepath.Join(vault, "vaswani2017.md"))
	if err != nil {
		t.Fatalf("note not written: %v", err)
	}
	s := string(body)
	for _, want := range []string{
		"citekey: vaswani2017",
		"title: Attention Is All You Need",
		`zotero: "zotero://select/library/items/K1"`,
		"the dominant models",
		"zotero://open-pdf/library/items/ATT1?annotation=AN1",
		"p. 5",
		"Note: key claim",
		vaultAnnBegin,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("note missing %q\n---\n%s", want, s)
		}
	}
}

func TestVaultZoteroLinksEscapeKeys(t *testing.T) {
	if got, want := zoteroSelectLinkIn("", "K/1?x#frag"), "zotero://select/library/items/K%2F1%3Fx%23frag"; got != want {
		t.Fatalf("zoteroSelectLinkIn escaped key = %q, want %q", got, want)
	}
	if got, want := zoteroOpenPDFLink("", "ATT/1?x", "ANN 1&frag"), "zotero://open-pdf/library/items/ATT%2F1%3Fx?annotation=ANN+1%26frag"; got != want {
		t.Fatalf("zoteroOpenPDFLink escaped key/query = %q, want %q", got, want)
	}
}

func TestVaultSyncIdempotent(t *testing.T) {
	seedVaultStore(t)
	vault := filepath.Join(t.TempDir(), "vault")

	runVaultSync(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, []string{"--vault", vault})
	first, _ := os.ReadFile(filepath.Join(vault, "vaswani2017.md"))

	out := runVaultSync(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, []string{"--vault", vault})
	var report struct {
		Counts map[string]int `json:"counts"`
	}
	_ = json.Unmarshal([]byte(out), &report)
	if report.Counts["unchanged"] != 1 || report.Counts["created"] != 0 || report.Counts["updated"] != 0 {
		t.Errorf("second run = %+v, want unchanged=1", report)
	}
	second, _ := os.ReadFile(filepath.Join(vault, "vaswani2017.md"))
	if !bytes.Equal(first, second) {
		t.Errorf("note changed on idempotent re-run")
	}
}

func TestVaultSyncDryRunWritesNothing(t *testing.T) {
	seedVaultStore(t)
	vault := filepath.Join(t.TempDir(), "vault")

	out := runVaultSync(t, &rootFlags{asJSON: true, dryRun: true, maxChanges: -1, allowDestructive: true}, []string{"--vault", vault})
	var report struct {
		Counts map[string]int `json:"counts"`
		DryRun bool           `json:"dry_run"`
	}
	_ = json.Unmarshal([]byte(out), &report)
	if !report.DryRun || report.Counts["would_create"] != 1 {
		t.Errorf("dry-run report = %+v, want dry_run + would_create=1", report)
	}
	if _, err := os.Stat(filepath.Join(vault, "vaswani2017.md")); !os.IsNotExist(err) {
		t.Errorf("dry-run wrote a file")
	}
}

// TestVaultSyncPreviewsWithoutWriting proves the new default gate: neither a
// bare invocation nor --agent applies a write. Both must report a preview and
// leave the output directory untouched -- not just empty, but never created.
func TestVaultSyncPreviewsWithoutWriting(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags rootFlags
	}{
		{name: "bare", flags: rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}},
		{name: "agent", flags: rootFlags{asJSON: true, agent: true, maxChanges: -1, allowDestructive: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedVaultStore(t)
			vault := filepath.Join(t.TempDir(), "vault")

			flags := tc.flags
			out := runVaultSync(t, &flags, []string{"--vault", vault})
			var report struct {
				Counts  map[string]int `json:"counts"`
				DryRun  bool           `json:"dry_run"`
				Preview bool           `json:"preview"`
			}
			if err := json.Unmarshal([]byte(out), &report); err != nil {
				t.Fatalf("decode report %q: %v", out, err)
			}
			if !report.Preview || report.DryRun || report.Counts["would_create"] != 1 {
				t.Errorf("%s report = %+v, want preview + dry_run=false + would_create=1", tc.name, report)
			}
			if _, err := os.Stat(vault); !os.IsNotExist(err) {
				t.Errorf("%s: preview created the vault directory", tc.name)
			}
		})
	}
}

// TestMergeObsidianPreservesUserContent is the critical no-clobber test: a
// user's extra frontmatter keys and prose survive a sync; only managed keys and
// the fenced annotation block change.
func TestMergeObsidianPreservesUserContent(t *testing.T) {
	existing := strings.Join([]string{
		"---",
		"title: Old Title",
		"status: reading",
		"tags:",
		"  - mytag",
		"citekey: oldkey",
		"---",
		"",
		"# Old Title",
		"",
		"My own synthesis prose.",
		"",
		"## Notes",
		"",
		"Important user notes.",
		"",
	}, "\n")

	meta := vaultMeta{
		Key: "K1", CiteKey: "vaswani2017", Title: "New Title",
		Authors: []string{"Vaswani, Ashish"}, Year: "2017",
		ItemType: "journalArticle", DOI: "10.1", URL: "https://x", Collections: []string{"C1"},
	}
	annBlock := renderAnnotationBlockIn("library", []annotationSummary{
		{Key: "AN1", ParentItem: "ATT1", Text: "hl", Comment: "c", Page: "3"},
	})
	merged, _ := mergeObsidianNote(existing, meta, managedObsidianFrontmatter(meta), annBlock)

	// Managed keys updated.
	if !strings.Contains(merged, "title: New Title") || !strings.Contains(merged, "citekey: vaswani2017") {
		t.Errorf("managed keys not updated:\n%s", merged)
	}
	// User keys + prose preserved.
	for _, want := range []string{"status: reading", "  - mytag", "My own synthesis prose.", "Important user notes."} {
		if !strings.Contains(merged, want) {
			t.Errorf("clobbered user content %q:\n%s", want, merged)
		}
	}
	// Annotation block materialized with backlink.
	if !strings.Contains(merged, vaultAnnBegin) || !strings.Contains(merged, "zotero://open-pdf/library/items/ATT1?annotation=AN1") {
		t.Errorf("annotation block/backlink missing:\n%s", merged)
	}
	// Old title value gone from frontmatter (replaced, not duplicated).
	if strings.Contains(merged, "title: Old Title") {
		t.Errorf("old managed value not replaced:\n%s", merged)
	}
}

func TestMergeObsidianReplacesExistingBlock(t *testing.T) {
	existing := strings.Join([]string{
		"---", "title: T", "---", "",
		"## Annotations", "",
		vaultAnnBegin, "- stale annotation", vaultAnnEnd,
		"", "## Notes", "kept",
	}, "\n")
	annBlock := renderAnnotationBlockIn("library", []annotationSummary{{Key: "A2", ParentItem: "P2", Text: "fresh", Page: "9"}})
	m := vaultMeta{Key: "K", Title: "T"}
	merged, _ := mergeObsidianNote(existing, m, managedObsidianFrontmatter(m), annBlock)
	if strings.Contains(merged, "stale annotation") {
		t.Errorf("stale annotation not replaced:\n%s", merged)
	}
	if !strings.Contains(merged, "fresh") || !strings.Contains(merged, "kept") {
		t.Errorf("fresh annotation or user content missing:\n%s", merged)
	}
	if strings.Count(merged, vaultAnnBegin) != 1 {
		t.Errorf("annotation block duplicated:\n%s", merged)
	}
}

func TestMergeObsidianCRLFFrontmatterParsesAndStaysIdempotent(t *testing.T) {
	existing := strings.Join([]string{
		"---",
		"zotero_key: K1",
		"status: reading",
		"---",
		"",
		"# Old Title",
		"",
		"## Annotations",
		"",
		vaultAnnBegin,
		"- stale annotation",
		vaultAnnEnd,
		"",
		"## Notes",
		vaultNotesBegin,
		"kept",
		vaultNotesEnd,
		"",
	}, "\r\n")

	fmLines, body, has := splitObsidianFrontmatter(existing)
	if !has {
		t.Fatalf("CRLF frontmatter not detected")
	}
	if len(fmLines) != 2 {
		t.Fatalf("frontmatter lines = %d, want 2: %#v", len(fmLines), fmLines)
	}
	if got := frontmatterKeyValue(existing, "zotero_key"); got != "K1" {
		t.Fatalf("zotero_key = %q, want K1", got)
	}
	if !strings.Contains(body, "\r\n## Annotations\r\n") {
		t.Fatalf("body did not preserve CRLF prose region: %q", body)
	}

	meta := vaultMeta{Key: "K1", CiteKey: "vaswani2017", Title: "New Title"}
	annBlock := renderAnnotationBlockIn("library", []annotationSummary{{Key: "AN1", ParentItem: "ATT1", Text: "fresh", Page: "5"}})
	first, _ := mergeObsidianNote(existing, meta, managedObsidianFrontmatter(meta), annBlock)
	second, _ := mergeObsidianNote(first, meta, managedObsidianFrontmatter(meta), annBlock)

	if first != second {
		t.Fatalf("CRLF note changed on second merge\nfirst:\n%s\nsecond:\n%s", first, second)
	}
	if strings.Count(second, vaultAnnBegin) != 1 || strings.Count(second, vaultAnnEnd) != 1 {
		t.Fatalf("annotation region duplicated after second merge:\n%s", second)
	}
	if strings.Count(second, "zotero_key:") != 1 {
		t.Fatalf("zotero_key duplicated after second merge:\n%s", second)
	}
	if !strings.Contains(second, "status: reading\r\n") {
		t.Fatalf("user frontmatter line ending was not preserved:\n%s", second)
	}
}

func TestSplitObsidianFrontmatterLFUnchanged(t *testing.T) {
	existing := strings.Join([]string{
		"---",
		"title: T",
		"zotero_key: K1",
		"tags:",
		"  - mytag",
		"---",
		"",
		"# T",
		"",
		"Body.",
		"",
	}, "\n")

	fmLines, body, has := splitObsidianFrontmatter(existing)
	if !has {
		t.Fatalf("LF frontmatter not detected")
	}
	wantFM := strings.Join([]string{"title: T", "zotero_key: K1", "tags:", "  - mytag"}, "\n")
	if got := strings.Join(fmLines, "\n"); got != wantFM {
		t.Fatalf("frontmatter lines = %q, want %q", got, wantFM)
	}
	wantBody := "# T\n\nBody.\n"
	if body != wantBody {
		t.Fatalf("body = %q, want %q", body, wantBody)
	}
	if got := frontmatterKeyValue(existing, "zotero_key"); got != "K1" {
		t.Fatalf("LF zotero_key = %q, want K1", got)
	}
}

func TestVaultSyncLogseqCreate(t *testing.T) {
	seedVaultStore(t)
	vault := filepath.Join(t.TempDir(), "vault")
	runVaultSync(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, []string{"--vault", vault, "--format", "logseq"})

	body, err := os.ReadFile(filepath.Join(vault, "vaswani2017.md"))
	if err != nil {
		t.Fatalf("logseq note not written: %v", err)
	}
	s := string(body)
	for _, want := range []string{"citekey:: vaswani2017", "zotero:: zotero://select/library/items/K1", vaultAnnBegin} {
		if !strings.Contains(s, want) {
			t.Errorf("logseq note missing %q\n%s", want, s)
		}
	}
}

func TestVaultSyncLogseqIdempotent(t *testing.T) {
	seedVaultStore(t)
	vault := filepath.Join(t.TempDir(), "vault")
	runVaultSync(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, []string{"--vault", vault, "--format", "logseq"})

	out := runVaultSync(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, []string{"--vault", vault, "--format", "logseq"})
	var report struct {
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if report.Counts["created"] != 0 || report.Counts["updated"] != 0 || report.Counts["unchanged"] != 1 {
		t.Fatalf("second Logseq sync = %+v, want one unchanged note", report)
	}
	entries, err := os.ReadDir(vault)
	if err != nil {
		t.Fatalf("read vault: %v", err)
	}
	var notes []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".md") {
			notes = append(notes, entry.Name())
		}
	}
	if len(notes) != 1 || notes[0] != "vaswani2017.md" {
		t.Fatalf("Logseq notes = %v, want [vaswani2017.md]", notes)
	}
}

func TestVaultSyncReportFailsForIssues(t *testing.T) {
	for _, tc := range []struct {
		name     string
		results  []vaultSyncResult
		wantExit int
	}{
		{"failed alone", []vaultSyncResult{{File: "note.md", Status: "failed"}}, 1},
		{"file_busy alone", []vaultSyncResult{{File: "note.md", Status: "file_busy"}}, 1},
		{"failed with applied", []vaultSyncResult{{File: "a.md", Status: "created"}, {File: "b.md", Status: "failed"}}, 13},
		{"file_busy with applied", []vaultSyncResult{{File: "a.md", Status: "updated"}, {File: "b.md", Status: "file_busy"}}, 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newVaultSyncCmd(&rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true})
			var out bytes.Buffer
			cmd.SetOut(&out)

			err := printVaultSyncReport(cmd, tc.results, "vault", "obsidian", &rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true})
			if code := ExitCode(err); code != tc.wantExit {
				t.Fatalf("exit code = %d, want %d (err=%v)", code, tc.wantExit, err)
			}
			if !strings.Contains(out.String(), tc.results[len(tc.results)-1].Status) {
				t.Fatalf("report did not render the issue status: %s", out.String())
			}
		})
	}
}

func TestSanitizeVaultFilename(t *testing.T) {
	cases := map[string]string{
		"vaswani2017":     "vaswani2017",
		"a/b:c*d?":        "a-b-c-d",
		"  spaced  ":      "spaced",
		"":                "untitled",
		"...":             "untitled",
		`..\..\evil`:      "evil",
		`a\b`:             "a-b",
		`a<b>c|d"e`:       "a-b-c-d-e",
		"a\x01b\x1fc":     "a-b-c",
		"../../etc/hosts": "etc-hosts",
	}
	for in, want := range cases {
		if got := sanitizeVaultFilename(in); got != want {
			t.Errorf("sanitizeVaultFilename(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestVaultSyncRequiresOut(t *testing.T) {
	seedVaultStore(t)
	cmd := newVaultSyncCmd(&rootFlags{maxChanges: -1, allowDestructive: true})
	cmd.SetArgs(nil)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	if err := cmd.Execute(); err == nil {
		t.Error("expected error when --vault is missing")
	}
}

func TestScanVaultIndexMissingDirStillSucceedsSilently(t *testing.T) {
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "does-not-exist-12345")
	idx, err := scanVaultIndex(missing, "")
	if err != nil {
		t.Fatalf("missing outDir should succeed, got err: %v", err)
	}
	if len(idx.byKey) != 0 || len(idx.byFile) != 0 {
		t.Fatalf("missing dir should yield empty index, got %+v", idx)
	}
}

func TestScanVaultIndexNonENOENTErrorSurfaces(t *testing.T) {
	tmp := t.TempDir()
	// Use a regular file where a directory is expected: ReadDir returns
	// "not a directory" (ENOTDIR), not ENOENT. The fixed scanVaultIndex
	// must surface this, while the old code silently returned an empty index.
	filePath := filepath.Join(tmp, "not-a-dir")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}
	_, err := scanVaultIndex(filePath, "")
	if err == nil {
		t.Fatalf("expected error for non-directory vault path, got nil (empty index would hide a duplicate)")
	}
	if !strings.Contains(err.Error(), "reading vault dir") {
		t.Fatalf("error should name the cause, got: %v", err)
	}
}

// seedVaultScopeStore seeds three literature items across a collection, a tag
// and an item type so every combination the three bespoke filters can express
// stays reachable.
func seedVaultScopeStore(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "scope.toml"))
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"V1","version":1,"data":{"key":"V1","itemType":"journalArticle","title":"Alpha","citationKey":"alpha2020","collections":["CLVAB234"],"tags":[{"tag":"AI"}]}}`),
		json.RawMessage(`{"key":"V2","version":1,"data":{"key":"V2","itemType":"book","title":"Beta","citationKey":"beta2021","collections":["CLVAB234"]}}`),
		json.RawMessage(`{"key":"V3","version":1,"data":{"key":"V3","itemType":"journalArticle","title":"Gamma","citationKey":"gamma2022","tags":[{"tag":"AI"}]}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_ = db.Close()
}

func vaultSyncNoteNames(t *testing.T, report string) map[string]bool {
	t.Helper()
	var decoded struct {
		Results []vaultSyncResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(report), &decoded); err != nil {
		t.Fatalf("decode vault sync report %q: %v", report, err)
	}
	names := make(map[string]bool, len(decoded.Results))
	for _, res := range decoded.Results {
		names[res.File] = true
	}
	return names
}

// --collection lowers to --scope collection:KEY, so the preview must classify
// exactly the same notes under either spelling.
func TestVaultSyncScopeCollectionMatchesCollectionFlag(t *testing.T) {
	seedVaultScopeStore(t)
	vault := filepath.Join(t.TempDir(), "vault")
	flags := &rootFlags{asJSON: true, maxChanges: -1}

	viaFlag := vaultSyncNoteNames(t, runVaultSync(t, flags, []string{"--vault", vault, "--collection", "CLVAB234"}))
	viaScope := vaultSyncNoteNames(t, runVaultSync(t, flags, []string{"--vault", vault, "--scope", "collection:CLVAB234"}))
	if len(viaFlag) != 2 {
		t.Fatalf("--collection classified %v, want the two collection members", viaFlag)
	}
	if !reflect.DeepEqual(viaFlag, viaScope) {
		t.Fatalf("--collection classified %v, --scope collection: classified %v", viaFlag, viaScope)
	}
}

// The three bespoke filters combined before --scope existed and must keep
// combining: --scope is refused alongside them rather than replacing the
// conjunction, so no existing script changes meaning.
func TestVaultSyncBespokeFiltersStillCombine(t *testing.T) {
	seedVaultScopeStore(t)
	vault := filepath.Join(t.TempDir(), "vault")
	flags := &rootFlags{asJSON: true, maxChanges: -1}

	names := vaultSyncNoteNames(t, runVaultSync(t, flags, []string{
		"--vault", vault,
		"--collection", "CLVAB234",
		"--tag", "AI",
		"--item-type", "journalArticle",
	}))
	// Only V1 is in CLVAB234 and tagged AI and a journalArticle. V2 fails tag and
	// type, V3 fails the collection.
	if len(names) != 1 || !names["alpha2020.md"] {
		t.Fatalf("combined filters classified %v, want only alpha2020.md", names)
	}
}

// A single scope expression cannot express "collection AND tag AND type". The
// refusal is explicit so the conjunction is never silently narrowed to one arm.
func TestVaultSyncScopeRefusesUnreconcilableFilters(t *testing.T) {
	seedVaultScopeStore(t)
	vault := filepath.Join(t.TempDir(), "vault")

	run := func(args ...string) error {
		cmd := newVaultSyncCmd(&rootFlags{asJSON: true, maxChanges: -1})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(args)
		return cmd.Execute()
	}

	// --item-type has no arm in the grammar at all, so no expression could ever
	// agree with it.
	err := run("--vault", vault, "--scope", "collection:CLVAB234", "--item-type", "journalArticle")
	if err == nil {
		t.Fatal("--scope with --item-type was accepted")
	}
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "--item-type") {
		t.Fatalf("error = %v (exit %d), want a usage refusal naming --item-type", err, ExitCode(err))
	}

	// --tag does have an arm, so this is a disagreement rather than a missing
	// spelling, and it says so.
	err = run("--vault", vault, "--scope", "collection:CLVAB234", "--tag", "AI")
	if err == nil {
		t.Fatal("--scope with a different --tag cohort was accepted")
	}
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "disagree") {
		t.Fatalf("error = %v (exit %d), want a usage refusal naming the disagreement", err, ExitCode(err))
	}

	if err := run("--vault", vault, "--scope", "tag:AI", "--tag", "AI"); err != nil {
		t.Fatalf("agreeing --scope/--tag was refused: %v", err)
	}
}

// The cohort filter runs after the query, so --limit has to be applied after it
// as well; a SQL LIMIT would spend the budget on out-of-cohort rows.
func TestVaultSyncScopeAppliesLimitAfterCohortFilter(t *testing.T) {
	seedVaultScopeStore(t)
	vault := filepath.Join(t.TempDir(), "vault")
	flags := &rootFlags{asJSON: true, maxChanges: -1}

	names := vaultSyncNoteNames(t, runVaultSync(t, flags, []string{"--vault", vault, "--scope", "collection:CLVAB234", "--limit", "1"}))
	if len(names) != 1 {
		t.Fatalf("limited cohort classified %v, want exactly one note", names)
	}
	if !names["alpha2020.md"] && !names["beta2021.md"] {
		t.Fatalf("limited cohort classified %v, want a CLVAB234 member", names)
	}
}

// A missing local mirror is a precondition, not an empty vault: success (exit
// 0 with an instruction string and no JSON report) lets automation treat a
// first-run/scheduled sync as completed publication with no notes on disk.
func TestVaultSyncMissingMirrorIsPreconditionError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTIO_DEMO", "")
	t.Setenv("ZOTERO_HOME", "")
	t.Setenv("ZOTERO_DATA_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	vault := filepath.Join(t.TempDir(), "vault")
	cmd := newVaultSyncCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--vault", vault})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("vault sync with no mirror succeeded, want a precondition error so automation cannot mistake it for publication")
	}
	if code := ExitCode(err); code != 9 {
		t.Fatalf("ExitCode(err) = %d (%v), want 9 (precondition)", code, err)
	}
	if !strings.Contains(err.Error(), "zotio sync") {
		t.Fatalf("err = %v, want the sync remediation", err)
	}
	if _, statErr := os.Stat(vault); !os.IsNotExist(statErr) {
		t.Fatalf("vault dir exists after a missing-mirror run (stat err %v); no notes may be published without a store", statErr)
	}
}

// An unreadable managed note must fail the sync, not vanish from the index: if
// its citation key changed since it was named, the absent identity resolves to
// the new filename and --yes publishes a duplicate, orphaning the unreadable
// original and its user edits while reporting success.
func TestScanVaultIndexUnreadableNoteSurfacesError(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target-dir")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	// A .md symlink to a directory is listed as a file entry but always fails
	// os.ReadFile, deterministically on every platform and user (unlike a
	// chmod-based unreadable fixture, which root can still read).
	link := filepath.Join(dir, "oldcite.md")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink note: %v", err)
	}
	_, err := scanVaultIndex(dir, "")
	if err == nil {
		t.Fatal("scanVaultIndex skipped an unreadable note, want an error so no new note is published over it")
	}
	if !strings.Contains(err.Error(), "oldcite.md") {
		t.Fatalf("err = %v, want it to name the unreadable note", err)
	}
}

// syncVaultRun runs one applying sync and returns its report and error.
func syncVaultRun(t *testing.T, args ...string) (vaultSyncJSON, error) {
	t.Helper()
	out, err := vltRun(t, newVaultSyncCmd, rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, args...)
	var report vaultSyncJSON
	if jerr := json.Unmarshal([]byte(out), &report); jerr != nil {
		t.Fatalf("decode sync report %q: %v (run err %v)", out, jerr, err)
	}
	return report, err
}

func TestVaultSyncKeepsUserProperties(t *testing.T) {
	seedVaultStore(t)
	vault := t.TempDir()
	runVaultSync(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, []string{"--vault", vault})
	path := filepath.Join(vault, "vaswani2017.md")

	// Each block follows a managed key, where it used to be taken for part of
	// that key's value and dropped with it.
	blocks := []string{
		"reading status: done\n",
		"año: 2020\n",
		"\"my: key\": quoted\n",
		"'it''s': quoted\n",
		"dotted.key: v\n",
		"-dashed: v\n",
		"# a user comment\n\n",
		"summary: |\n  line one\n\n  zotero: not a key\n",
		"ärger list:\n- eins\n- zwei\n",
	}
	note := readNote(t, path)
	for i, block := range blocks {
		managed := []string{"title:", "authors:", "year:", "itemType:", "DOI:", "url:", "citekey:", "zotero_key:", "collections:"}[i]
		at := strings.Index(note, "\n"+managed) + 1
		end := at + strings.Index(note[at:], "\n") + 1
		for strings.HasPrefix(note[end:], "  ") {
			end += strings.Index(note[end:], "\n") + 1
		}
		note = note[:end] + block + note[end:]
	}
	note = strings.Replace(note, "title: Attention Is All You Need", `"title": stale`, 1)
	writeFile(t, path, note)

	if _, err := syncVaultRun(t, "--vault", vault); err != nil {
		t.Fatalf("sync: %v", err)
	}
	got := readNote(t, path)
	for _, block := range blocks {
		if !strings.Contains(got, block) {
			t.Errorf("sync lost user frontmatter %q\n%s", block, got)
		}
	}
	if strings.Contains(got, "stale") || strings.Count(got, "title: ") != 1 {
		t.Errorf("quoted managed key not replaced once:\n%s", got)
	}
	report, err := syncVaultRun(t, "--vault", vault)
	if err != nil || report.Counts["unchanged"] != 1 {
		t.Errorf("repeat sync = %+v, %v; want unchanged", report, err)
	}
}

func TestVaultSyncLogseqKeepsUserProperties(t *testing.T) {
	seedVaultStore(t)
	vault := t.TempDir()
	args := []string{"--vault", vault, "--format", "logseq"}
	runVaultSync(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, args)
	path := filepath.Join(vault, "vaswani2017.md")
	user := "año:: 2020\nreading.list:: yes\n"
	writeFile(t, path, user+readNote(t, path))

	report, err := syncVaultRun(t, args...)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	got := readNote(t, path)
	if len(report.Results) != 1 || report.Results[0].File != "vaswani2017.md" {
		t.Fatalf("sync = %+v, want the same note", report.Results)
	}
	if !strings.HasPrefix(got, user) || strings.Count(got, "zotero-key:: ") != 1 {
		t.Errorf("user properties moved or managed ones duplicated:\n%s", got)
	}
}

// A damaged annotation marker pair leaves no byte range that is safe to
// replace or append beside, so the note must not change on any run.
func TestVaultSyncDamagedAnnotationMarkersLeaveNoteAlone(t *testing.T) {
	for _, format := range []string{"obsidian", "logseq"} {
		for name, damage := range map[string]func(string) string{
			"end lost":   func(s string) string { return strings.Replace(s, vaultAnnEnd+"\n", "", 1) },
			"begin lost": func(s string) string { return strings.Replace(s, vaultAnnBegin+"\n", "", 1) },
			"end moved below notes": func(s string) string {
				return strings.Replace(s, vaultAnnEnd+"\n", "", 1) + vaultAnnEnd + "\n"
			},
			"markers share a line": func(s string) string {
				return strings.NewReplacer(vaultAnnBegin, "- "+vaultAnnBegin, vaultAnnEnd, "- "+vaultAnnEnd).Replace(s)
			},
			"block duplicated": func(s string) string { return s + "\n" + vaultAnnBegin + "\n" + vaultAnnEnd + "\n" },
		} {
			t.Run(format+"/"+name, func(t *testing.T) {
				seedVaultStore(t)
				vault := t.TempDir()
				args := []string{"--vault", vault, "--format", format}
				runVaultSync(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, args)
				path := filepath.Join(vault, "vaswani2017.md")
				setVaultNotesRegion(t, path, "my own notes")
				damaged := damage(readNote(t, path))
				writeFile(t, path, damaged)

				for run := 1; run <= 2; run++ {
					report, err := syncVaultRun(t, args...)
					if err == nil || len(report.Results) != 1 || report.Results[0].Status != "skipped" {
						t.Errorf("run %d = %+v, %v; want one skipped note", run, report.Results, err)
					}
					vltAssertUnchanged(t, path, []byte(damaged))
				}
			})
		}
	}
}

func TestVaultSyncCaseAndNormalisationCollidingCitekeys(t *testing.T) {
	for name, pair := range map[string][2]string{
		"case":          {"Smith2020", "smith2020"},
		"normalisation": {"G\u00f6del1931", "Go\u0308del1931"},
	} {
		t.Run(name, func(t *testing.T) {
			seedVaultLibraries(t, "42", []json.RawMessage{
				vaultLibraryItem(personalLibraryJSON, "AAAA1111", pair[0], "A first", ""),
				vaultLibraryItem(personalLibraryJSON, "BBBB2222", pair[1], "B second", ""),
			}, nil)
			vault := t.TempDir()
			report, err := syncVaultRun(t, "--vault", vault)
			if err != nil || report.Counts["created"] != 2 {
				t.Fatalf("first sync = %+v, %v; want two created notes", report.Results, err)
			}
			if got, want := report.Results[1].File, pair[1]+"--BBBB2222.md"; got != want {
				t.Errorf("second note = %q, want %q", got, want)
			}
		})
	}
}

func TestVaultSyncSymlinkedNoteDoesNotAbortRun(t *testing.T) {
	items := func(suffix string) []json.RawMessage {
		return []json.RawMessage{
			vaultLibraryItem(personalLibraryJSON, "AAAA1111", "a", "A"+suffix, ""),
			vaultLibraryItem(personalLibraryJSON, "BBBB2222", "b", "B"+suffix, ""),
		}
	}
	seedVaultLibraries(t, "42", items(""), nil)
	vault := t.TempDir()
	runVaultSync(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, []string{"--vault", vault})

	target := filepath.Join(t.TempDir(), "a.md")
	link := filepath.Join(vault, "a.md")
	if err := os.Rename(link, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	kept := readNote(t, target)
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.UpsertBatch("items", items(" renamed")); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	out, _ := vltRun(t, newVaultSyncCmd, rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}, "--vault", vault)
	var preview vaultSyncJSON
	if err := json.Unmarshal([]byte(out), &preview); err != nil {
		t.Fatalf("decode preview %q: %v", out, err)
	}
	applied, applyErr := syncVaultRun(t, "--vault", vault)
	if applyErr == nil {
		t.Error("apply with a refused note reported success")
	}
	for name, want := range map[string]struct {
		report vaultSyncJSON
		second string
	}{"preview": {preview, "would_update"}, "apply": {applied, "updated"}} {
		r := want.report.Results
		if len(r) != 2 || r[0].Status != "failed" || r[1].Status != want.second {
			t.Errorf("%s = %+v, want failed then %s", name, r, want.second)
		}
	}
	if got := readNote(t, filepath.Join(vault, "b.md")); !strings.Contains(got, "B renamed") {
		t.Errorf("note after the symlink was not synced:\n%s", got)
	}
	vltAssertUnchanged(t, target, []byte(kept))
}

// The library can come from base_url or the mirrored rows with no --group.
func TestVaultSyncGroupLibraryLinksWithoutGroupFlag(t *testing.T) {
	seedVaultLibraries(t, "42", []json.RawMessage{
		vaultLibraryItem(groupLibraryJSON, "AAAA1111", "a", "A", `{"dc:relation":"http://zotero.org/groups/77/items/ZZZZ9999"}`),
		json.RawMessage(`{"key":"ATT1","version":1,"data":{"key":"ATT1","itemType":"attachment","parentItem":"AAAA1111","contentType":"application/pdf"}}`),
		json.RawMessage(`{"key":"AN1","version":1,"data":{"key":"AN1","itemType":"annotation","parentItem":"ATT1","annotationText":"t"}}`),
	}, nil)
	for _, format := range []string{"obsidian", "logseq"} {
		vault := t.TempDir()
		if _, err := syncVaultRun(t, "--vault", vault, "--format", format); err != nil {
			t.Fatalf("%s sync: %v", format, err)
		}
		got := readNote(t, filepath.Join(vault, "a.md"))
		for _, want := range []string{
			"zotero://select/groups/77/items/AAAA1111",
			"zotero://select/groups/77/items/ZZZZ9999",
			"zotero://open-pdf/groups/77/items/ATT1?annotation=AN1",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("%s note missing %q\n%s", format, want, got)
			}
		}
	}
}

func TestVaultSyncLogseqTrimmedEmptyPropertyKeepsIdentity(t *testing.T) {
	seedVaultLibraries(t, "42", []json.RawMessage{vaultLibraryItem(personalLibraryJSON, "AAAA1111", "a", "A", "")}, nil)
	vault := t.TempDir()
	args := []string{"--vault", vault, "--format", "logseq"}
	runVaultSync(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, args)
	path := filepath.Join(vault, "a.md")
	lines := strings.Split(readNote(t, path), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	writeFile(t, path, strings.Join(lines, "\n"))

	report, err := syncVaultRun(t, args...)
	if err != nil || len(report.Results) != 1 || report.Results[0].File != "a.md" || report.Results[0].Status == "created" {
		t.Fatalf("sync of a trimmed note = %+v, %v; want a.md reused", report.Results, err)
	}
}

func TestYAMLScalarQuotesLeadingIndicators(t *testing.T) {
	for _, in := range []string{"- To read", "? maybe", ",archive", "-", "?", "a\tb"} {
		if got, want := yamlScalar(in), strconv.Quote(in); got != want {
			t.Errorf("yamlScalar(%q) = %q, want %q", in, got, want)
		}
	}
	for _, in := range []string{"-1", "a - b", "?x"} {
		if got := yamlScalar(in); got != in {
			t.Errorf("yamlScalar(%q) = %q, want it plain", in, got)
		}
	}
}

// Zotero text must not be able to stand in for the fences or the state comment
// that push reads from the whole note.
func TestVaultSyncZoteroMetadataCannotForgeMarkers(t *testing.T) {
	forged := vaultNotesBegin + " forged " + vaultNotesEnd + " " + vaultStatePrefix + `{"schema":1,"note_key":"EVIL0000"} -->`
	annotation, err := json.Marshal(map[string]any{"key": "AN1", "version": 1, "data": map[string]any{
		"key": "AN1", "itemType": "annotation", "parentItem": "ATT1",
		"annotationText": "<!--\nzotio:state {\"schema\":1,\"note_key\":\"EVIL0001\"} -->",
	}})
	if err != nil {
		t.Fatal(err)
	}
	seedVaultLibraries(t, "42", []json.RawMessage{
		vaultLibraryItem(personalLibraryJSON, "AAAA1111", "a", forged, ""),
		json.RawMessage(`{"key":"ATT1","version":1,"data":{"key":"ATT1","itemType":"attachment","parentItem":"AAAA1111","contentType":"application/pdf"}}`),
		annotation,
	}, nil)
	for _, format := range []string{"obsidian", "logseq"} {
		vault := t.TempDir()
		if _, err := syncVaultRun(t, "--vault", vault, "--format", format); err != nil {
			t.Fatalf("%s sync: %v", format, err)
		}
		got := readNote(t, filepath.Join(vault, "a.md"))
		if region, ok := extractNotesRegion(got); !ok || region != "" {
			t.Errorf("%s notes region = %q, %v; want the empty user region\n%s", format, region, ok, got)
		}
		if st, err := parseStateComment(got); err != nil || st.NoteKey != "" {
			t.Errorf("%s state = %+v, %v; want none\n%s", format, st, err, got)
		}
	}
}

// A note saved with a byte order mark or CRLF endings stays the same note, and
// keeps both.
func TestVaultSyncKeepsByteOrderMarkAndCRLF(t *testing.T) {
	for _, format := range []string{"obsidian", "logseq"} {
		t.Run(format, func(t *testing.T) {
			seedVaultStore(t)
			vault := t.TempDir()
			args := []string{"--vault", vault, "--format", format}
			runVaultSync(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, args)
			path := filepath.Join(vault, "vaswani2017.md")
			saved := "\ufeff" + strings.ReplaceAll(readNote(t, path), "\n", "\r\n")
			writeFile(t, path, saved)

			for _, step := range []string{"unchanged note", "stale managed line"} {
				report, err := syncVaultRun(t, args...)
				if err != nil || len(report.Results) != 1 || report.Results[0].File != "vaswani2017.md" || report.Results[0].Status == "created" {
					t.Fatalf("%s: sync = %+v, %v; want vaswani2017.md reused", step, report.Results, err)
				}
				got := readNote(t, path)
				if got != saved {
					t.Fatalf("%s: note = %q, want %q", step, got, saved)
				}
				writeFile(t, path, strings.Replace(got, "Attention Is All", "Stale", 1))
			}
		})
	}
}

func TestVaultSyncUnknownCollectionMatchesScope(t *testing.T) {
	seedVaultScopeStore(t)
	run := func(args ...string) error {
		cmd := newVaultSyncCmd(&rootFlags{asJSON: true, maxChanges: -1})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs(append([]string{"--vault", t.TempDir()}, args...))
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		return cmd.Execute()
	}
	scopeErr := run("--scope", "collection:ZZZZ2345")
	err := run("--collection", "ZZZZ2345")
	if scopeErr == nil || err == nil || ExitCode(err) != ExitCode(scopeErr) {
		t.Fatalf("--collection: error = %v; --scope: error = %v; want the same refusal", err, scopeErr)
	}
}

func TestVaultMirrorReadersRefuseLiveDataSource(t *testing.T) {
	seedVaultStore(t)
	for _, newCmd := range []func(*rootFlags) *cobra.Command{newVaultSyncCmd, newVaultAuditCmd} {
		cmd := newCmd(&rootFlags{asJSON: true, maxChanges: -1, dataSource: "live"})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs([]string{"--vault", t.TempDir()})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.Execute(); err == nil || ExitCode(err) != 2 {
			t.Errorf("%s: error = %v, want a usage error", cmd.Name(), err)
		}
	}
}
