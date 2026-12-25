// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"zotio/internal/cliutil"
)

// healthBaselineFile is the persisted baseline identity schema used by CI delta gates.
type healthBaselineFile struct {
	SchemaVersion int    `json:"schema_version"`
	GeneratedAt   string `json:"generated_at"`
	Preset        string `json:"preset"`
	// Scope is the cohort expression the identities were observed in. Files
	// written before it existed have none.
	Scope string `json:"scope,omitempty"`
	// Library is the users/<id> or groups/<id> library the identities were
	// observed in. Files written before it existed have none.
	Library    string   `json:"library,omitempty"`
	Identities []string `json:"identities"`
	// GroupMembers holds the members of each duplicate and tag-drift group by
	// identity, so a group that gains one is new. A group without an entry,
	// as in files written before it existed, is matched by identity alone.
	GroupMembers map[string][]string `json:"group_members,omitempty"`
}

// otherScope reports a file whose identities were observed in a cohort other
// than scope. A file that names no scope is taken as this one's.
func (b healthBaselineFile) otherScope(scope string) bool {
	return b.Scope != "" && b.Scope != scope
}

// healthBaselineReport is the JSON report block for baseline-aware health runs.
type healthBaselineReport struct {
	Established   bool      `json:"established"`
	Status        string    `json:"status"`
	New           []Finding `json:"new"`
	ResolvedCount int       `json:"resolved_count"`
	BaselinePath  string    `json:"baseline_path"`

	NewIDs        map[string]struct{} `json:"-"`
	RecordedCount int                 `json:"-"`
}

// applyHealthBaseline diffs current findings against the watch --health stable
// identity key. library is the library this run checks ("" when it cannot be
// identified offline). A baseline bound to another library is refused before
// any comparison: its identities would hide this library's new findings and
// count its own as resolved. An unbound baseline still works, with a warning
// in report.Warnings.
func applyHealthBaseline(report *healthReport, path, library string) error {
	baseline, established, err := readHealthBaseline(path)
	if err != nil {
		return usageErr(fmt.Errorf("reading --baseline %s: %w", path, err))
	}
	if established {
		warning, err := checkHealthBaselineLibrary(path, baseline.Library, library)
		if err != nil {
			return err
		}
		if warning != "" {
			report.Warnings = append(report.Warnings, warning)
		}
	}

	current := healthCurrentFindings(*report)
	currentIDs := make(map[string]struct{}, len(current))
	for _, finding := range current {
		currentIDs[watchHealthFindingKey(finding)] = struct{}{}
	}

	// Another cohort's identities that are absent here were not looked at.
	otherScope := established && baseline.otherScope(report.Scope.Expr)
	if otherScope {
		report.Warnings = append(report.Warnings, fmt.Sprintf("baseline %s was written for scope %q, but this run checks scope %q: resolved findings are not counted, and --write-baseline replaces the file with this run's scope", path, baseline.Scope, report.Scope.Expr))
	}

	status := "not_found"
	if established {
		status = "found"
	}
	out := &healthBaselineReport{
		Established:   established,
		Status:        status,
		New:           make([]Finding, 0),
		BaselinePath:  path,
		NewIDs:        make(map[string]struct{}),
		RecordedCount: len(currentIDs),
	}
	if !established {
		// A baseline file that does not exist cannot gate anything. Under
		// --fail-on-new a pass would be a lie, so refuse; otherwise report
		// plainly that no baseline was found and diff nothing.
		if report.baselineGate != "" {
			return preconditionErr(fmt.Errorf("--fail-on-new needs an existing baseline, but %s was not found; create one first with --write-baseline %s", path, path))
		}
		report.Baseline = out
		return nil
	}

	baselineIDs := make(map[string]struct{}, len(baseline.Identities))
	for _, identity := range baseline.Identities {
		if identity == "" {
			continue
		}
		baselineIDs[canonicalHealthIdentity(identity)] = struct{}{}
	}
	matched := make(map[string]bool, len(currentIDs))
	for _, finding := range current {
		identity := watchHealthFindingKey(finding)
		known := false
		for _, candidate := range []string{identity, watchHealthLegacyFindingKey(finding)} {
			if _, seen := baselineIDs[candidate]; seen {
				matched[candidate] = true
				known = true
			}
		}
		if known && !healthGroupGained(finding, baseline.GroupMembers[identity]) {
			continue
		}
		if _, alreadyNew := out.NewIDs[identity]; alreadyNew {
			continue
		}
		out.New = append(out.New, finding)
		out.NewIDs[identity] = struct{}{}
	}
	observed := healthObservedKinds(*report)
	for identity := range baselineIDs {
		// A check that did not run observed nothing; its known findings are
		// not resolved.
		if otherScope || !observed[healthIdentityKind(identity)] {
			continue
		}
		if !matched[identity] {
			out.ResolvedCount++
		}
	}
	sortHealthFindings(out.New)
	report.Baseline = out
	return nil
}

func checkHealthBaselineLibrary(path, recorded, current string) (string, error) {
	switch {
	case recorded == "":
		target := "this library"
		if current != "" {
			target = current
		}
		return fmt.Sprintf("baseline %s is not bound to a library, so findings recorded in another library would pass as known; rebind it to %s with --write-baseline %s", path, target, path), nil
	case current == "":
		return fmt.Sprintf("--baseline %s belongs to library %s, but zotio cannot tell which library this run checks, so the baseline is used as is; %s", path, recorded, libraryIdentityUnknownHint), nil
	case recorded != current:
		return "", usageErr(fmt.Errorf("--baseline %s belongs to library %s, but this run checks library %s; pass the baseline written for %s, or create one with --write-baseline <new file>", path, recorded, current, current))
	}
	return "", nil
}

// healthBaselineWriteLibrary checks the --write-baseline destination before
// anything is published and returns the library to bind the new file to. A
// file of a proven different library is not replaced: there is no flag that
// consents to that, so the run is refused and the message says to delete the
// file. The new file stays unbound when this library is unknown (an unbound
// or bound destination is then replaced as before), or when it would carry
// identities forward for unobserved checks from an unbound file, which may be
// another library's.
func healthBaselineWriteLibrary(path, scope, library string, observed map[string]bool) (string, error) {
	prior, ok, err := readHealthBaseline(path)
	if err != nil || !ok {
		// Unreadable is replaced as before; missing is a new file.
		return library, nil
	}
	switch {
	case library == "":
		return "", nil
	case prior.Library != "" && prior.Library != library:
		return "", usageErr(fmt.Errorf("--write-baseline %s belongs to library %s, but this run checks library %s; write this library's baseline to another file, or delete %s to replace it", path, prior.Library, library, path))
	case prior.Library == "" && !prior.otherScope(scope) && healthBaselineCarriesForward(prior, observed):
		return "", nil
	}
	return library, nil
}

// healthBaselineCarriesForward reports whether writing over prior keeps any
// of its identities because their check did not run this time.
func healthBaselineCarriesForward(prior healthBaselineFile, observed map[string]bool) bool {
	for _, id := range prior.Identities {
		if id != "" && !observed[healthIdentityKind(id)] {
			return true
		}
	}
	return false
}

func readHealthBaseline(path string) (healthBaselineFile, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return healthBaselineFile{}, false, nil
		}
		return healthBaselineFile{}, false, err
	}
	var baseline healthBaselineFile
	if err := json.Unmarshal(data, &baseline); err != nil {
		return healthBaselineFile{}, false, err
	}
	if baseline.SchemaVersion != 1 {
		return healthBaselineFile{}, false, fmt.Errorf("unsupported schema_version %d", baseline.SchemaVersion)
	}
	return baseline, true, nil
}

// healthIdentityKind returns the finding kind an identity was built from
// (watchHealthFindingKey prefixes every identity with the kind).
func healthIdentityKind(identity string) string {
	kind, _, _ := strings.Cut(identity, "\x00")
	return kind
}

// healthObservedKinds are the kinds whose check ran to completion. A skipped,
// not-applicable or unselected check observed nothing: the baseline identities
// of its kind are neither resolved nor dropped, so a run of one preset or
// plane keeps what only another can see.
func healthObservedKinds(report healthReport) map[string]bool {
	observed := make(map[string]bool, len(report.Checks))
	for _, check := range report.Checks {
		if check.Ran {
			observed[check.Kind] = true
		}
	}
	return observed
}

// writeHealthBaseline atomically persists current watch-health identities for
// future deltas. A check that did not run this time made no observation, so the
// identities the file being replaced holds for that check's kind are carried
// forward: a transient CrossRef failure or a narrower preset must neither
// erase known retractions (the next full run would re-alert them as new) nor
// count them as resolved.
//
// Nothing is carried over from a file of another scope. The new file names one
// scope, so another cohort's identities in it would later count as resolved,
// or let a finding that regressed pass as known. Replacing can only report an
// out-of-scope finding as new again.
//
// library binds the file to the library the identities were observed in. The
// carried-forward identities come from the file being replaced unless it is
// bound to a proven different library: another library's findings are not
// this library's. When this library is unknown (library ""), the file is
// carried over as a same-library rewrite would carry it.
func writeHealthBaseline(path, preset, scope, library string, findings []Finding, observed map[string]bool) error {
	identities := FindingIdentities(findings)
	members := healthGroupMembersByIdentity(findings)
	if prior, ok, err := readHealthBaseline(path); err == nil && ok && (prior.Library == "" || library == "" || prior.Library == library) && !prior.otherScope(scope) {
		set := make(map[string]struct{}, len(identities))
		for _, id := range identities {
			set[id] = struct{}{}
		}
		// A status-less identity of an item this run did observe is replaced
		// by the precise one, or it would hide a later change.
		superseded := make(map[string]bool)
		for _, finding := range findings {
			superseded[watchHealthLegacyFindingKey(finding)] = true
		}
		for _, id := range prior.Identities {
			id = canonicalHealthIdentity(id)
			if id != "" && !observed[healthIdentityKind(id)] && !superseded[id] {
				set[id] = struct{}{}
				if known := prior.GroupMembers[id]; len(known) > 0 {
					members[id] = known
				}
			}
		}
		identities = identities[:0]
		for id := range set {
			identities = append(identities, id)
		}
		sort.Strings(identities)
	}
	payload := healthBaselineFile{
		SchemaVersion: 1,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		Preset:        preset,
		Scope:         scope,
		Library:       library,
		Identities:    identities,
		GroupMembers:  members,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return cliutil.AtomicWriteDurableFile(path, data, 0o600, 0o755)
}

// write --report JSON sidecars in human and badge modes without changing stdout.
func writeHealthReportFile(path string, report healthReport) error {
	data, err := json.Marshal(report)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return cliutil.AtomicWriteFile(path, data, 0o600, 0o755)
}

// previewDryRunFileWrite is the --dry-run stand-in for publishing a named
// output file (the health baseline and report, the schema drift baseline): it
// reports the target and whether a real run would replace what is already
// there, and writes nothing. Lstat, so an existing symlink counts as an entry
// the real write would replace or write through.
func previewDryRunFileWrite(w io.Writer, what, path string) error {
	_, err := os.Lstat(path)
	switch {
	case err == nil:
		fmt.Fprintf(w, "Dry run: would write %s to %s, replacing the existing file; nothing was written\n", what, path)
	case errors.Is(err, os.ErrNotExist):
		fmt.Fprintf(w, "Dry run: would write %s to new file %s; nothing was written\n", what, path)
	default:
		return fmt.Errorf("inspecting %s path %s: %w", what, path, err)
	}
	return nil
}

// baseline identity helpers reuse watch --health finding keys.
func healthCurrentFindings(report healthReport) []Finding {
	if len(report.allFindings) > 0 || report.Summary.Total == 0 {
		return report.allFindings
	}
	return report.Findings
}

func FindingIdentities(findings []Finding) []string {
	set := make(map[string]struct{}, len(findings))
	for _, finding := range findings {
		set[watchHealthFindingKey(finding)] = struct{}{}
	}
	identities := make([]string, 0, len(set))
	for identity := range set {
		identities = append(identities, identity)
	}
	sort.Strings(identities)
	return identities
}

func healthSummaryForFindings(findings []Finding) healthSummary {
	var summary healthSummary
	for _, finding := range findings {
		summary.add(finding.Severity, 1)
	}
	summary.Total = summary.Critical + summary.High + summary.Info
	return summary
}

func FindingIsNew(report healthReport, finding Finding) bool {
	if report.Baseline == nil || len(report.Baseline.NewIDs) == 0 {
		return false
	}
	_, ok := report.Baseline.NewIDs[watchHealthFindingKey(finding)]
	return ok
}
