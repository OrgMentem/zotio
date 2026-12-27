// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zotio/internal/mutation"
)

func storedReplayFixture(t *testing.T) (*importApplySessionFake, importManifest, *rootFlags) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	previous := mutationJournalRecorder
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = previous })
	pdf := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))
	digest, err := fileMD5(pdf)
	if err != nil {
		t.Fatal(err)
	}
	fake := startImportApplySessionFake(t, "", map[string]string{"Paper A": digest, "Paper B": digest})
	fake.libraryID = 42
	m := importManifest{SchemaVersion: importManifestSchemaVersion, Dir: filepath.Dir(pdf), Entries: []importManifestEntry{{
		Action: "create", Status: "resolved", Title: "Paper A", Path: pdf,
		Item: map[string]any{"title": "Paper A", "itemType": "journalArticle"},
	}}}
	return fake, m, importApplyConnectorTestFlags(t)
}

func TestImportApplyCompletedReplay(t *testing.T) {
	fake, m, flags := storedReplayFixture(t)
	run := func(manifest importManifest, extra ...string) (mutation.Envelope, error) {
		t.Helper()
		args := append([]string{"--attach-mode", "stored", writeImportApplyTestManifest(t, manifest)}, extra...)
		env, _, err := runImportApplyTestCmdWithFlags(t, flags, args)
		return env, err
	}
	first, err := run(m)
	if err != nil || first.Result == nil || first.Result.Summary.Applied != 1 || fake.saveItems != 1 || fake.itemReads != 0 {
		t.Fatalf("initial create: %+v, %v, saves=%d reads=%d", first, err, fake.saveItems, fake.itemReads)
	}
	// A different filename and position still identify the earlier create.
	// The fresh first row must not be sent before the repeat is detected.
	m.Entries[0].Path = writeUploadFixture(t, "renamed.pdf", []byte(uploadFixturePDF))
	mixed := m
	mixed.Entries = []importManifestEntry{{
		Action: "create", Status: "resolved", Title: "Paper B", Path: m.Entries[0].Path,
		Item: map[string]any{"title": "Paper B", "itemType": "journalArticle"},
	}, m.Entries[0]}
	for _, via := range []string{"connector", "auto"} {
		flags.via = via
		for _, mode := range []struct{ yes, dry bool }{{}, {true, true}, {true, false}} {
			flags.yes, flags.dryRun = mode.yes, mode.dry
			before := fake.itemReads
			_, err := run(mixed)
			if ExitCode(err) != 9 || fake.saveItems != 1 || fake.itemReads-before != 2 {
				t.Fatalf("%s %+v: err=%v saves=%d reads=%d, want refusal after only two key reads", via, mode, err, fake.saveItems, fake.itemReads-before)
			}
			for _, text := range []string{"entry 2", first.RunID, "PARENTAA", "ATTACHAA", "--reimport"} {
				if !strings.Contains(err.Error(), text) {
					t.Fatalf("missing %q in %v", text, err)
				}
			}
		}
	}
	if _, err := run(m, "--reimport"); err != nil || fake.saveItems != 2 {
		t.Fatalf("intentional copy: %v saves=%d", err, fake.saveItems)
	}
	fake.mu.Lock()
	fake.created = fake.created[:1]
	fake.mu.Unlock()
	if _, err := run(m); ExitCode(err) != 9 || !strings.Contains(err.Error(), "PARENTAA") || fake.saveItems != 2 {
		t.Fatalf("lost original after removal of the newer copy: err=%v saves=%d", err, fake.saveItems)
	}
}

func TestImportApplyCompletedReplayAllowsRepair(t *testing.T) {
	for _, scenario := range []string{"deleted parent", "missing child", "other library", "different item", "different bytes"} {
		t.Run(scenario, func(t *testing.T) {
			fake, m, flags := storedReplayFixture(t)
			run := func() error {
				_, _, err := runImportApplyTestCmdWithFlags(t, flags, []string{"--attach-mode", "stored", writeImportApplyTestManifest(t, m)})
				return err
			}
			if err := run(); err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			switch scenario {
			case "deleted parent":
				fake.created = nil
			case "missing child":
				fake.created[0].child = ""
			case "other library":
				fake.libraryID = 84
			case "different item":
				m.Entries[0].Item["date"] = "2024"
			}
			fake.mu.Unlock()
			if scenario == "different bytes" {
				m.Entries[0].Path = writeUploadFixture(t, "other.pdf", []byte("%PDF-1.4\nOther bytes\n%%EOF"))
			}
			flags.yes = false
			if err := run(); err != nil || fake.saveItems != 1 {
				t.Fatalf("preview: %v saves=%d", err, fake.saveItems)
			}
			if scenario == "different bytes" || scenario == "different item" {
				if fake.itemReads != 0 {
					t.Fatalf("read %d old keys for a different payload", fake.itemReads)
				}
				return
			}
			flags.yes = true
			if err := run(); err != nil || fake.saveItems != 2 {
				t.Fatalf("apply: %v saves=%d", err, fake.saveItems)
			}
		})
	}
}

func TestImportApplyReceiptFailurePreservesIntent(t *testing.T) {
	fake, m, flags := storedReplayFixture(t)
	dir, err := journalDir()
	if err != nil {
		t.Fatal(err)
	}
	// Block receipt publication after the write, without changing permissions.
	fake.onAttach = func(string) {
		if err := os.WriteFile(dir+".import-completed", nil, 0o600); err != nil {
			t.Error(err)
		}
	}
	args := []string{"--attach-mode", "stored", writeImportApplyTestManifest(t, m)}
	if _, stderr, err := runImportApplyTestCmdWithFlags(t, flags, args); err != nil || !strings.Contains(stderr, "keeping pending intents") {
		t.Fatalf("initial create: err=%v stderr=%s", err, stderr)
	}
	if err := os.Remove(dir + ".import-completed"); err != nil {
		t.Fatal(err)
	}
	for _, apply := range []bool{false, true} {
		flags.yes = apply
		if _, _, err := runImportApplyTestCmdWithFlags(t, flags, args); ExitCode(err) != 9 || !strings.Contains(err.Error(), "refusing automatic replay") || fake.saveItems != 1 {
			t.Fatalf("lost pending guard: %v saves=%d", err, fake.saveItems)
		}
	}
}

func BenchmarkStoredImportPreflightNoMatch(b *testing.B) {
	b.Setenv("HOME", b.TempDir())
	dir, err := journalDir()
	if err != nil {
		b.Fatal(err)
	}
	// Populated directories, no receipt for the incoming batch.
	for _, d := range []string{dir, dir + ".import-completed", dir + ".import-pending"} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, mutation.JournalFileName), []byte("unrelated"), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	flags := &rootFlags{via: "connector"}
	cmd := newImportApplyCmd(flags)
	cmd.SetContext(context.Background())
	s := importApplyIntentScope{}
	for i := range 100 {
		key := fmt.Sprintf("%032x", i)
		s.entries = append(s.entries, &importApplyStoredEntry{number: i + 1, fingerprint: key, source: key + ":1"})
	}
	for b.Loop() {
		for _, e := range s.entries {
			e.intentPath = ""
		}
		if err := s.preflight(cmd, flags, false); err != nil {
			b.Fatal(err)
		}
	}
}
