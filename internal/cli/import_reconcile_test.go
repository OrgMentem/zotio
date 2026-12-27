// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestImportReconcile(t *testing.T) {
	for _, scenario := range []string{"receipt", "unsigned receipt", "lost response", "publication interrupted", "retirement interrupted", "ambiguous receipts", "unsigned pending", "wrong library", "stale", "changed PDF", "bad receipt", "bad intent", "missing record", "same parent twice"} {
		t.Run(scenario, func(t *testing.T) {
			fake, m, flags := storedReplayFixture(t)
			dir, err := journalDir()
			if err != nil {
				t.Fatal(err)
			}
			// The pre-save snapshot learns the account from an existing item.
			fake.created = append(fake.created, fake.newSessionParent("Paper B", "https://example.org/b"))
			if scenario == "unsigned receipt" || scenario == "unsigned pending" {
				fake.libraryID = 0
			}
			var intent []byte
			var path string
			fake.onAttach = func(string) {
				paths, err := filepath.Glob(filepath.Join(dir+".import-pending", "*.json"))
				if err != nil || len(paths) != 1 {
					t.Errorf("intent paths: %v, %v", paths, err)
					return
				}
				path = paths[0]
				intent, err = os.ReadFile(path)
				if err != nil {
					t.Error(err)
				}
			}
			fake.loseAttachmentResponse = scenario == "lost response" || scenario == "unsigned pending"
			args := []string{"--attach-mode", "stored", writeImportApplyTestManifest(t, m)}
			if scenario != "missing record" {
				_, _, err := runImportApplyTestCmdWithFlags(t, flags, args)
				if (err != nil) != fake.loseAttachmentResponse || len(intent) == 0 {
					t.Fatalf("initial import: %v, intent=%s", err, intent)
				}
			}
			write := func(name string, data []byte) {
				t.Helper()
				if err := os.WriteFile(name, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			history := filepath.Join(dir+".import-completed", createBatchWriteToken("", "", m.Entries[0].Item)+".json")
			switch scenario {
			case "ambiguous receipts":
				if _, _, err := runImportApplyTestCmdWithFlags(t, flags, append(args, "--reimport")); err != nil {
					t.Fatal(err)
				}
			case "publication interrupted":
				if err := os.Remove(history); err != nil {
					t.Fatal(err)
				}
				write(path, intent)
			case "retirement interrupted":
				write(path, intent)
			case "wrong library":
				fake.libraryID = 84
			case "stale":
				fake.created = nil
			case "changed PDF":
				write(m.Entries[0].Path, []byte("%PDF-1.4\nDifferent content\n%%EOF"))
			case "bad receipt":
				write(history, []byte("{"))
			case "bad intent":
				write(path, []byte("{}"))
			case "same parent twice":
				m.Entries = append(m.Entries, m.Entries[0])
			}
			saves := fake.saveItems
			flags.yes, flags.agent = false, true
			out, err := runSemanticsCmd(RootCmd(), "", "import", "reconcile", writeImportApplyTestManifest(t, m), "--agent", "--config", flags.configPath)
			var report struct{ Results []importReconciliation }
			if err != nil || json.Unmarshal([]byte(out), &report) != nil || len(report.Results) != len(m.Entries) {
				t.Fatalf("reconcile: %v, %s", err, out)
			}
			for i, r := range report.Results {
				if r.Entry != i+1 {
					t.Fatalf("wrong entry: %s", out)
				}
				switch scenario {
				case "receipt", "unsigned receipt", "lost response", "publication interrupted", "retirement interrupted":
					if r.Status != "confirmed" || r.Key != "PARENTAA" || r.AttachmentKey != "ATTACHAA" {
						t.Fatalf("missing delivery: %s, intent=%s", out, intent)
					}
					for _, yes := range []bool{false, true} {
						flags.yes = yes
						_, _, err := runImportApplyTestCmdWithFlags(t, flags, args)
						if ExitCode(err) != 9 || errorJSONObject(err)["precondition"] != "stored_import_replay" {
							t.Fatalf("replay refusal: %v", err)
						}
					}
				default:
					if r.Status != "unconfirmed" || r.Key != "" || r.AttachmentKey != "" || r.Reason == "" {
						t.Fatalf("unsafe result: %s", out)
					}
				}
			}
			if fake.saveItems != saves {
				t.Fatal("reconciliation created another item")
			}
			if fake.loseAttachmentResponse || scenario == "publication interrupted" || scenario == "retirement interrupted" {
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, intent) {
					t.Fatalf("changed pending evidence: %s, %v", got, err)
				}
			}
		})
	}
}
