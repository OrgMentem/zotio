// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"
)

const (
	vaultAuditIssueOrphaned           = "orphaned"
	vaultAuditIssueStale              = "stale"
	vaultAuditIssueUpgradeable        = "upgradeable"
	vaultAuditIssueNeedsNotesBoundary = "needs_notes_boundary"
	vaultAuditIssueUnscoped           = "unscoped_library"
	vaultAuditIssueDamagedAnnotations = "damaged_annotations"
)

type vaultAuditReport struct {
	Vault     string `json:"vault"`
	Status    string `json:"status"`
	Synced    bool   `json:"synced"`
	Note      string `json:"note,omitempty"`
	Scanned   int    `json:"scanned"`
	Managed   int    `json:"managed"`
	Unmanaged int    `json:"unmanaged"`
	// Foreign counts the managed notes (included in Managed) of another
	// library in the same vault. They are neither audited against this
	// library's store nor reported as issues.
	Foreign   int            `json:"foreign"`
	Truncated bool           `json:"truncated"`
	Counts    map[string]int `json:"counts"`
	Findings  []Finding      `json:"findings"`
}

func newVaultAuditCmd(flags *rootFlags) *cobra.Command {
	var flagOut string
	cmd := &cobra.Command{
		Use:   "audit [--vault <dir>]",
		Short: "Audit managed vault notes without writing",
		Long: `Audit managed vault notes without writing: notes whose Zotero item is gone, notes
whose Zotero child note changed (stale), notes missing a '## Notes' boundary, notes
with damaged annotation markers (which 'vault sync' skips), and notes on the old
zotero-select link shape.

stale compares one thing: the version of the bound child note in the synced store
with the version the vault note last recorded. It does not compare item titles,
metadata or annotations. Run 'zotio vault pull' for a stale note.

Only notes of the active library (--group, else the personal library) are audited.
A note names its library in zotero_library or in its zotero://select link; notes of
another library sharing the vault are counted as foreign and skipped. A note that
names no library is audited when the vault holds only one library, and is reported
as unscoped_library when the vault also holds another library's notes.

Run 'zotio library health --for vault' first. A note filename comes from the citation
key, so a missing or duplicated citekey renames or collides notes on the next
'vault sync'; this audit only sees the damage afterwards.`,
		Args:        cobra.NoArgs,
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			if err := requireTabularOutput(flags, cmd.CommandPath()); err != nil {
				return err
			}
			outDir, err := resolveVaultOutDir(flags, flagOut)
			if err != nil {
				return err
			}
			report, err := auditVaultNotes(cmd, flags, outDir)
			if err != nil {
				return err
			}
			return printVaultAuditReport(cmd, report, flags)
		},
	}
	cmd.Flags().StringVar(&flagOut, "vault", "", "Vault directory (overrides [vault].root + notes_dir from config)")
	return cmd
}

// vaultAuditNote is what the audit reads from one Markdown file in the walk.
type vaultAuditNote struct {
	rel       string
	id        vaultNoteIdentity
	hasRegion bool
	annOK     bool
	state     pushState
	stateErr  error
}

// auditVaultNotes keeps the vault audit read-only and bounded for agent-facing
// use. Only notes of the library whose data the local mirror holds are checked
// against it; notes of other libraries are counted as foreign.
func auditVaultNotes(cmd *cobra.Command, flags *rootFlags, outDir string) (vaultAuditReport, error) {
	report := vaultAuditReport{
		Vault:    outDir,
		Status:   "ok",
		Synced:   true,
		Counts:   newVaultAuditCounts(),
		Findings: []Finding{},
	}

	db, err := openStoreForRead(context.Background(), "zotio")
	if err != nil {
		return report, fmt.Errorf("opening local store: %w", err)
	}
	if db == nil {
		report.Status = "unsynced"
		report.Synced = false
		report.Note = "local store not synced; run sync"
	} else {
		defer db.Close()
	}
	qs := localQueryStore{db}
	// The library of the mirrored data, as vault sync binds notes to it; the
	// API key's owner names the Web write account, not that library.
	active, warning, err := flags.readLibraryIdentityWithMirror(qs)
	if err != nil {
		return report, err
	}
	if warning != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), "warning: "+warning)
	}

	// The whole walk is read before any note is judged: whether a note that
	// names no library belongs to this one depends on every other note. Only
	// what the audit needs is kept per note, not its body.
	var notes []vaultAuditNote
	walk, err := walkVaultNotes(outDir, true, func(f vaultWalkFile) error {
		if f.err != nil {
			return f.err
		}
		report.Scanned++
		if f.id.key == "" {
			report.Unmanaged++
			return nil
		}
		report.Managed++
		body := string(f.data)
		_, hasRegion := extractNotesRegion(body)
		_, _, _, annOK := annotationBlockSpan(body)
		st, perr := parseStateComment(body)
		notes = append(notes, vaultAuditNote{rel: vaultAuditRelPath(outDir, f.path), id: f.id, hasRegion: hasRegion, annOK: annOK, state: st, stateErr: perr})
		return nil
	})
	if err != nil {
		return report, inputFileErr(err)
	}
	if len(walk.unreadable) > 0 {
		return report, walk.unreadable[0]
	}
	report.Truncated = walk.truncated

	scope := walk.scope(active)
	for _, n := range notes {
		key := n.id.key
		switch scope.owner(n.id) {
		case vaultNoteForeign:
			report.Foreign++
			continue
		case vaultNoteUnscoped:
			addVaultAuditIssue(&report, n.rel, key, vaultAuditIssueUnscoped)
			continue
		}
		if n.id.keyFromLink {
			addVaultAuditIssue(&report, n.rel, key, vaultAuditIssueUpgradeable)
		}
		if !n.hasRegion {
			addVaultAuditIssue(&report, n.rel, key, vaultAuditIssueNeedsNotesBoundary)
		}
		if !n.annOK {
			addVaultAuditIssue(&report, n.rel, key, vaultAuditIssueDamagedAnnotations)
		}
		if db == nil {
			continue
		}

		rows, err := qs.QueryRaw(
			"SELECT COALESCE(json_extract(data,'$.data.version'), json_extract(data,'$.version')) AS version FROM resources WHERE resource_type='items' AND id=?",
			key,
		)
		if err != nil {
			return report, err
		}
		if len(rows) == 0 {
			addVaultAuditIssue(&report, n.rel, key, vaultAuditIssueOrphaned)
			continue
		}
		if n.stateErr != nil {
			addVaultAuditIssue(&report, n.rel, key, "unparseable_state")
		} else if n.state.NoteKey != "" && n.state.NoteVersion > 0 {
			// NoteVersion is the child note's own version baseline, so it is
			// compared with the child note's store version, never the parent's:
			// the two are independent counters. A child the store does not hold
			// yet cannot be judged stale.
			noteRows, err := qs.QueryRaw(
				"SELECT COALESCE(json_extract(data,'$.data.version'), json_extract(data,'$.version')) AS version FROM resources WHERE resource_type='items' AND id=?",
				n.state.NoteKey,
			)
			if err != nil {
				return report, err
			}
			if len(noteRows) > 0 && sqlIntValue(noteRows[0]["version"]) > n.state.NoteVersion {
				addVaultAuditIssue(&report, n.rel, key, vaultAuditIssueStale)
			}
		}
	}
	return report, nil
}

func newVaultAuditCounts() map[string]int {
	return map[string]int{
		vaultAuditIssueOrphaned:           0,
		vaultAuditIssueStale:              0,
		vaultAuditIssueUpgradeable:        0,
		vaultAuditIssueNeedsNotesBoundary: 0,
		vaultAuditIssueUnscoped:           0,
		vaultAuditIssueDamagedAnnotations: 0,
		"unparseable_state":               0,
	}
}

func addVaultAuditIssue(report *vaultAuditReport, path, key, issue string) {
	report.Counts[issue]++
	report.Findings = append(report.Findings, vaultAuditFinding(path, key, issue))
}

func vaultAuditFinding(path, key, issue string) Finding {
	finding := Finding{
		Kind:     vaultAuditFindingKind(issue),
		Severity: vaultAuditFindingSeverity(issue),
		ItemKey:  key,
		Title:    path,
		Evidence: map[string]any{
			"path":  path,
			"issue": issue,
		},
		Source:            FindingSource{Kind: "local"},
		RecommendedAction: vaultAuditRecommendedAction(issue),
	}
	return finding
}

func vaultAuditFindingKind(issue string) string {
	switch issue {
	case vaultAuditIssueOrphaned:
		return "vault_orphan"
	case vaultAuditIssueStale:
		return "vault_stale"
	case vaultAuditIssueUpgradeable:
		return "vault_upgradeable"
	case vaultAuditIssueNeedsNotesBoundary:
		return "vault_needs_notes_boundary"
	case vaultAuditIssueUnscoped:
		return "vault_unscoped_library"
	case vaultAuditIssueDamagedAnnotations:
		return "vault_damaged_annotations"
	default:
		return "vault_issue"
	}
}

func vaultAuditFindingSeverity(issue string) string {
	switch issue {
	case vaultAuditIssueOrphaned, vaultAuditIssueStale, vaultAuditIssueUnscoped, vaultAuditIssueDamagedAnnotations:
		return sevHigh
	default:
		return sevInfo
	}
}

func vaultAuditRecommendedAction(issue string) *RecommendedAction {
	switch issue {
	case vaultAuditIssueOrphaned:
		return &RecommendedAction{Text: "Confirm whether the Zotero item was deleted or re-sync the vault note from a live item"}
	case vaultAuditIssueUnscoped:
		return &RecommendedAction{Text: "Add zotero_library (users/<id> or groups/<id>) to the note's frontmatter to bind it to its library"}
	case vaultAuditIssueDamagedAnnotations:
		return &RecommendedAction{Text: "Restore one pair of annotation marker lines (begin, then end) outside the notes markers, or delete every annotation marker and the generated annotations so that the next 'zotio vault sync' writes a new block"}
	case vaultAuditIssueStale:
		// Only the child note moved; vault sync never touches the Notes region.
		return &RecommendedAction{Command: "zotio vault pull"}
	case vaultAuditIssueUpgradeable, vaultAuditIssueNeedsNotesBoundary:
		return &RecommendedAction{Command: "zotio vault sync"}
	default:
		return nil
	}
}

func vaultAuditRelPath(outDir, path string) string {
	rel, err := filepath.Rel(outDir, path)
	if err != nil {
		return filepath.ToSlash(path)
	}
	return filepath.ToSlash(rel)
}

func printVaultAuditReport(cmd *cobra.Command, report vaultAuditReport, flags *rootFlags) error {
	if flags.asJSON {
		data, err := json.Marshal(report)
		if err != nil {
			return err
		}
		return printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags)
	}

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Vault audit %s: status %s, scanned %d, managed %d, foreign %d, unmanaged %d, %s\n",
		report.Vault, report.Status, report.Scanned, report.Managed, report.Foreign, report.Unmanaged, summarizeCounts(report.Counts))
	if report.Truncated {
		fmt.Fprintf(out, "  [truncated] the vault exceeds the audit limits (%d Markdown files, %d entries); some notes were not audited\n",
			vaultMaxMarkdownFiles, vaultMaxWalkEntries)
	}
	for _, finding := range report.Findings {
		issue := sqlStringValue(finding.Evidence["issue"])
		path := sqlStringValue(finding.Evidence["path"])
		line := fmt.Sprintf("  [%s] %s", issue, path)
		if finding.ItemKey != "" {
			line += " — " + finding.ItemKey
		}
		fmt.Fprintln(out, sanitizeForTerminal(line))
	}
	return nil
}
