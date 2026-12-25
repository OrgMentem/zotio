// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"zotio/internal/store"

	"github.com/spf13/cobra"
)

func seedVaultAuditStore(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"LIVE","version":7,"data":{"key":"LIVE","itemType":"journalArticle","title":"Live item"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_ = db.Close()
}

func TestVaultAuditReportsOrphanedManagedNote(t *testing.T) {
	seedVaultAuditStore(t)
	vaultDir := t.TempDir()
	writeFile(t, filepath.Join(vaultDir, "managed.md"), "---\nzotero_key: GHOST\n---\n\n## Notes\n"+
		vaultNotesBegin+"\nlocal notes\n"+vaultNotesEnd+"\n")
	writeFile(t, filepath.Join(vaultDir, "unmanaged.md"), "# My own note\n\nNo Zotero metadata here.\n")

	flags := &rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}
	cmd := newVaultCmd(flags)
	cmd.SetArgs([]string{"audit", "--vault", vaultDir})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("vault audit: %v", err)
	}

	var report struct {
		Scanned  int            `json:"scanned"`
		Managed  int            `json:"managed"`
		Counts   map[string]int `json:"counts"`
		Findings []Finding      `json:"findings"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode audit JSON: %v\n%s", err, out.String())
	}
	if report.Scanned != 2 {
		t.Fatalf("scanned = %d, want 2", report.Scanned)
	}
	if report.Managed < 1 {
		t.Fatalf("managed = %d, want at least 1", report.Managed)
	}
	if report.Counts[vaultAuditIssueOrphaned] != 1 {
		t.Fatalf("orphaned count = %d, want 1 (report=%+v)", report.Counts[vaultAuditIssueOrphaned], report)
	}
	for _, finding := range report.Findings {
		if finding.Kind == "vault_orphan" && finding.ItemKey == "GHOST" {
			return
		}
	}
	t.Fatalf("missing orphaned GHOST finding: %+v", report.Findings)
}

func TestVaultAuditReportsUnparseableStateComment(t *testing.T) {
	seedVaultAuditStore(t)
	vaultDir := t.TempDir()
	// Store LIVE at version 7; note claims NoteVersion 99 is ahead, but
	// the comment is truncated so it cannot be parsed — audit must not
	// silently treat it as fresh (NoteVersion 0) and miss the drift.
	body := "---\nzotero_key: LIVE\n---\n\n## Notes\n" + vaultNotesBegin + "\nnotes\n" + vaultNotesEnd + "\n" + vaultStatePrefix + "{invalid json" + " -->\n"
	writeFile(t, filepath.Join(vaultDir, "broken-state.md"), body)
	flags := &rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}
	cmd := newVaultCmd(flags)
	cmd.SetArgs([]string{"audit", "--vault", vaultDir})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("vault audit: %v", err)
	}
	var report struct {
		Counts   map[string]int `json:"counts"`
		Findings []Finding      `json:"findings"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode audit JSON: %v\n%s", err, out.String())
	}
	if report.Counts["unparseable_state"] != 1 {
		t.Fatalf("expected unparseable_state count = 1, got %v (findings=%+v)\n%s", report.Counts["unparseable_state"], report.Findings, out.String())
	}
	found := false
	for _, f := range report.Findings {
		if f.ItemKey == "LIVE" && f.Evidence["issue"] == "unparseable_state" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing unparseable_state finding for LIVE: %+v", report.Findings)
	}
}

// Stale detection compares the child note's store version with the note's own
// baseline. The parent item's version is an independent counter and must not
// drive it.
func TestVaultAuditStaleComparesChildNoteVersion(t *testing.T) {
	seedVaultAuditStore(t)
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	children := []json.RawMessage{
		json.RawMessage(`{"key":"NEWER001","version":9,"data":{"key":"NEWER001","itemType":"note","parentItem":"LIVE"}}`),
		json.RawMessage(`{"key":"SAME0001","version":3,"data":{"key":"SAME0001","itemType":"note","parentItem":"LIVE"}}`),
	}
	if _, _, err := db.UpsertBatch("items", children); err != nil {
		t.Fatalf("seed children: %v", err)
	}
	_ = db.Close()

	vaultDir := t.TempDir()
	note := func(noteKey string) string {
		return "---\nzotero_key: LIVE\n---\n\n## Notes\n" + vaultNotesBegin + "\nnotes\n" + vaultNotesEnd + "\n" +
			stateComment(pushState{Schema: noteStateSchema, NoteKey: noteKey, NoteVersion: 3}) + "\n"
	}
	// Parent LIVE is at version 7 > 3, so the old parent-vs-child comparison
	// flagged both notes.
	writeFile(t, filepath.Join(vaultDir, "advanced.md"), note("NEWER001"))
	writeFile(t, filepath.Join(vaultDir, "current.md"), note("SAME0001"))

	cmd := newVaultCmd(&rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true})
	cmd.SetArgs([]string{"audit", "--vault", vaultDir})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("vault audit: %v", err)
	}
	var report struct {
		Counts   map[string]int `json:"counts"`
		Findings []Finding      `json:"findings"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode audit JSON: %v\n%s", err, out.String())
	}
	if report.Counts[vaultAuditIssueStale] != 1 {
		t.Fatalf("stale count = %d, want 1 (only the note whose child advanced): %+v", report.Counts[vaultAuditIssueStale], report.Findings)
	}
	for _, f := range report.Findings {
		if f.Evidence["issue"] != vaultAuditIssueStale {
			continue
		}
		if f.Title != "advanced.md" {
			t.Fatalf("stale finding on %q, want advanced.md", f.Title)
		}
		// vault sync never reads the child note back, so only pull clears this.
		if f.RecommendedAction == nil || f.RecommendedAction.Command != "zotio vault pull" {
			t.Fatalf("stale action = %+v, want zotio vault pull", f.RecommendedAction)
		}
	}
}

// A shared vault can hold a file whose name carries terminal escapes.
func TestVaultReportsNeutraliseFileNames(t *testing.T) {
	const name = "a\x1b]0;x\a\nforged.md"
	report := vaultAuditReport{Counts: newVaultAuditCounts()}
	addVaultAuditIssue(&report, name, "ABCD2345", "orphaned")
	for command, print := range map[string]func(*cobra.Command) error{
		"audit": func(cmd *cobra.Command) error { return printVaultAuditReport(cmd, report, &rootFlags{}) },
		"push": func(cmd *cobra.Command) error {
			return printVaultWriteReport(cmd, []pushResult{{Status: "updated", File: name, Note: name}}, "v", &rootFlags{}, false, "Pushed", "Would push")
		},
	} {
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		if err := print(cmd); err != nil {
			t.Fatal(err)
		}
		if s := out.String(); strings.ContainsAny(s, "\x1b\a") || !strings.Contains(s, "forged.md") {
			t.Errorf("%s printed the raw file name: %q", command, s)
		}
	}
}

func TestVaultAuditTextReportsTruncation(t *testing.T) {
	cmd := newVaultAuditCmd(&rootFlags{})
	var out bytes.Buffer
	cmd.SetOut(&out)
	report := vaultAuditReport{Vault: "vault", Status: "ok", Scanned: 1, Truncated: true, Counts: newVaultAuditCounts()}
	if err := printVaultAuditReport(cmd, report, &rootFlags{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "truncated") {
		t.Fatalf("text report hides truncation:\n%s", out.String())
	}
}
