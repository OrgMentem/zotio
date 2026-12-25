// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func auditVaultForTest(t *testing.T, vault string) vaultAuditReport {
	t.Helper()
	cmd := newVaultCmd(&rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true})
	cmd.SetArgs([]string{"audit", "--vault", vault})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("vault audit: %v", err)
	}
	var report vaultAuditReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode audit JSON: %v\n%s", err, out.String())
	}
	return report
}

// The audit must report exactly the notes whose annotation markers make sync
// skip them, and following its advice must make sync accept the note again.
func TestVaultAuditReportsDamagedAnnotations(t *testing.T) {
	withoutBlock := func(s string) string {
		start, end, _, _ := annotationBlockSpan(s)
		return s[:start] + s[end:]
	}
	for _, format := range []string{"obsidian", "logseq"} {
		for name, tc := range map[string]struct {
			edit    func(string) string
			damaged bool
		}{
			"intact":        {func(s string) string { return s }, false},
			"block deleted": {withoutBlock, false},
			"end lost":      {func(s string) string { return strings.Replace(s, vaultAnnEnd+"\n", "", 1) }, true},
			"begin lost":    {func(s string) string { return strings.Replace(s, vaultAnnBegin+"\n", "", 1) }, true},
			"two pairs":     {func(s string) string { return s + "\n" + vaultAnnBegin + "\n" + vaultAnnEnd + "\n" }, true},
			"pair encloses the notes": {func(s string) string {
				return strings.Replace(s, vaultAnnEnd+"\n", "", 1) + vaultAnnEnd + "\n"
			}, true},
		} {
			t.Run(format+"/"+name, func(t *testing.T) {
				seedVaultStore(t)
				vault := t.TempDir()
				args := []string{"--vault", vault, "--format", format}
				runVaultSync(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, args)
				path := filepath.Join(vault, "vaswani2017.md")
				intact := readNote(t, path)
				edited := tc.edit(intact)
				writeFile(t, path, edited)

				report := auditVaultForTest(t, vault)
				vltAssertUnchanged(t, path, []byte(edited))
				want := 0
				if tc.damaged {
					want = 1
				}
				count, listed := report.Counts["damaged_annotations"]
				if !listed || count != want || len(report.Findings) != want {
					t.Fatalf("counts = %v, findings = %+v; want damaged_annotations %d and nothing else", report.Counts, report.Findings, want)
				}
				if tc.damaged {
					f := report.Findings[0]
					if f.Kind != "vault_damaged_annotations" || f.Severity != sevHigh || f.Title != "vaswani2017.md" ||
						f.Evidence["issue"] != "damaged_annotations" ||
						f.RecommendedAction == nil || f.RecommendedAction.Text == "" || f.RecommendedAction.Command != "" {
						t.Errorf("finding = %+v", f)
					}
				}
				if _, err := syncVaultRun(t, args...); (err != nil) != tc.damaged {
					t.Errorf("sync error = %v, but audit damaged = %t", err, tc.damaged)
				}

				for repair, body := range map[string]string{"pair restored": intact, "block deleted": withoutBlock(intact)} {
					writeFile(t, path, body)
					if _, err := syncVaultRun(t, args...); err != nil {
						t.Errorf("sync after repair %q: %v", repair, err)
					}
					if got := auditVaultForTest(t, vault).Findings; len(got) != 0 {
						t.Errorf("findings after repair %q: %+v", repair, got)
					}
				}
			})
		}
	}
}
