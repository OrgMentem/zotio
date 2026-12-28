// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// flagship composite library-health report — the
// read-only diagnostic from notes/roadmap.md. Composes the existing audit
// primitives (citekey/duplicate/missing-*/tag-drift/broken-attachment) into one
// ranked, finding-typed report with --for presets, a --fail-on CI gate (exit 11),
// and the precondition contract (live-only checks refuse loudly, never silently).

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/cliutil"
	"zotio/internal/store"
)

const (
	sevCritical = "critical"
	sevHigh     = "high"
	sevInfo     = "info"
)

// futureSyncClockTolerance allows a small clock skew before a last-synced
// time in the future is treated as a clock problem rather than fresh data.
const futureSyncClockTolerance = 5 * time.Minute

// healthAfterFindingsHook, when set, runs between the checks and the second
// read of the mirror's library; tests use it to change the mirror mid-run.
var healthAfterFindingsHook func()

func severityRank(s string) int {
	switch s {
	case sevCritical:
		return 3
	case sevHigh:
		return 2
	case sevInfo:
		return 1
	default:
		return 0
	}
}

// failOnRank maps a --fail-on threshold to the minimum severity rank that trips
// the gate. "info" and legacy "any" trip on info (rank 1) and above.
func failOnRank(failOn string) int {
	switch failOn {
	case sevCritical:
		return 3
	case sevHigh:
		return 2
	case sevInfo, "any":
		return 1
	default:
		return 0
	}
}

type healthRemediation struct {
	Action  string `json:"action"`
	Command string `json:"command,omitempty"`
	Text    string `json:"text,omitempty"`
}

// healthSkip is a loud, machine-actionable notice that a check did not run
// because a precondition was unmet — never a silent omission.
type healthSkip struct {
	Kind         string              `json:"kind"`
	Precondition string              `json:"precondition"`
	Detail       string              `json:"detail"`
	Remediation  []healthRemediation `json:"remediation"`
}

// healthNotApplicable names a selected check whose subject does not exist on
// the plane this setup reads. Unlike a skip, nothing is left unverified, so it
// never blocks a gate and offers no remediation.
type healthNotApplicable struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

type healthCheckRun struct {
	Kind          string `json:"kind"`
	Ran           bool   `json:"ran"`
	Count         int    `json:"count"`
	Skipped       bool   `json:"skipped,omitempty"`
	NotApplicable bool   `json:"not_applicable,omitempty"`
}

type healthScope struct {
	Expr     string     `json:"expr"`
	Source   string     `json:"source"`
	SyncedAt *time.Time `json:"synced_at,omitempty"`
	Items    int        `json:"items"`
	// ItemsLabel names what Items counts — "top-level items" for the whole
	// library, "items" for an exact resolved key set — so the number never
	// has to be taken on faith. MirroredRows is the store's raw row count for
	// the items resource (attachments, notes, annotations and children
	// included); populated only for a whole-library scope, where it is
	// legitimately larger than Items and would otherwise look like a
	// contradiction (dev/field-report-2026-08-08-library-hygiene.md #9).
	ItemsLabel   string `json:"items_label"`
	MirroredRows int    `json:"mirrored_rows,omitempty"`
	// LocalEvaluation is set when a saved-search cohort was chosen by zotio's
	// replay of the search against the mirror because Zotero did not run it:
	// which search, how fresh the mirror was, and why live was skipped.
	LocalEvaluation string `json:"local_evaluation,omitempty"`
}

type healthSummary struct {
	Critical int `json:"critical"`
	High     int `json:"high"`
	Info     int `json:"info"`
	Total    int `json:"total"`
}

func (s *healthSummary) add(severity string, n int) {
	switch severity {
	case sevCritical:
		s.Critical += n
	case sevHigh:
		s.High += n
	case sevInfo:
		s.Info += n
	}
}

type healthGate struct {
	FailOn string `json:"fail_on"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// healthFreshness records the --require-fresh verdict: how old the local data is
// versus the allowed maximum, and whether that makes the report uncertifiable.
type healthFreshness struct {
	RequiredMaxAgeSeconds int    `json:"required_max_age_seconds"`
	AgeSeconds            int    `json:"age_seconds,omitempty"`
	Stale                 bool   `json:"stale"`
	Reason                string `json:"reason,omitempty"`
}

// healthRemediationPlanStep is the actionable plan derived from findings. It is
// intentionally preview-first: commands omit --yes and delegate to existing
// fixers. Scoped steps carry exact keys for `--keys-from -`; broad steps say why
// they cannot yet be scoped.
type healthRemediationPlanStep struct {
	Kind    string   `json:"kind"`
	Command string   `json:"command"`
	Keys    []string `json:"keys,omitempty"`
	Count   int      `json:"count"`
	Scoped  bool     `json:"scoped"`
	Preview bool     `json:"preview"`
	Notes   string   `json:"notes,omitempty"`
}

type healthReport struct {
	SchemaVersion   int                         `json:"schema_version"`
	Scope           healthScope                 `json:"scope"`
	Preset          string                      `json:"preset"`
	Checks          []healthCheckRun            `json:"checks"`
	Findings        []Finding                   `json:"findings"`
	Skipped         []healthSkip                `json:"skipped,omitempty"`
	NotApplicable   []healthNotApplicable       `json:"not_applicable,omitempty"`
	Summary         healthSummary               `json:"summary"`
	RemediationPlan []healthRemediationPlanStep `json:"remediation_plan,omitempty"`
	Gate            *healthGate                 `json:"gate,omitempty"`
	Freshness       *healthFreshness            `json:"freshness,omitempty"`
	// baseline diff metadata is emitted only when --baseline is supplied.
	Baseline *healthBaselineReport `json:"baseline,omitempty"`

	// Warnings name legacy or unbound artifacts the run used or wrote.
	Warnings []string `json:"warnings,omitempty"`

	// keep untruncated findings and the new-finding gate threshold out of JSON.
	allFindings  []Finding
	baselineGate string
	// syncCommand is the sync command the report names, scoped to its library.
	syncCommand string
}

func (r healthReport) syncCommandText() string {
	if r.syncCommand == "" {
		return "zotio sync"
	}
	return r.syncCommand
}

// scopeHealthReportCommands renders every copyable command of an assembled
// report for the library the run checked (see libraryScopedCommand). It runs
// after the remediation plan is built, which matches findings by their
// unscoped command. Findings can share one RecommendedAction, and Findings and
// allFindings share them, so each action is replaced once, never edited.
func scopeHealthReportCommands(report *healthReport, flags *rootFlags) {
	report.syncCommand = libraryScopedCommand(flags, "zotio sync")
	if flags == nil || flags.group == "" {
		return
	}
	scoped := make(map[*RecommendedAction]*RecommendedAction)
	scopeFindings := func(findings []Finding) {
		for i := range findings {
			action := findings[i].RecommendedAction
			if action == nil || action.Command == "" {
				continue
			}
			next, ok := scoped[action]
			if !ok {
				copied := *action
				copied.Command = libraryScopedCommand(flags, action.Command)
				next = &copied
				scoped[action] = next
				scoped[next] = next
			}
			findings[i].RecommendedAction = next
		}
	}
	scopeFindings(report.allFindings)
	scopeFindings(report.Findings)
	for i := range report.Skipped {
		remediation := slices.Clone(report.Skipped[i].Remediation)
		for j := range remediation {
			remediation[j].Command = libraryScopedCommand(flags, remediation[j].Command)
		}
		report.Skipped[i].Remediation = remediation
	}
	for i := range report.RemediationPlan {
		report.RemediationPlan[i].Command = libraryScopedCommand(flags, report.RemediationPlan[i].Command)
	}
}

// shields.io endpoint badge payload and verdict mapping.
type healthBadge struct {
	SchemaVersion int    `json:"schemaVersion"`
	Label         string `json:"label"`
	Message       string `json:"message"`
	Color         string `json:"color"`
}

func healthBadgeForReport(report healthReport, label string) healthBadge {
	badge := healthBadge{SchemaVersion: 1, Label: label, Message: "healthy", Color: "brightgreen"}
	if report.Freshness != nil && report.Freshness.Stale {
		badge.Message = "stale — sync needed"
		badge.Color = "lightgrey"
		return badge
	}
	if report.Gate != nil && report.Gate.Status == "failed" {
		badge.Message = healthBadgeSeverityMessage(report.Summary)
		badge.Color = "red"
		return badge
	}
	if report.Gate != nil && report.Gate.Status == "indeterminate" || healthSkippedGate(report, report.baselineGate) {
		badge.Message = "setup required"
		badge.Color = "orange"
		return badge
	}
	// A check that did not run left something unverified, so a clean result is
	// not certified, gate or no gate.
	skipped := len(report.Skipped)
	incomplete := func(clean string) healthBadge {
		noun := "check"
		if skipped > 1 {
			noun = "checks"
		}
		badge.Message = fmt.Sprintf("%s (%d %s skipped)", clean, skipped, noun)
		badge.Color = "lightgrey"
		return badge
	}
	// baseline badges tell the delta story once an existing baseline was read.
	if report.Baseline != nil && report.Baseline.Established {
		newSummary := healthSummaryForFindings(report.Baseline.New)
		switch {
		case newSummary.Total == 0 && skipped > 0:
			return incomplete("no new findings")
		case newSummary.Total == 0:
			badge.Message = "no new findings"
			badge.Color = "brightgreen"
		case report.baselineGate != "" && gateCrossed(newSummary, report.baselineGate):
			badge.Message = healthBadgeSeverityMessage(newSummary)
			badge.Color = "red"
		default:
			badge.Message = fmt.Sprintf("%d new findings", newSummary.Total)
			badge.Color = "yellow"
		}
		return badge
	}
	if report.Summary.Total > 0 {
		badge.Message = fmt.Sprintf("%d findings", report.Summary.Total)
		badge.Color = "yellow"
	} else if skipped > 0 {
		return incomplete("no findings")
	}
	return badge
}

func healthBadgeSeverityMessage(summary healthSummary) string {
	parts := make([]string, 0, 3)
	for _, severity := range []struct {
		name  string
		count int
	}{
		{name: sevCritical, count: summary.Critical},
		{name: sevHigh, count: summary.High},
		{name: sevInfo, count: summary.Info},
	} {
		if severity.count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", severity.count, severity.name))
		}
	}
	if len(parts) == 0 {
		return "gate failed"
	}
	return strings.Join(parts, ", ")
}

func printHealthBadge(cmd *cobra.Command, badge healthBadge) error {
	data, err := json.Marshal(badge)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), string(data))
	return err
}

// healthContext threads per-run state (provenance, limit, live-check opt-in) and
// memoizes the citekey and DOI scans shared by several checks in a preset.
type healthContext struct {
	src              FindingSource
	preset           string
	limit            int
	verifyFiles      bool
	checkRetractions bool
	flags            *rootFlags
	requireFresh     time.Duration
	citekeyRows      []citekeyConflictRow
	citekeyLoaded    bool
	doiScan          *doiFieldScan
	// scopeKeys is the health run's cohort (nil = whole library); network
	// checks use it to skip out-of-scope items before any request.
	scopeKeys map[string]bool
}

type healthCheckRunner func(ctx context.Context, db localQueryStore, hc *healthContext) ([]Finding, *healthSkip, error)

type healthCheck struct {
	kind     string
	severity string
	run      healthCheckRunner
	// notApplicable, when set, returns why the check's subject does not
	// exist in this run, on the plane in use or in its scope ("" when it
	// applies); the check then does not run and is reported under
	// not_applicable instead of skipped.
	notApplicable func(hc *healthContext) string
}

// healthCheckRegistry is the single source of truth for the available checks,
// their severities, and how to run them. Presets pick a subset by kind.
func healthCheckRegistry() []healthCheck {
	return []healthCheck{
		{kind: "citekey_conflict", severity: sevCritical, run: runCitekeyConflict},
		{kind: "citekey_missing", severity: sevHigh, run: runCitekeyMissing},
		{kind: "duplicate_candidates", severity: sevHigh, run: runDuplicateCandidates},
		{kind: "missing_citation", severity: sevHigh, run: itemCheckRunner(
			func(ctx context.Context, db localQueryStore) ([]map[string]any, error) {
				return queryCitationIncompleteItems(ctx, db, 0, "")
			},
			"missing_citation", sevHigh, true,
			&RecommendedAction{Command: "zotio items enrich --missing-citation --keys-from -"})},
		{kind: "missing_doi", severity: sevHigh, run: itemCheckRunner(
			func(ctx context.Context, db localQueryStore) ([]map[string]any, error) {
				return queryMissingDOIItems(ctx, db, 0, "")
			},
			"missing_doi", sevHigh, true,
			&RecommendedAction{Command: "zotio items enrich --missing-doi --keys-from -"})},
		{kind: "missing_pdf", severity: sevHigh, run: itemCheckRunner(
			func(ctx context.Context, db localQueryStore) ([]map[string]any, error) {
				return queryMissingPDFItems(ctx, db, "", 0, "")
			},
			"missing_pdf", sevHigh, true,
			&RecommendedAction{Command: "zotio items enrich --missing-pdf --keys-from -"})},
		{kind: "missing_abstract", severity: sevInfo, run: itemCheckRunner(
			func(ctx context.Context, db localQueryStore) ([]map[string]any, error) {
				return queryMissingAbstractItems(ctx, db, 0, "")
			},
			"missing_abstract", sevInfo, true,
			&RecommendedAction{Command: "zotio items enrich --missing-abstract --keys-from -"})},
		// missing_tags was the one content check with no next step at all.
		// The fixer is DOI-gated like the other enrich routes: an item with
		// no DOI is reported as a skip, not silently dropped.
		{kind: "missing_tags", severity: sevInfo, run: itemCheckRunner(
			func(ctx context.Context, db localQueryStore) ([]map[string]any, error) {
				return queryMissingTagsItems(ctx, db, 0)
			},
			"missing_tags", sevInfo, true,
			&RecommendedAction{Command: "zotio items enrich --missing-subjects --keys-from -"})},
		{kind: "tag_drift", severity: sevHigh, run: runTagDrift, notApplicable: tagDriftNotApplicable},
		{kind: "broken_attachment_file", severity: sevCritical, run: runBrokenAttachmentFile, notApplicable: brokenAttachmentNotApplicable},
		// gate DOI-bearing items against CrossRef retraction notices.
		{kind: "retracted_item", severity: sevCritical, run: runRetractedItem},
		// Local-mirror attachment storage checks. Both sit below high, so a
		// --fail-on high gate is unaffected by them; only `all` runs them.
		{kind: "nonportable_attachment", severity: sevInfo, run: runNonportableAttachment},
		{kind: duplicateAttachmentBytesKind, severity: sevInfo, run: runDuplicateAttachmentBytes},
		// DOI-field checks. Info, like the attachment checks above, so a
		// --fail-on high gate does not change; only `all` runs them.
		{kind: "doi_title_mismatch", severity: sevInfo, run: runDOITitleMismatch},
		{kind: "doi_invalid", severity: sevInfo, run: runDOIInvalid},
		// Memberships no collection listing shows. Info: the item and its
		// other memberships are intact; see itemInDeletedCollectionKind.
		{kind: itemInDeletedCollectionKind, severity: sevInfo, run: runItemInDeletedCollection},
	}
}

// healthPresets defines the "--for" intent selectors. They are tool-curated
// check-sets, distinct from the user-defined --profile flag bundles.
//
// "vault" is the PKM/Obsidian preflight — the day-one question of the vault
// audience is "will vault sync be trustworthy?" (dev/roadmap.md, "Build
// first"). It carries only the checks that decide a note *filename*, because a
// filename is the one thing a vault push cannot correct later:
// resolveNoteFilename reuses the managed note already recorded for an item key
// and otherwise falls back to vaultFilename, which is meta.CiteKey with the
// bare item key as fallback plus ".md". So citekey_missing means a note named
// after an opaque Zotero key, which is renamed the moment the citekey is
// filled in; citekey_conflict means two items competing for one name, where
// the loser is disambiguated to "<citekey>--<KEY>.md" and which item wins the
// plain name depends on processing order — every existing wikilink to the
// plain name then resolves to the other item. missing_citation covers
// frontmatter completeness. Duplicates and attachment checks are deliberately
// out: neither changes a filename, and leaving the live attachment check out
// keeps this preset offline so its gate is decidable before a push.
var healthPresets = map[string][]string{
	"quick":             {"citekey_conflict", "duplicate_candidates", "broken_attachment_file"},
	"citation":          {"citekey_missing", "citekey_conflict", "missing_citation", "duplicate_candidates"},
	"systematic-review": {"duplicate_candidates", "missing_abstract", "missing_pdf", "broken_attachment_file"},
	"vault":             {"citekey_missing", "citekey_conflict", "missing_citation"},
	"all": {
		"citekey_conflict", "citekey_missing", "duplicate_candidates", "missing_citation",
		"missing_doi", "missing_pdf", "missing_abstract", "missing_tags", "tag_drift",
		"broken_attachment_file", "retracted_item", "nonportable_attachment", duplicateAttachmentBytesKind,
		"doi_title_mismatch", "doi_invalid", itemInDeletedCollectionKind,
	},
}

// healthPresetFailOn is the default gate threshold per preset; an explicit
// --fail-on overrides it. The readiness presets gate at high and the
// exploratory ones do not gate at all: "vault" therefore matches citation and
// systematic-review rather than inventing its own bar, since all three of its
// checks are critical/high and a colliding note filename is not something to
// discover after `vault push` has already written the vault.
var healthPresetFailOn = map[string]string{
	"quick":             "",
	"citation":          sevHigh,
	"systematic-review": sevHigh,
	"vault":             sevHigh,
	"all":               "",
}

func newLibraryHealthCmd(flags *rootFlags) *cobra.Command {
	var flagFor string
	var flagFailOn string
	var flagLimit int
	var flagVerifyFiles bool
	// opt in to the live CrossRef retraction health check.
	var flagCheckRetractions bool
	var flagScope string
	var flagRequireFresh time.Duration
	// shields.io badge output controls.
	var flagBadge bool
	var flagBadgeLabel string
	// baseline-diff gating and report sidecar output for CI actions.
	var flagBaseline string
	var flagWriteBaseline string
	var flagFailOnNew string
	var flagReport string

	cmd := &cobra.Command{
		Use:   "health",
		Short: "Composite read-only library health report with a CI gate",
		Long: `Run a ranked, finding-typed health report over the locally synced library.

Composes the existing audit primitives (citekey conflicts, duplicates, missing
metadata, tag drift, broken attachments) into one report. Pick what "ready" means
with --for:

  --for citation           manuscript/bibliography readiness (citekeys, core fields, duplicates)
  --for systematic-review  PRISMA screening corpus (duplicates, screenable metadata, full text)
  --for vault              PKM vault sync readiness (stable note filenames from citekeys)
  --for quick   (default)  anything obviously broken (citekey conflicts, duplicates, attachments)
  --for all                every check

Gate CI with --fail-on critical|high|info (or legacy any) (exit 11 when the bar is not met).

The broken-attachment and retraction checks are live checks that need Zotero
desktop or CrossRef network access respectively; pass --verify-files and/or
--check-retractions to run them. When a gate-relevant check can't run because
its precondition is unmet, the command refuses loudly (exit 9) rather than passing.
On a Web-only setup (the configured API is not the Zotero desktop local API)
there are no local attachment files to verify, so the broken-attachment check
is reported as not applicable and does not block --fail-on or --fail-on-new.`,
		// The store preflight runs in RunE, where a badge run can answer with a
		// badge instead of an error object.
		Annotations: map[string]string{"mcp:read-only": "true", "mcp:writes-files": "true", preflightAnnotationKey: preflightAnnotationSkip},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			if err := requireTabularOutput(flags, cmd.CommandPath()); err != nil {
				return err
			}
			// the badge is already JSON, so refuse ambiguous output modes.
			if flagBadge && flags.asJSON {
				return usageErr(fmt.Errorf("--badge cannot be combined with --json or --agent"))
			}
			if flagRequireFresh < 0 {
				return usageErr(fmt.Errorf("invalid --require-fresh %s: must be zero (disabled) or positive", flagRequireFresh))
			}

			preset := strings.ToLower(strings.TrimSpace(flagFor))
			if preset == "" {
				preset = "quick"
			}
			kinds, ok := healthPresets[preset]
			if !ok {
				return usageErr(fmt.Errorf("invalid --for %q: must be quick, citation, systematic-review, vault, or all", flagFor))
			}
			// retracted_item is opt-in (network). It lives
			// only in the "all" preset (loud skip without the flag, like
			// broken_attachment_file); --check-retractions injects it into any other
			// preset so the default citation gate stays deterministic offline.
			if flagCheckRetractions && !slices.Contains(kinds, "retracted_item") {
				kinds = append(slices.Clone(kinds), "retracted_item")
			}
			// --verify-files names the live attachment check, so it joins any
			// preset that does not already select it.
			if flagVerifyFiles && !slices.Contains(kinds, "broken_attachment_file") {
				kinds = append(slices.Clone(kinds), "broken_attachment_file")
			}

			failOn := ""
			if flagFailOn == "" {
				failOn = healthPresetFailOn[preset]
			} else {
				parsed, perr := parseFailOnSeverity("fail-on", flagFailOn)
				if perr != nil {
					return perr
				}
				// "none" disables the absolute gate (overrides the
				// preset default) so baseline mode can gate on new findings only.
				if parsed != "none" {
					failOn = parsed
				}
			}
			// --fail-on-new shares the health gate threshold vocabulary.
			failOnNew := ""
			if flagFailOnNew != "" {
				parsed, perr := parseFailOnSeverity("fail-on-new", flagFailOnNew)
				if perr != nil {
					return perr
				}
				if parsed != "none" {
					failOnNew = parsed
				}
			}
			baselinePath := strings.TrimSpace(flagBaseline)
			if failOnNew != "" && baselinePath == "" {
				return usageErr(fmt.Errorf("--fail-on-new requires --baseline"))
			}
			reportPath := strings.TrimSpace(flagReport)
			if cmd.Flags().Changed("report") && reportPath == "" {
				return usageErr(fmt.Errorf("--report requires a non-empty path"))
			}
			writeBaselinePath := strings.TrimSpace(flagWriteBaseline)
			if cmd.Flags().Changed("write-baseline") && writeBaselinePath == "" {
				return usageErr(fmt.Errorf("--write-baseline requires a non-empty path"))
			}
			if err := validateLimitFlag("--limit", flagLimit); err != nil {
				return err
			}

			// badge CI publishes stdout: a refused run must replace an earlier
			// verdict with a badge, not with an error object.
			refusalBadge := func() error {
				return printHealthBadge(cmd, healthBadge{SchemaVersion: 1, Label: flagBadgeLabel, Message: "setup required", Color: "orange"})
			}
			// A scope that names nothing the mirror holds has no verdict, so a
			// badge run publishes that instead of leaving an empty file.
			emptyScopeBadge := func() error {
				if !flagBadge {
					return nil
				}
				return printHealthBadge(cmd, healthBadge{SchemaVersion: 1, Label: flagBadgeLabel, Message: "empty scope", Color: "lightgrey"})
			}
			// refuse prints the badge that goes with err, if this is a badge
			// run, and returns err.
			refuse := func(err error) error {
				var badgeErr error
				switch {
				case ExitCode(err) == 3:
					badgeErr = emptyScopeBadge()
				case flagBadge:
					badgeErr = refusalBadge()
				}
				if badgeErr != nil {
					return badgeErr
				}
				return err
			}
			// badge CI must fail loudly before a local sync exists.
			notSyncedBadge := func(detail string) error {
				if err := printHealthBadge(cmd, healthBadge{SchemaVersion: 1, Label: flagBadgeLabel, Message: "not synced", Color: "lightgrey"}); err != nil {
					return err
				}
				return preconditionErr(fmt.Errorf("library health: %s; run '%s' first", detail, libraryScopedCommand(flags, "zotio sync")))
			}
			if flagBadge {
				if ok, detail, err := checkSyncedStorePrecondition(cmd.Context(), flags, cmd, capabilityEntry{}); err != nil {
					return refuse(err)
				} else if !ok {
					return notSyncedBadge(detail)
				}
			} else if err := runDeclaredCapabilityPreflight(cmd, flags); err != nil {
				return err
			}
			rawDB, err := openStoreForRead(cmd.Context(), "zotio")
			if err != nil {
				return refuse(fmt.Errorf("opening database: %w", err))
			}
			if rawDB == nil {
				if flagBadge {
					return notSyncedBadge("local store is not synced")
				}
				return errUnsyncedStoreFor(cmd, flags)
			}
			defer rawDB.Close()
			db := localQueryStore{rawDB}

			var syncedAt *time.Time
			if _, lastSynced, _, e := db.GetSyncState("items"); e == nil && !lastSynced.IsZero() {
				ls := lastSynced
				syncedAt = &ls
			}
			// The synced_store preflight accepts a store with ANY synced
			// resource, but every check reads items. With items never synced
			// the checks run over zero items and a gate passes an uninspected
			// library, so a gated or badge run refuses (exit 9) instead, and
			// so does one that would record the empty result as a baseline.
			// --require-fresh keeps its own never-synced verdict (exit 12).
			certifies := flagBadge || failOn != "" || failOnNew != "" || writeBaselinePath != ""
			if syncedAt == nil && flagRequireFresh == 0 {
				const detail = "the local store has never synced items, so there is nothing to inspect"
				switch {
				case flagBadge:
					return notSyncedBadge(detail)
				case certifies:
					return emitPreconditionUnmetWithRemediation(cmd.OutOrStdout(), flags, commandRegistryPath(cmd), preconditionSyncedStore, detail,
						librarySyncRemediation(flags, remediationFor(cmd.Context(), flags, preconditionSyncedStore), "zotio sync"))
				case !flags.quiet:
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s; run '%s' first\n", detail, libraryScopedCommand(flags, "zotio sync"))
				}
			}
			// Older mirrors can carry a freshness stamp from an unfinished
			// first pass. Gates and the badge must also check the completed-pass
			// predicate used by import before certifying that mirror.
			if syncedAt != nil {
				ready, _, readyErr := importItemsMirrorReady(cmd.Context(), rawDB)
				if readyErr != nil {
					return refuse(readyErr)
				}
				if !ready {
					const detail = "the first items sync has not finished, so the checks would inspect only part of the library"
					if certifies || flagRequireFresh > 0 {
						if flagBadge {
							return notSyncedBadge(detail)
						}
						return emitPreconditionUnmetWithRemediation(cmd.OutOrStdout(), flags, commandRegistryPath(cmd), preconditionSyncedStore, detail,
							librarySyncRemediation(flags, importItemsMirrorRemediation(), "zotio sync --resources items"))
					}
					if !flags.quiet {
						fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s; run '%s' to finish it\n", detail, libraryScopedCommand(flags, "zotio sync --resources items"))
					}
				}
			}
			hc := &healthContext{
				src:              FindingSource{Kind: "local", SyncedAt: syncedAt},
				preset:           preset,
				limit:            flagLimit,
				verifyFiles:      flagVerifyFiles,
				checkRetractions: flagCheckRetractions,
				flags:            flags,
				requireFresh:     flagRequireFresh,
			}

			scope := scopeResult{All: true, Expr: "library"}
			if strings.TrimSpace(flagScope) != "" {
				spec, perr := parseScopeSpec(flagScope)
				if perr != nil {
					return usageErr(perr)
				}
				scope, err = resolveScopeLive(cmd.Context(), flags, db, spec)
				if err != nil {
					return refuse(err)
				}
				if scope.Precondition != "" {
					out := cmd.OutOrStdout()
					if flagBadge {
						if err := refusalBadge(); err != nil {
							return err
						}
						out = nil
					}
					return scopePreconditionErr(cmd.Context(), out, flags, commandRegistryPath(cmd), scope)
				}
			}
			if err := validateHealthItemScope(cmd.Context(), flags, db, scope); err != nil {
				return refuse(err)
			}
			if !scope.All {
				// A cohort that resolves to nothing inspects nothing: an empty
				// collection or a tag no item carries would otherwise pass a
				// gate and light a green badge. Same stance as the never-synced
				// refusal above.
				if len(scope.Keys) == 0 && (flagBadge || failOn != "" || failOnNew != "") {
					detail := fmt.Sprintf("scope %q resolves no items in the local mirror (wrong key or name, or created since the last sync), so there is nothing to inspect", scope.Expr)
					if err := emptyScopeBadge(); err != nil {
						return err
					}
					return preconditionErr(fmt.Errorf("library health: %s; check the scope or run '%s'", detail, libraryScopedCommand(flags, "zotio sync")))
				}
			}

			// The baseline files are bound to the library the findings
			// describe; read it before the checks and again after, so a mirror
			// that changed library mid-run cannot bind or gate on a mix.
			var libraryBefore string
			if baselinePath != "" || writeBaselinePath != "" {
				if libraryBefore, _, err = flags.readLibraryIdentityWithMirror(db); err != nil {
					return refuse(err)
				}
			}
			report, err := assembleHealthReport(cmd.Context(), db, hc, preset, kinds, failOn, scope)
			if err != nil {
				return refuse(err)
			}
			if healthAfterFindingsHook != nil {
				healthAfterFindingsHook()
			}
			// An explicit --verify-files that could not run is a precondition
			// failure (exit 9), the same as `items audit --verify-files`, not a
			// skipped[] entry on an exit-0 report.
			if flagVerifyFiles {
				for _, skip := range report.Skipped {
					if skip.Kind != "broken_attachment_file" {
						continue
					}
					out := cmd.OutOrStdout()
					if flags.quiet {
						out = nil
					}
					if flagBadge {
						if err := refusalBadge(); err != nil {
							return err
						}
						out = nil
					}
					return emitPreconditionUnmetWithRemediation(out, flags, commandRegistryPath(cmd), preconditionLiveLocalAPI, skip.Detail,
						remediationFor(cmd.Context(), flags, preconditionLiveLocalAPI))
				}
			}
			// Named sidecars join the output collision namespace (ADR-0005):
			// the whole deduplicated, canonically-sorted lock set is acquired
			// before any baseline read and held through both publications, so
			// concurrent baseline/report writers serialize instead of replacing
			// each other's valid artifact. Read-only runs name no sidecar and
			// stay lock-free, and so does --dry-run: it publishes nothing, and
			// the lock is itself a file beside the target.
			report.baselineGate = failOnNew
			var lockPaths []string
			if !flags.dryRun {
				var lockErr error
				lockPaths, _, lockErr = outputLockSetForTargets([]string{writeBaselinePath, reportPath})
				if lockErr != nil {
					return refuse(fmt.Errorf("resolving output path: %w", lockErr))
				}
			}
			// exitErr is decided after the report is rendered; the baseline is
			// published last and only when --fail-on-new did not trip, so a
			// failed gate never absorbs the findings that failed it (a rerun of
			// the same job must fail again) and a run killed before this point
			// leaves the previous baseline intact.
			var exitErr error
			badgePrinted := false
			publish := func() error {
				// Both baseline files are bound to the library this run checks.
				var library string
				if baselinePath != "" || writeBaselinePath != "" {
					var identityWarning string
					var idErr error
					if library, identityWarning, idErr = flags.readLibraryIdentityWithMirror(db); idErr != nil {
						return idErr
					}
					if identityWarning != "" {
						report.Warnings = append(report.Warnings, identityWarning)
					}
					if library != libraryBefore {
						return preconditionErr(fmt.Errorf("the local mirror changed library during this run (%s, then %s); run '%s' and retry", describeSnapshotLibrary(libraryBefore), describeSnapshotLibrary(library), libraryScopedCommand(flags, "zotio sync")))
					}
				}
				// Scope copyable commands first: the baseline diff copies the
				// findings it reports as new.
				scopeHealthReportCommands(&report, flags)
				// apply baseline diff before any output mode or report sidecar is rendered.
				if baselinePath != "" {
					if err := applyHealthBaseline(&report, baselinePath, library); err != nil {
						return err
					}
				}
				// The destination is checked before anything is published.
				newGateErr := healthNewGateExitError(report)
				writeLibrary := library
				if writeBaselinePath != "" {
					var err error
					if writeLibrary, err = healthBaselineWriteLibrary(writeBaselinePath, report.Scope.Expr, library, healthObservedKinds(report)); err != nil {
						return err
					}
					if writeLibrary == "" && newGateErr == nil {
						reason := libraryIdentityUnknownHint
						if library != "" {
							reason = "it keeps the identities of checks that did not run from an unbound baseline, which may be another library's; rerun when every check runs to bind it to " + library
						}
						report.Warnings = append(report.Warnings, fmt.Sprintf("baseline %s is written without a library binding: %s", writeBaselinePath, reason))
					}
				}
				// Warnings travel in the JSON report and also go to stderr in
				// every mode, so a redirected or badge run still shows them;
				// stdout stays one document.
				if !flags.quiet {
					for _, warning := range report.Warnings {
						fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning)
					}
				}
				if flags.dryRun {
					if writeBaselinePath != "" {
						if err := previewDryRunFileWrite(cmd.ErrOrStderr(), "the health baseline", writeBaselinePath); err != nil {
							return err
						}
					}
					if reportPath != "" {
						if err := previewDryRunFileWrite(cmd.ErrOrStderr(), "the health report", reportPath); err != nil {
							return err
						}
					}
				} else if reportPath != "" {
					if err := writeHealthReportFile(reportPath, report); err != nil {
						return err
					}
				}

				// badge mode renders only the shields endpoint payload; exit mapping below is unchanged.
				if flagBadge {
					if err := printHealthBadge(cmd, healthBadgeForReport(report, flagBadgeLabel)); err != nil {
						return err
					}
					badgePrinted = true
				} else if !wantsHumanTable(cmd.OutOrStdout(), flags) {
					data, err := json.Marshal(report)
					if err != nil {
						return err
					}
					if err := printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags); err != nil {
						return err
					}
				} else {
					printHealthReport(cmd, report)
				}

				exitErr = healthFreshnessExitError(report)
				if exitErr == nil {
					exitErr = healthGateExitError(report)
				}
				if exitErr == nil {
					exitErr = newGateErr
				}
				if writeBaselinePath != "" && !flags.dryRun && newGateErr == nil && syncedAt != nil {
					return writeHealthBaseline(writeBaselinePath, preset, report.Scope.Expr, writeLibrary, healthCurrentFindings(report), healthObservedKinds(report))
				}
				return nil
			}
			if len(lockPaths) == 0 {
				err = publish()
			} else {
				err = withPathWriterLocks(cmd, lockPaths, "library health baseline/report", publish)
			}
			if err != nil {
				if flagBadge && !badgePrinted {
					if badgeErr := refusalBadge(); badgeErr != nil {
						return errors.Join(err, badgeErr)
					}
				}
				return err
			}
			return exitErr
		},
	}
	cmd.Flags().StringVar(&flagFor, "for", "quick", "Check preset: quick, citation, systematic-review, vault, all")
	cmd.Flags().StringVar(&flagFailOn, "fail-on", "", "Exit 11 if findings reach this severity: critical, high, info/any; none disables the gate (default: the preset's)")
	cmd.Flags().IntVar(&flagLimit, "limit", 0, "Max findings listed per kind (0 = all); live checks always cover the whole cohort")
	cmd.Flags().BoolVar(&flagVerifyFiles, "verify-files", false, "Run the live broken-attachment check (needs Zotero desktop running)")
	cmd.Flags().BoolVar(&flagCheckRetractions, "check-retractions", false, "Run the live CrossRef retraction check (network; DOI-bearing items)")
	cmd.Flags().StringVar(&flagScope, "scope", scopeFlagDefaultUnset, scopeFlagUsageDefaultLibrary)
	cmd.Flags().DurationVar(&flagRequireFresh, "require-fresh", 0, "Refuse (exit 12) when the local store is staler than this (e.g. 24h); 0 = disabled")
	cmd.Flags().BoolVar(&flagBadge, "badge", false, "Emit a shields.io endpoint JSON badge instead of the report")
	cmd.Flags().StringVar(&flagBadgeLabel, "badge-label", "bibliography", "Label for the shields.io endpoint badge")
	cmd.Flags().StringVar(&flagBaseline, "baseline", "", "Read health finding identities from this baseline JSON. A missing file is reported as 'baseline: not found' and nothing is diffed; with --fail-on-new it exits 9. Create one with --write-baseline")
	cmd.Flags().StringVar(&flagWriteBaseline, "write-baseline", "", "Write current health finding identities to this baseline JSON after the report is written; skipped when --fail-on-new fails, and a skipped check keeps its prior identities")
	cmd.Flags().StringVar(&flagFailOnNew, "fail-on-new", "", "Exit 11 if new baseline-diff findings reach this severity: critical, high, info/any; none disables (requires --baseline, which must exist: a missing baseline exits 9)")
	cmd.Flags().StringVar(&flagReport, "report", "", "Write the full JSON health report to this file in addition to stdout/badge output")
	return cmd
}

func validateHealthItemScope(ctx context.Context, flags *rootFlags, db localQueryStore, scope scopeResult) error {
	if scope.Type != "item" {
		return nil
	}
	key := scope.Keys[0]
	if _, err := db.GetContext(ctx, "items", key); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return notFoundErr(fmt.Errorf("library health: item %s is not in the local mirror; check the key or run '%s'", key, libraryScopedCommand(flags, "zotio sync")))
		}
		return err
	}
	return nil
}

// assembleHealthReport runs the selected checks against db, ranks the findings,
// and records the gate verdict in report.Gate. The returned error is only a hard
// check failure that should abort before output; the gate outcome is mapped to
// an exit code separately by healthGateExitError after the report is rendered.
// ctx bounds every store query and network probe, so a cancelled command or
// MCP read stops the audit instead of running it to completion.
func assembleHealthReport(ctx context.Context, db localQueryStore, hc *healthContext, preset string, kinds []string, failOn string, scope scopeResult) (healthReport, error) {
	report := healthReport{
		SchemaVersion: 1,
		Preset:        preset,
		// A clean report lists [], not null, so consumers can iterate it.
		Findings: []Finding{},
		Scope: healthScope{
			Expr:            scope.Expr,
			Source:          "local",
			SyncedAt:        hc.src.SyncedAt,
			LocalEvaluation: scope.LocalEvaluation,
		},
	}
	var err error
	report.Scope.Items, report.Scope.ItemsLabel, report.Scope.MirroredRows, err = scopeItemStats(ctx, db, scope)
	if err != nil {
		return report, err
	}

	var scopeSet map[string]bool
	if !scope.All {
		scopeSet = make(map[string]bool, len(scope.Keys))
		for _, k := range scope.Keys {
			scopeSet[k] = true
		}
	}
	hc.scopeKeys = scopeSet

	gateBlockedBySkip := false
	for _, chk := range selectHealthChecks(kinds) {
		if chk.notApplicable != nil {
			if reason := chk.notApplicable(hc); reason != "" {
				report.NotApplicable = append(report.NotApplicable, healthNotApplicable{Kind: chk.kind, Reason: reason})
				report.Checks = append(report.Checks, healthCheckRun{Kind: chk.kind, NotApplicable: true})
				continue
			}
		}
		findings, skip, err := chk.run(ctx, db, hc)
		if err != nil {
			return report, fmt.Errorf("health check %s: %w", chk.kind, err)
		}
		findings = filterFindingsByScope(findings, scopeSet)
		if skip != nil {
			report.Skipped = append(report.Skipped, *skip)
			report.Checks = append(report.Checks, healthCheckRun{Kind: chk.kind, Skipped: true, Count: len(findings)})
			if failOn != "" && severityRank(chk.severity) >= failOnRank(failOn) {
				gateBlockedBySkip = true
			}
		} else {
			report.Checks = append(report.Checks, healthCheckRun{Kind: chk.kind, Ran: true, Count: len(findings)})
		}
		// baseline writes use the complete finding identity set, not the display limit.
		report.Summary.add(chk.severity, len(findings))
		report.allFindings = append(report.allFindings, findings...)
		report.Findings = append(report.Findings, truncateFindings(findings, hc.limit)...)
	}
	report.Summary.Total = report.Summary.Critical + report.Summary.High + report.Summary.Info
	sortHealthFindings(report.allFindings)
	sortHealthFindings(report.Findings)
	// --limit caps only the findings listed. The plan is built from the full
	// set, like Summary and the baseline, so its Keys cover every counted item
	// and piping them to --keys-from does not silently under-scope a repair.
	report.RemediationPlan = buildHealthRemediationPlan(report.allFindings)

	if failOn != "" {
		gate := &healthGate{FailOn: failOn}
		switch {
		case gateBlockedBySkip:
			gate.Status = "indeterminate"
			gate.Reason = "a gate-relevant check was skipped (precondition unmet); cannot certify health"
		case gateCrossed(report.Summary, failOn):
			gate.Status = "failed"
			gate.Reason = fmt.Sprintf("found findings at or above %q severity", failOn)
		default:
			gate.Status = "passed"
		}
		report.Gate = gate
	}

	if hc.requireFresh > 0 {
		fr := &healthFreshness{RequiredMaxAgeSeconds: int(hc.requireFresh.Seconds())}
		switch hc.src.SyncedAt {
		case nil:
			fr.Stale = true
			fr.Reason = "local store has never been synced"
		default:
			age := time.Since(*hc.src.SyncedAt)
			fr.AgeSeconds = int(age.Seconds())
			if age < -futureSyncClockTolerance {
				fr.Stale = true
				fr.Reason = "last sync time is in the future; the clock changed"
			} else if age > hc.requireFresh {
				fr.Stale = true
				fr.Reason = fmt.Sprintf("local data is %s old, older than the required %s", durationAgo(age), hc.requireFresh)
			}
		}
		report.Freshness = fr
	}
	return report, nil
}

// scopeItemStats reports how many items the scope covers, what that number
// counts, and — for a whole-library scope — the raw mirrored-row total
// alongside it. A scoped run (collection/tag/query/item) already names an
// exact resolved key set, so it needs no further qualification and no
// mirrored-row figure.
func scopeItemStats(ctx context.Context, db localQueryStore, scope scopeResult) (items int, label string, mirroredRows int, err error) {
	if !scope.All {
		return len(scope.Keys), "items", 0, nil
	}
	if items, err = countCiteableItems(ctx, db); err != nil {
		return 0, "", 0, err
	}
	if mirroredRows, err = countMirroredItemRows(ctx, db); err != nil {
		return 0, "", 0, err
	}
	return items, "top-level items", mirroredRows, nil
}

// filterFindingsByScope keeps only findings that reference an item in scope.
// Per-item findings match on item_key, broken files also on the attachment;
// grouped findings (e.g. duplicate candidates) match if any member key is in scope.
// Findings with no item keys (e.g. library-wide tag drift) are dropped from a
// scoped run. A nil set means "whole library" and returns the findings unchanged.
func filterFindingsByScope(findings []Finding, scopeSet map[string]bool) []Finding {
	if scopeSet == nil {
		return findings
	}
	out := make([]Finding, 0, len(findings))
	for _, f := range findings {
		// The missing file of an attachment that the scope selects must not pass
		// the gate. Its finding has no item_key when the attachment stands alone,
		// and otherwise names a parent, for the repair, that may be out of scope.
		if f.Kind == "broken_attachment_file" && scopeSet[sqlStringValue(f.Evidence["attachment"])] {
			out = append(out, f)
			continue
		}
		if f.ItemKey != "" {
			if scopeSet[f.ItemKey] {
				out = append(out, f)
			}
			continue
		}
		if keys, ok := f.Evidence["keys"].([]string); ok {
			for _, k := range keys {
				if scopeSet[k] {
					out = append(out, f)
					break
				}
			}
		}
	}
	return out
}

// healthGateExitError maps a finished report's gate verdict to the process exit
// error: 11 (gateErr) when the bar was not met, 9 (preconditionErr) when a
// gate-relevant check could not run, nil otherwise. Called after the report is
// rendered so the report still prints on a non-zero exit.
func healthGateExitError(report healthReport) error {
	if report.Gate == nil {
		return nil
	}
	switch report.Gate.Status {
	case "indeterminate":
		return preconditionErr(fmt.Errorf("library health: %s", report.Gate.Reason))
	case "failed":
		return gateErr(fmt.Errorf("library health gate failed: %s", report.Gate.Reason))
	default:
		return nil
	}
}

// healthSkippedGate applies the same skipped-check threshold to either gate.
func healthSkippedGate(report healthReport, threshold string) bool {
	if threshold == "" {
		return false
	}
	for _, skip := range report.Skipped {
		for _, chk := range healthCheckRegistry() {
			if chk.kind == skip.Kind && severityRank(chk.severity) >= failOnRank(threshold) {
				return true
			}
		}
	}
	return false
}

// map --fail-on-new to the same quality-gate exit constructor as --fail-on.
func healthNewGateExitError(report healthReport) error {
	if report.Baseline == nil || report.baselineGate == "" {
		return nil
	}
	if healthSkippedGate(report, report.baselineGate) {
		return preconditionErr(fmt.Errorf("library health: a baseline gate-relevant check was skipped; cannot certify health"))
	}
	newSummary := healthSummaryForFindings(report.Baseline.New)
	if !gateCrossed(newSummary, report.baselineGate) {
		return nil
	}
	return gateErr(fmt.Errorf("library health gate failed: found new findings at or above %q severity", report.baselineGate))
}

// healthFreshnessExitError maps a stale --require-fresh verdict to exit 12. The
// remedy is `sync` + retry, distinct from a quality gate (11) or a precondition
// (9). Returns nil when freshness was not required or the data is fresh enough.
func healthFreshnessExitError(report healthReport) error {
	if report.Freshness == nil || !report.Freshness.Stale {
		return nil
	}
	return freshnessErr(fmt.Errorf("library health: %s; run '%s' and retry", report.Freshness.Reason, report.syncCommandText()))
}

func selectHealthChecks(kinds []string) []healthCheck {
	want := make(map[string]bool, len(kinds))
	for _, k := range kinds {
		want[k] = true
	}
	out := make([]healthCheck, 0, len(kinds))
	for _, chk := range healthCheckRegistry() {
		if want[chk.kind] {
			out = append(out, chk)
		}
	}
	return out
}

// itemCheckRunner adapts a per-item audit query into a finding producer. It runs
// the query unlimited so counts are accurate; output truncation happens later.
func itemCheckRunner(query func(context.Context, localQueryStore) ([]map[string]any, error), kind, severity string, autofix bool, action *RecommendedAction) healthCheckRunner {
	return func(ctx context.Context, db localQueryStore, hc *healthContext) ([]Finding, *healthSkip, error) {
		rows, err := query(ctx, db)
		if err != nil {
			return nil, nil, err
		}
		findings := make([]Finding, 0, len(rows))
		for _, r := range rows {
			f := Finding{
				Kind:              kind,
				Severity:          severity,
				ItemKey:           sqlStringValue(r["key"]),
				Title:             sqlStringValue(r["title"]),
				Source:            hc.src,
				Autofixable:       autofix,
				RecommendedAction: action,
			}
			ev := map[string]any{}
			if it := sqlStringValue(r["item_type"]); it != "" {
				ev["item_type"] = it
			}
			if m := sqlStringValue(r["missing"]); m != "" {
				ev["missing"] = m
			}
			if len(ev) > 0 {
				f.Evidence = ev
			}
			findings = append(findings, f)
		}
		return findings, nil, nil
	}
}

func (hc *healthContext) loadCitekeyRows(ctx context.Context, db localQueryStore) ([]citekeyConflictRow, error) {
	if hc.citekeyLoaded {
		return hc.citekeyRows, nil
	}
	rows, err := db.QueryRawContext(ctx, citekeyAuditQuery)
	if err != nil {
		return nil, err
	}
	hc.citekeyRows = buildCitekeyConflictRows(rows, false, false)
	hc.citekeyLoaded = true
	return hc.citekeyRows, nil
}

func runCitekeyConflict(ctx context.Context, db localQueryStore, hc *healthContext) ([]Finding, *healthSkip, error) {
	rows, err := hc.loadCitekeyRows(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	findings := make([]Finding, 0)
	for _, r := range rows {
		if r.Type != "conflict" {
			continue
		}
		findings = append(findings, Finding{
			Kind:              "citekey_conflict",
			Severity:          sevCritical,
			ItemKey:           r.Key,
			Title:             r.Title,
			Evidence:          map[string]any{"cite_key": r.CiteKey},
			Source:            hc.src,
			RecommendedAction: &RecommendedAction{Text: "Resolve the duplicate Better BibTeX citation key in Zotero"},
		})
	}
	return findings, nil, nil
}

func runCitekeyMissing(ctx context.Context, db localQueryStore, hc *healthContext) ([]Finding, *healthSkip, error) {
	rows, err := hc.loadCitekeyRows(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	findings := make([]Finding, 0)
	for _, r := range rows {
		if r.Type != "missing" {
			continue
		}
		findings = append(findings, Finding{
			Kind:              "citekey_missing",
			Severity:          sevHigh,
			ItemKey:           r.Key,
			Title:             r.Title,
			Source:            hc.src,
			RecommendedAction: &RecommendedAction{Text: "Install Better BibTeX and assign a citation key"},
		})
	}
	return findings, nil, nil
}

// All three DOI checks must classify the same library rows, even when a
// concurrent sync changes a title between checks. Scope filtering comes later.
func (hc *healthContext) loadDOIScan(ctx context.Context, db localQueryStore) (*doiFieldScan, error) {
	if hc.doiScan == nil {
		scan, err := scanDOIFields(ctx, db)
		if err != nil {
			return nil, err
		}
		hc.doiScan = &scan
	}
	return hc.doiScan, nil
}

func runDuplicateCandidates(ctx context.Context, db localQueryStore, hc *healthContext) ([]Finding, *healthSkip, error) {
	scan, err := hc.loadDOIScan(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	titleRows, err := queryDuplicateTitles(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	rows := normalizeDuplicateRows(append(scan.duplicates, titleRows...))
	itemTypes, err := duplicateTitleItemTypes(ctx, db, rows)
	if err != nil {
		return nil, nil, err
	}
	findings := make([]Finding, 0, len(rows))
	for _, r := range rows {
		group := sqlStringValue(r["group"])
		ev := map[string]any{
			"group": group,
			"value": sqlStringValue(r["value"]),
			"count": sqlIntValue(r["count"]),
		}
		var itemType string
		if keys, ok := r["keys"].([]string); ok {
			ev["keys"] = keys
			if group == "title" && len(keys) > 0 {
				itemType = itemTypes[keys[0]]
			}
		}
		findings = append(findings, Finding{
			identityType: itemType,
			Kind:         "duplicate_candidates",
			Severity:     sevHigh,
			Evidence:     ev,
			Source:       hc.src,
			Autofixable:  true,
			// The resolver handles only DOI groups unless told otherwise.
			RecommendedAction: &RecommendedAction{Command: "zotio items duplicates resolve --" + group},
		})
	}
	return findings, nil, nil
}

// duplicateTitleItemTypes reads the item type of one member of each title
// group. queryDuplicateTitles groups by type and does not return it.
func duplicateTitleItemTypes(ctx context.Context, db localQueryStore, rows []map[string]any) (map[string]string, error) {
	members := make([]string, 0, len(rows))
	for _, r := range rows {
		if keys, ok := r["keys"].([]string); ok && sqlStringValue(r["group"]) == "title" && len(keys) > 0 {
			members = append(members, keys[0])
		}
	}
	types := make(map[string]string, len(members))
	if len(members) == 0 {
		return types, nil
	}
	encoded, err := json.Marshal(members)
	if err != nil {
		return nil, err
	}
	typed, err := db.QueryRawContext(ctx, `
SELECT id, COALESCE(json_extract(data, '$.data.itemType'), '') AS item_type
FROM resources
WHERE resource_type = 'items' AND id IN (SELECT value FROM json_each(?))`, string(encoded))
	if err != nil {
		return nil, err
	}
	for _, r := range typed {
		types[sqlStringValue(r["id"])] = sqlStringValue(r["item_type"])
	}
	return types, nil
}

// runDOITitleMismatch reports DOIs carried by several items whose titles
// differ. scanDOIFields holds them out of duplicate_candidates, so without this
// finding a chapter carrying its book's DOI would vanish from the report.
// Info severity: a --fail-on high gate does not change, and only `all` runs it.
func runDOITitleMismatch(ctx context.Context, db localQueryStore, hc *healthContext) ([]Finding, *healthSkip, error) {
	scan, err := hc.loadDOIScan(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	findings := make([]Finding, 0, len(scan.titleMismatches))
	for _, r := range scan.titleMismatches {
		findings = append(findings, Finding{
			Kind:     "doi_title_mismatch",
			Severity: sevInfo,
			Evidence: map[string]any{
				"group": "doi",
				"value": sqlStringValue(r["value"]),
				"count": sqlIntValue(r["count"]),
				"keys":  r["keys"],
				"items": r["items"],
			},
			Source:            hc.src,
			RecommendedAction: &RecommendedAction{Text: "These items share a DOI but not a title, so 'items duplicates resolve' will not merge them. Correct the DOI on the record that does not own it; if the records are one work, make their titles agree."},
		})
	}
	return findings, nil, nil
}

// runDOIInvalid reports items whose DOI field holds text that is not a DOI.
// Such a value groups with nothing (scanDOIFields), and missing_doi skips the
// item because the field is not empty, so it would otherwise reach no check.
func runDOIInvalid(ctx context.Context, db localQueryStore, hc *healthContext) ([]Finding, *healthSkip, error) {
	scan, err := hc.loadDOIScan(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	findings := make([]Finding, 0, len(scan.invalid))
	for _, item := range scan.invalid {
		findings = append(findings, Finding{
			Kind:              "doi_invalid",
			Severity:          sevInfo,
			ItemKey:           item.Key,
			Title:             item.Title,
			Evidence:          map[string]any{"doi": item.DOI, "item_type": item.ItemType},
			Source:            hc.src,
			RecommendedAction: &RecommendedAction{Text: "The DOI field does not hold a DOI (expected 10.<registrant>/<suffix>). Replace it with the item's real DOI, or clear it."},
		})
	}
	return findings, nil, nil
}

func runTagDrift(ctx context.Context, db localQueryStore, hc *healthContext) ([]Finding, *healthSkip, error) {
	tagRows, err := db.QueryRawContext(ctx, tagAuditDistinctQuery)
	if err != nil {
		return nil, nil, err
	}
	countRows, err := db.QueryRawContext(ctx, tagAuditCountQuery)
	if err != nil {
		return nil, nil, err
	}
	plans := buildTagAuditPlans(tagRows, countRows, tagAuditPreferFrequency, nil)
	findings := make([]Finding, 0, len(plans))
	for _, p := range plans {
		if len(p.Aliases) == 0 {
			continue
		}
		findings = append(findings, Finding{
			Kind:     "tag_drift",
			Severity: sevHigh,
			Evidence: map[string]any{
				"canonical":   p.Canonical,
				"aliases":     p.Aliases,
				"total_items": p.TotalItems,
			},
			Source:            hc.src,
			Autofixable:       true,
			RecommendedAction: &RecommendedAction{Command: "zotio tags audit fix"},
		})
	}
	return findings, nil, nil
}

// tagDriftNotApplicable reports tag drift as not applicable to a scoped run:
// its findings name no item, so the scope filter would drop them all and the
// check would read as passed.
func tagDriftNotApplicable(hc *healthContext) string {
	if hc.scopeKeys == nil {
		return ""
	}
	return "Tag drift is a property of the whole library's tag list, so a scoped run does not evaluate it."
}

// brokenAttachmentProbe names the endpoint that proves the Zotero desktop is
// serving THIS library. It is a function so a test can pin the choice without
// binding port 23119, which the running Zotero holds.
//
// The path must be library-relative and must exist. Measured live against
// Zotero 7 on 2026-09-10 with the local API enabled:
//
//	/api/users/0/            -> 404 No endpoint found
//	/api/                    -> 200
//	/api/users/0/items?limit=1 -> 200
//
// A probe of "/" resolves to the first of those, so it failed whether or not
// Zotero was running and this check skipped forever.
func brokenAttachmentProbe() string {
	return "/items?limit=1"
}

// brokenAttachmentNotApplicable reports the broken-attachment check as not
// applicable on the Web plane: attachment files live with a Zotero desktop,
// and a setup whose configured API is not the desktop local API reads none.
// An explicit --verify-files still runs the check, which then refuses (exit
// 9) because the request cannot be honoured. A config that cannot be read
// leaves the plane unknown, so the check keeps today's fail-closed skip.
func brokenAttachmentNotApplicable(hc *healthContext) string {
	if hc.verifyFiles || hc.flags == nil {
		return ""
	}
	cfg, err := hc.flags.loadConfig()
	if err != nil || isLocalZoteroAPI(cfg.BaseURL) {
		return ""
	}
	return fmt.Sprintf("The configured API (%s) is not the Zotero desktop local API, so this setup reads no local attachment files to verify.", cliutil.RedactURL(cfg.BaseURL))
}

// runBrokenAttachmentFile is the one live_local_api check. It runs only when
// --verify-files is set AND Zotero desktop is reachable; otherwise it returns a
// loud skip with remediation rather than silently omitting itself.
func runBrokenAttachmentFile(ctx context.Context, db localQueryStore, hc *healthContext) ([]Finding, *healthSkip, error) {
	if !hc.verifyFiles {
		return nil, &healthSkip{
			Kind:         "broken_attachment_file",
			Precondition: "live_local_api",
			Detail:       "Broken-attachment verification is a live check (needs Zotero desktop running) and is off by default.",
			Remediation: []healthRemediation{
				{Action: "run_verify_files", Command: "zotio library health --for " + hc.preset + " --verify-files"},
				{Action: "open_zotero", Text: "Open Zotero desktop and enable Settings -> Advanced -> 'Allow other applications to communicate with Zotero'"},
			},
		}, nil
	}
	c, err := hc.flags.newClient()
	if err != nil {
		return nil, nil, err
	}
	return runBrokenAttachmentFileWithClient(ctx, db, hc, c)
}

func runBrokenAttachmentFileWithClient(ctx context.Context, db localQueryStore, hc *healthContext, c *client.Client) ([]Finding, *healthSkip, error) {
	// --verify-files requires the local Zotero desktop API. Fail closed:
	// if the configured base is not local (Web API), return a loud skip so
	// the gate does not flood with spurious critical findings from the
	// local-only /items/{key}/file/view/url endpoint.
	if !isLocalZoteroAPI(c.BaseURL) {
		return nil, &healthSkip{
			Kind:         "broken_attachment_file",
			Precondition: "live_local_api",
			Detail:       fmt.Sprintf("--verify-files requires the Zotero desktop local API, but the configured base is not it (%s).", cliutil.RedactURL(c.BaseURL)),
			Remediation: []healthRemediation{
				{Action: "open_zotero", Text: "Open Zotero desktop and enable Settings -> Advanced -> 'Allow other applications to communicate with Zotero', then re-run with a local API base"},
			},
		}, nil
	}
	// Probe a real library endpoint, not "/". The client resolves a relative
	// path against the configured base, and the local base ends in /users/0,
	// so "/" asked Zotero for /api/users/0/ — which it answers 404 (only
	// /api/ itself is a 200). The probe therefore failed whether or not
	// Zotero was running, and this check skipped forever.
	probePath := brokenAttachmentProbe()
	if _, probeErr := c.ProbeGet(probePath); probeErr != nil {
		// Only a successful uncached probe proves the desktop connector is
		// present and serving this library now.
		return nil, &healthSkip{
			Kind:         "broken_attachment_file",
			Precondition: "live_local_api",
			Detail:       "Zotero desktop is not reachable on the local API (" + localAPIRequestFailure("GET", probePath, probeErr) + ").",
			Remediation: []healthRemediation{
				{Action: "open_zotero", Text: "Open Zotero desktop and enable Settings -> Advanced -> 'Allow other applications to communicate with Zotero', then re-run"},
			},
		}, nil
	}

	// --limit caps only the findings listed, never the work: a SQL LIMIT here
	// would pick the newest attachments library-wide and the scope filter
	// would then drop them, scanning none of a scoped cohort's own files.
	attachments, err := queryPDFAttachments(ctx, db, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("querying PDF attachments: %w", err)
	}
	attachments = filterAttachmentRowsByScope(attachments, scopeSelection{Keys: hc.scopeKeys})
	findings := make([]Finding, 0)
	for _, a := range attachments {
		key := sqlStringValue(a["key"])
		path, reason, statusErr := attachmentFileStatusWithError(c, key)
		if statusErr != nil {
			return nil, &healthSkip{
				Kind:         "broken_attachment_file",
				Precondition: "live_local_api",
				Detail:       fmt.Sprintf("Zotero desktop became unavailable while checking attachment %s (%s).", key, localAPIRequestFailure("GET", "/items/"+key+"/file/view/url", statusErr)),
				Remediation: []healthRemediation{
					{Action: "open_zotero", Text: "Open Zotero desktop and enable Settings -> Advanced -> 'Allow other applications to communicate with Zotero', then re-run"},
				},
			}, nil
		}
		if reason == "" {
			continue
		}
		findings = append(findings, brokenAttachmentFinding(a, path, reason, hc.src))
	}
	return findings, nil, nil
}

// Reasons a stored PDF attachment has no readable file. They are separate
// because their remedies are separate, which the single "missing" reason hid.
const (
	// brokenAttachmentNeverDownloaded: Zotero recorded no md5, so the bytes
	// were never in the storage remote and there is nothing to re-download.
	// An open-access re-fetch is the only route.
	brokenAttachmentNeverDownloaded = "never_downloaded"
	// brokenAttachmentFileVanished: Zotero has an md5, so a real file existed
	// and can be recovered from storage. An Unpaywall re-fetch would
	// substitute a DIFFERENT PDF than the one whose page numbers and
	// annotations the library already refers to, so it is not offered here.
	brokenAttachmentFileVanished = "file_vanished"
	// brokenAttachmentStaleMirror: the local mirror still holds an attachment
	// the desktop no longer has, so no file path can be resolved. This is
	// mirror staleness, not a broken file.
	brokenAttachmentStaleMirror = "stale_mirror"
)

// brokenAttachmentFinding builds one broken-attachment finding. It is separate
// from the run loop because the loop can only execute against the Zotero
// desktop on port 23119, which no test can bind.
func brokenAttachmentFinding(a map[string]any, path, reason string, src FindingSource) Finding {
	parent := sqlStringValue(a["parent"])
	hasDOI := parent != "" && strings.TrimSpace(sqlStringValue(a["parent_doi"])) != ""
	hasMD5 := strings.TrimSpace(sqlStringValue(a["md5"])) != ""

	// Classify before recommending. Measured on a real 4,912-item library:
	// 175 attachments had no md5 and no file, and 4 could not be resolved at
	// all because the mirror still held rows the desktop had deleted. Both
	// classes previously reported "missing" and the same repair command,
	// which re-attaches nothing for a row whose item is gone.
	//
	// file_vanished had no member in that library, and is still worth its own
	// branch: an md5 means a real file existed, so an Unpaywall re-fetch
	// would substitute a DIFFERENT PDF than the one the library's page
	// numbers and annotations refer to. The checksum therefore outranks the
	// DOI in the order below.
	var action *RecommendedAction
	autofixable := false
	switch {
	case reason == "unresolved":
		reason = brokenAttachmentStaleMirror
		action = &RecommendedAction{Command: "zotio sync"}
		autofixable = true
	case reason != "missing":
		// Only absence warrants inferring download history from the checksum.
		// Do not send an existing or inaccessible file to --repair-pdf.
		action = &RecommendedAction{Text: "Check the attachment path and file access in Zotero. If the file is empty or invalid, recover the original PDF from storage or a backup."}
	case hasMD5:
		reason = brokenAttachmentFileVanished
		action = &RecommendedAction{Text: "If you have a local backup, preview 'zotio attachments restore <attachment-key> <backup-file>' with the attachment key from this finding. Otherwise recover the original from Zotero or WebDAV storage"}
	case hasDOI:
		// A DOI proves the lookup is POSSIBLE, not that an open-access copy
		// exists; Unpaywall reports that as a skip.
		reason = brokenAttachmentNeverDownloaded
		action = &RecommendedAction{Command: "zotio items enrich --repair-pdf --keys-from -"}
		autofixable = true
	default:
		reason = brokenAttachmentNeverDownloaded
		action = &RecommendedAction{Text: "Re-link the file in Zotero or re-download the attachment; without a DOI on the parent item there is no open-access lookup to run"}
	}

	return Finding{
		Kind:     "broken_attachment_file",
		Severity: sevCritical,
		// The fixer works on the PARENT item, and --keys-from reads ItemKey,
		// so a finding keyed by the attachment would feed the repair a key
		// that is never a member of an item cohort. The attachment key stays
		// in the evidence, which is what a human re-links by.
		ItemKey: parent,
		Title:   sqlStringValue(a["name"]),
		Evidence: map[string]any{
			"attachment": sqlStringValue(a["key"]),
			"parent":     parent,
			"path":       path,
			"reason":     reason,
			"has_md5":    hasMD5,
		},
		Source:            src,
		Autofixable:       autofixable,
		RecommendedAction: action,
	}
}

// runNonportableAttachment reports PDF children stored as linked_file. Their
// bytes stay on one machine, so missing_pdf counts them as present while a
// collaborator, another device, or a group member cannot open them. The
// finding names the PARENT (the scope cohort's unit); the attachment key and
// path are evidence. Nothing is uploaded: converting to a stored file uses the
// user's Zotero or WebDAV storage, so that stays the user's explicit choice.
func runNonportableAttachment(ctx context.Context, db localQueryStore, hc *healthContext) ([]Finding, *healthSkip, error) {
	rows, err := queryNonportablePDFAttachments(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	group := ""
	if hc.flags != nil {
		group = hc.flags.group
	}
	text := "This PDF is a linked file: its bytes stay on the computer that linked it and do not sync. If others need it, convert it to a stored file in Zotero desktop (Tools > Manage Attachments > Convert Linked Files to Stored Files). That uses your Zotero or WebDAV storage quota; zotio does not upload it."
	if group != "" {
		text = "This group-library PDF is a linked file: other group members see only the path, not the file. If they need it, convert it to a stored file in Zotero desktop (Tools > Manage Attachments > Convert Linked Files to Stored Files). That uses the group's storage quota; zotio does not upload it."
	}
	findings := make([]Finding, 0, len(rows))
	for _, r := range rows {
		ev := map[string]any{
			"attachment": sqlStringValue(r["key"]),
			"parent":     sqlStringValue(r["parent"]),
			"filename":   sqlStringValue(r["name"]),
			"path":       sqlStringValue(r["path"]),
			"link_mode":  "linked_file",
		}
		if group != "" {
			ev["library"] = "group:" + group
		}
		findings = append(findings, Finding{
			Kind:              "nonportable_attachment",
			Severity:          sevInfo,
			ItemKey:           sqlStringValue(r["parent"]),
			Title:             sqlStringValue(r["title"]),
			Evidence:          ev,
			Source:            hc.src,
			RecommendedAction: &RecommendedAction{Text: text},
		})
	}
	return findings, nil, nil
}

// runDuplicateAttachmentBytes reports stored attachments sharing a registered
// MD5. Attachments whose parent is outside the scope are dropped BEFORE
// grouping, so an out-of-scope copy neither forms a group nor inflates
// reclaimable bytes.
func runDuplicateAttachmentBytes(ctx context.Context, db localQueryStore, hc *healthContext) ([]Finding, *healthSkip, error) {
	rows, err := queryStoredAttachmentsWithMD5(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	admit := func(parent string) bool { return hc.scopeKeys == nil || hc.scopeKeys[parent] }
	groups := groupDuplicateAttachmentBytes(rows, admit)
	findings := make([]Finding, 0, len(groups))
	for _, g := range groups {
		findings = append(findings, duplicateAttachmentBytesFinding(g, hc.src))
	}
	return findings, nil, nil
}

func runRetractedItem(ctx context.Context, db localQueryStore, hc *healthContext) ([]Finding, *healthSkip, error) {
	if !hc.checkRetractions {
		return nil, &healthSkip{
			Kind:         "retracted_item",
			Precondition: "external_crossref",
			Detail:       "CrossRef retraction checking is a live network check and is off by default; re-run with --check-retractions.",
			Remediation: []healthRemediation{
				{Action: "run_check_retractions", Command: "zotio library health --for " + hc.preset + " --check-retractions"},
			},
		}, nil
	}

	httpClient := &http.Client{Timeout: enrichTimeout(hc.flags.timeout)}
	if err := probeCrossrefRetractionAPI(ctx, httpClient); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
		return nil, &healthSkip{
			Kind:         "retracted_item",
			Precondition: "external_crossref",
			Detail:       fmt.Sprintf("CrossRef retraction checking is not reachable (%s); re-run with --check-retractions after network access is restored.", err),
			Remediation: []healthRemediation{
				{Action: "retry_check_retractions", Command: "zotio library health --for " + hc.preset + " --check-retractions"},
			},
		}, nil
	}

	report, err := runRetractionCheckCached(ctx, db, httpClient, 0, "", nil, hc.scopeKeys)
	if err != nil {
		return nil, nil, err
	}
	if report.Summary.Errors > 0 {
		return retractionHealthFindings(report.Findings, hc.src), &healthSkip{
			Kind:         "retracted_item",
			Precondition: "external_crossref",
			Detail:       fmt.Sprintf("CrossRef retraction checking encountered %d lookup error(s); cannot certify retractions.", report.Summary.Errors),
			Remediation: []healthRemediation{
				{Action: "retry_check_retractions", Command: "zotio library health --for " + hc.preset + " --check-retractions"},
			},
		}, nil
	}

	return retractionHealthFindings(report.Findings, hc.src), nil, nil
}

// retractionHealthFindings maps retract-check rows onto health findings, one
// per item at its most severe status: a paper with several notices is one
// retracted item. Corrections are informational and never gate.
func retractionHealthFindings(rows []retractionCheckFinding, src FindingSource) []Finding {
	findings := make([]Finding, 0, len(rows))
	seen := make(map[string]int, len(rows))
	for _, f := range rows {
		if f.Status == "correction" {
			continue
		}
		at, duplicate := seen[f.ItemKey]
		if duplicate && (f.Status != "retracted" || findings[at].Evidence["status"] == "retracted") {
			continue
		}
		finding := Finding{
			Kind:     "retracted_item",
			Severity: sevCritical,
			ItemKey:  f.ItemKey,
			Title:    f.Title,
			Evidence: map[string]any{
				"doi":         f.DOI,
				"status":      f.Status,
				"update_type": f.UpdateType,
				"notice_doi":  f.NoticeDOI,
				"date":        f.UpdateDate,
				"source":      f.Source,
				"label":       f.Label,
			},
			Source:            src,
			RecommendedAction: &RecommendedAction{Command: "zotio items retract-check --json"},
		}
		if duplicate {
			findings[at] = finding
			continue
		}
		seen[f.ItemKey] = len(findings)
		findings = append(findings, finding)
	}
	return findings
}

// libraryTopLevelItemsPredicate is the one definition of "an item in the
// library" shared by every library-wide count: top-level bibliographic items,
// excluding attachments, notes, annotations, and anything with a parent
// (children of those types). `library health`'s scope line, `items audit`'s
// denominator, and any future library-wide count all filter through this
// single predicate so they cannot drift from one another — see
// dev/field-report-2026-08-08-library-hygiene.md finding 9, where `health`,
// `items audit`, and the raw store row count each reported a different
// number for "the library". Uses the indexed parent_key/item_type columns;
// the store persists top-level items with parent_key = ”, not NULL.
const libraryTopLevelItemsPredicate = `COALESCE(parent_key, '') = ''
	AND item_type NOT IN ('attachment', 'note', 'annotation')`

// countCiteableItems reports the library-wide top-level item count — the
// canonical "how many items does this library have" answer. An item zotio just
// trashed keeps its row until the next sync and is not counted.
func countCiteableItems(ctx context.Context, db localQueryStore) (int, error) {
	rows, err := db.QueryRawContext(ctx, `
SELECT COUNT(*) AS count
FROM resources
WHERE resource_type = 'items'
	AND `+liveTopLevelItemsPredicate)
	if err != nil {
		return 0, err
	}
	return firstCount(rows), nil
}

// countMirroredItemRows reports every row this store mirrors for the items
// resource — attachments, notes, annotations and children included. It is
// the raw sync-mirror size, not "how many items are in the library"; the
// scope line surfaces it alongside the top-level count so the two numbers
// stop looking like a contradiction.
func countMirroredItemRows(ctx context.Context, db localQueryStore) (int, error) {
	rows, err := db.QueryRawContext(ctx, `SELECT COUNT(*) AS count FROM resources WHERE resource_type = 'items'`)
	if err != nil {
		return 0, err
	}
	return firstCount(rows), nil
}

func truncateFindings(findings []Finding, limit int) []Finding {
	if limit > 0 && len(findings) > limit {
		return findings[:limit]
	}
	return findings
}

func sortHealthFindings(findings []Finding) {
	sort.SliceStable(findings, func(i, j int) bool {
		ri, rj := severityRank(findings[i].Severity), severityRank(findings[j].Severity)
		if ri != rj {
			return ri > rj
		}
		if findings[i].Kind != findings[j].Kind {
			return findings[i].Kind < findings[j].Kind
		}
		return findings[i].ItemKey < findings[j].ItemKey
	})
}

func gateCrossed(summary healthSummary, failOn string) bool {
	switch failOn {
	case sevCritical:
		return summary.Critical > 0
	case sevHigh:
		return summary.Critical+summary.High > 0
	case sevInfo, "any":
		return summary.Total > 0
	default:
		return false
	}
}

// buildHealthRemediationPlan groups findings into preview-first commands that
// already exist. Exact item remediation uses `--keys-from -` and carries Keys in
// the JSON payload so an agent can pipe them without broadening scope.
func buildHealthRemediationPlan(findings []Finding) []healthRemediationPlanStep {
	type bucket struct {
		command string
		keys    []string
		seen    map[string]bool
	}
	exact := map[string]*bucket{
		"missing_citation": {command: "zotio items enrich --missing-citation --keys-from -", seen: map[string]bool{}},
		"missing_doi":      {command: "zotio items enrich --missing-doi --keys-from -", seen: map[string]bool{}},
		"missing_abstract": {command: "zotio items enrich --missing-abstract --keys-from -", seen: map[string]bool{}},
		"missing_pdf":      {command: "zotio items enrich --missing-pdf --keys-from -", seen: map[string]bool{}},
		"missing_tags":     {command: "zotio items enrich --missing-subjects --keys-from -", seen: map[string]bool{}},
		// Only the DOI-bearing half of these findings carries a command; the
		// rest are manual re-links. The Command guard below keeps them out of
		// a plan step that would silently no-op on them. Deduping by parent
		// key is right here even though two broken children of one parent are
		// two findings: one repair covers the parent.
		"broken_attachment_file": {command: "zotio items enrich --repair-pdf --keys-from -", seen: map[string]bool{}},
	}
	var hasDOIDups, hasTitleDups, hasTagDrift bool
	for _, f := range findings {
		if b, ok := exact[f.Kind]; ok && f.ItemKey != "" {
			// The finding's OWN command must be the bucket's. One kind can
			// now recommend different commands per class: a broken
			// attachment whose file merely vanished points at storage, and a
			// stale mirror row points at sync. Bucketing by kind alone would
			// pipe those keys into --repair-pdf, which is wrong for both.
			if f.RecommendedAction == nil || f.RecommendedAction.Command != b.command {
				continue
			}
			if !b.seen[f.ItemKey] {
				b.seen[f.ItemKey] = true
				b.keys = append(b.keys, f.ItemKey)
			}
			continue
		}
		switch f.Kind {
		case "duplicate_candidates":
			switch sqlStringValue(f.Evidence["group"]) {
			case "doi":
				hasDOIDups = true
			case "title":
				hasTitleDups = true
			}
		case "tag_drift":
			hasTagDrift = true
		}
	}

	steps := make([]healthRemediationPlanStep, 0, 6)
	for _, kind := range []string{"missing_citation", "missing_doi", "missing_abstract", "missing_pdf", "missing_tags", "broken_attachment_file"} {
		b := exact[kind]
		if len(b.keys) == 0 {
			continue
		}
		sort.Strings(b.keys)
		steps = append(steps, healthRemediationPlanStep{
			Kind:    kind,
			Command: b.command,
			Keys:    append([]string(nil), b.keys...),
			Count:   len(b.keys),
			Scoped:  true,
			Preview: true,
			Notes:   "Pipe keys to stdin; add --yes only after reviewing the mutation preview.",
		})
	}
	if hasDOIDups {
		steps = append(steps, healthRemediationPlanStep{
			Kind:    "duplicate_candidates",
			Command: "zotio items duplicates resolve --doi",
			Count:   countDuplicateGroups(findings, "doi"),
			Scoped:  false,
			Preview: true,
			Notes:   "Delegates to the existing duplicate resolver; preview first. After review, the apply needs --yes and --allow-destructive.",
		})
	}
	if hasTitleDups {
		steps = append(steps, healthRemediationPlanStep{
			Kind:    "duplicate_candidates",
			Command: "zotio items duplicates resolve --title",
			Count:   countDuplicateGroups(findings, "title"),
			Scoped:  false,
			Preview: true,
			Notes:   "Title groups are riskier; preview carefully. After review, the apply needs --yes and --allow-destructive.",
		})
	}
	if hasTagDrift {
		steps = append(steps, healthRemediationPlanStep{
			Kind:    "tag_drift",
			Command: "zotio tags audit fix",
			Count:   countFindingsByKind(findings, "tag_drift"),
			Scoped:  false,
			Preview: true,
			Notes:   "Global tag-normalization preview; add --yes only after reviewing aliases.",
		})
	}
	steps = append(steps, deletedCollectionRemediationSteps(findings)...)
	return steps
}

func countFindingsByKind(findings []Finding, kind string) int {
	n := 0
	for _, f := range findings {
		if f.Kind == kind {
			n++
		}
	}
	return n
}

func countDuplicateGroups(findings []Finding, group string) int {
	n := 0
	for _, f := range findings {
		if f.Kind == "duplicate_candidates" && sqlStringValue(f.Evidence["group"]) == group {
			n++
		}
	}
	return n
}

func printHealthReport(cmd *cobra.Command, report healthReport) {
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Health: %s\n", healthStatusStyled(report.Summary))
	// surface the baseline delta immediately after the summary line.
	if report.Baseline != nil {
		if report.Baseline.Established {
			fmt.Fprintf(out, "New since baseline: %d (resolved %d)\n", len(report.Baseline.New), report.Baseline.ResolvedCount)
		} else {
			fmt.Fprintf(out, "baseline: not found (%s)\n", report.Baseline.BaselinePath)
		}
	}

	itemsPart := fmt.Sprintf("%d %s", report.Scope.Items, report.Scope.ItemsLabel)
	if report.Scope.MirroredRows > 0 {
		itemsPart += fmt.Sprintf(" (%d mirrored rows)", report.Scope.MirroredRows)
	}
	scopeLine := fmt.Sprintf("Scope: %s · %s · source %s", report.Scope.Expr, itemsPart, report.Scope.Source)
	if report.Scope.SyncedAt != nil {
		// durationAgo returns "just now" for <1m — appending
		// " ago" produced "synced just now ago" in the scope line.
		age := durationAgo(time.Since(*report.Scope.SyncedAt))
		if age == "just now" {
			scopeLine += " · synced just now"
		} else {
			scopeLine += fmt.Sprintf(" · synced %s ago", age)
		}
	}
	fmt.Fprintf(out, "%s · --for %s\n\n", scopeLine, report.Preset)

	for _, sev := range []string{sevCritical, sevHigh, sevInfo} {
		group := findingsForSeverity(report.Findings, sev)
		if len(group) == 0 {
			continue
		}
		header := fmt.Sprintf("%s (%d)", strings.ToUpper(sev[:1])+sev[1:], countForSeverity(report.Summary, sev))
		fmt.Fprintln(out, bold(colorForSeverity(sev, header)))
		for _, f := range group {
			prefix := ""
			if FindingIsNew(report, f) {
				prefix = bold("NEW ")
			}
			fmt.Fprintf(out, "  %s%s\n", prefix, formatFindingLine(f))
		}
		fmt.Fprintln(out)
	}

	if len(report.Skipped) > 0 {
		fmt.Fprintln(out, bold("Skipped (precondition unmet)"))
		for _, s := range report.Skipped {
			fmt.Fprintf(out, "  %s — %s\n", s.Kind, sanitizeForTerminal(s.Detail))
			for _, r := range s.Remediation {
				if r.Command != "" {
					fmt.Fprintf(out, "    Fix: %s\n", r.Command)
				} else if r.Text != "" {
					fmt.Fprintf(out, "    Fix: %s\n", r.Text)
				}
			}
		}
		fmt.Fprintln(out)
	}

	if len(report.NotApplicable) > 0 {
		fmt.Fprintln(out, bold("Not applicable"))
		for _, n := range report.NotApplicable {
			fmt.Fprintf(out, "  %s — %s\n", n.Kind, n.Reason)
		}
		fmt.Fprintln(out)
	}

	if len(report.RemediationPlan) > 0 {
		fmt.Fprintln(out, bold("Remediation plan (preview-first)"))
		for _, step := range report.RemediationPlan {
			scope := "global"
			if step.Kind == itemInDeletedCollectionKind && !step.Scoped {
				scope = "one item"
			} else if step.Scoped {
				scope = fmt.Sprintf("%d exact keys via stdin", step.Count)
			}
			fmt.Fprintf(out, "  %s — %s (%s)\n", step.Kind, cyan(step.Command), scope)
			if step.Notes != "" {
				fmt.Fprintf(out, "    %s\n", dim(step.Notes))
			}
		}
		fmt.Fprintln(out)
	}

	if report.Freshness != nil {
		if report.Freshness.Stale {
			fmt.Fprintf(out, "Freshness: %s (%s) — run '%s' and retry\n", yellow("STALE"), report.Freshness.Reason, report.syncCommandText())
		} else {
			fmt.Fprintf(out, "Freshness: %s\n", green("OK"))
		}
	}
	if report.Gate != nil {
		line := fmt.Sprintf("Gate: fail-on %s -> %s", report.Gate.FailOn, healthGateStyled(report.Gate.Status))
		if report.Gate.Reason != "" {
			line += fmt.Sprintf(" (%s)", report.Gate.Reason)
		}
		fmt.Fprintln(out, line)
	}
}

func healthStatusWord(s healthSummary) string {
	switch {
	case s.Critical > 0:
		return "critical"
	case s.High > 0:
		return "needs attention"
	case s.Info > 0:
		return "ok with notes"
	default:
		return "clean"
	}
}

// colorForSeverity styles a token by finding severity, matching the indicator
// convention doctor uses: critical reads red, high yellow, info cyan. Returns
// the token untouched when color is disabled, so piped and --agent output and
// the golden tests keep byte-identical text.
func colorForSeverity(severity, s string) string {
	switch severity {
	case sevCritical:
		return red(s)
	case sevHigh:
		return yellow(s)
	case sevInfo:
		return cyan(s)
	default:
		return s
	}
}

// healthStatusStyled colors the summary verdict by the worst severity present;
// a clean library reads green.
func healthStatusStyled(s healthSummary) string {
	word := healthStatusWord(s)
	switch {
	case s.Critical > 0:
		return red(word)
	case s.High > 0:
		return yellow(word)
	case s.Info > 0:
		return cyan(word)
	default:
		return green(word)
	}
}

// healthGateStyled colors the CI gate verdict: passed green, failed red,
// indeterminate (a gate-relevant check could not run) yellow.
func healthGateStyled(status string) string {
	upper := strings.ToUpper(status)
	switch status {
	case "passed":
		return green(upper)
	case "failed":
		return red(upper)
	default:
		return yellow(upper)
	}
}

func findingsForSeverity(findings []Finding, severity string) []Finding {
	out := make([]Finding, 0)
	for _, f := range findings {
		if f.Severity == severity {
			out = append(out, f)
		}
	}
	return out
}

func countForSeverity(s healthSummary, severity string) int {
	switch severity {
	case sevCritical:
		return s.Critical
	case sevHigh:
		return s.High
	case sevInfo:
		return s.Info
	default:
		return 0
	}
}

// findingKindLabel renders the bracketed check name, colored by the finding's
// own severity so a line stays classifiable after the group header scrolls off.
func findingKindLabel(f Finding) string {
	return colorForSeverity(f.Severity, "["+f.Kind+"]")
}

// formatFindingLine renders one finding. Titles, tags and evidence are library
// text, so control bytes in them are replaced: they could forge a line or move
// the cursor. The colored label is ours and stays.
func formatFindingLine(f Finding) string {
	return findingKindLabel(f) + sanitizeForTerminal(formatFindingBody(f))
}

// formatFindingBody is the text after the label, with its leading space.
func formatFindingBody(f Finding) string {
	switch f.Kind {
	case "duplicate_candidates":
		return fmt.Sprintf(" %s=%q (%v items)", sqlStringValue(f.Evidence["group"]), sqlStringValue(f.Evidence["value"]), f.Evidence["count"])
	case "doi_title_mismatch":
		return fmt.Sprintf(" doi=%q titles differ (%v items)", sqlStringValue(f.Evidence["value"]), f.Evidence["count"])
	case itemInDeletedCollectionKind:
		return itemInDeletedCollectionLine(f)
	case "doi_invalid":
		line := fmt.Sprintf(" %s", f.ItemKey)
		if f.Title != "" {
			line += " " + f.Title
		}
		return line + fmt.Sprintf(" (DOI field: %q)", sqlStringValue(f.Evidence["doi"]))
	case duplicateAttachmentBytesKind:
		line := fmt.Sprintf(" md5=%s %s (%v copies)", sqlStringValue(f.Evidence["value"]), sqlStringValue(f.Evidence["class"]), f.Evidence["count"])
		if b, ok := f.Evidence["reclaimable_bytes"]; ok {
			line += fmt.Sprintf(", %v bytes reclaimable", b)
		}
		return line
	case "tag_drift":
		return fmt.Sprintf(" %q <- %v (%v items)", sqlStringValue(f.Evidence["canonical"]), f.Evidence["aliases"], f.Evidence["total_items"])
	case "retracted_item":
		// surface CrossRef notice DOI/date in human health output.
		line := fmt.Sprintf(" %s", f.ItemKey)
		if f.Title != "" {
			line += " " + f.Title
		}
		if notice := sqlStringValue(f.Evidence["notice_doi"]); notice != "" {
			line += " (notice: " + notice
			if date := sqlStringValue(f.Evidence["date"]); date != "" {
				line += " " + date
			}
			line += ")"
		}
		return line
	default:
		line := fmt.Sprintf(" %s", f.ItemKey)
		if f.Title != "" {
			line += " " + f.Title
		}
		if m := sqlStringValue(f.Evidence["missing"]); m != "" {
			line += " (missing: " + m + ")"
		}
		return line
	}
}

func durationAgo(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}
