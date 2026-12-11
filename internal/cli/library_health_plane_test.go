// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	healthPlaneWebBase     = "https://api.zotero.org/users/111"
	healthPlaneDesktopBase = "http://localhost:23119/api/users/0"
)

// seedHealthPlaneStore isolates the run like seedBaselineHealthCommandStore
// and seeds only the given items, so a test can pick a clean library.
func seedHealthPlaneStore(t *testing.T, base string, items ...json.RawMessage) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTIO_DEMO", "")
	t.Setenv("ZOTERO_DATA_DIR", "")
	t.Setenv("ZOTERO_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("ZOTERO_USER_ID", "")
	t.Setenv("ZOTERO_BASE_URL", base)
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })
	upsertBaselineHealthItems(t, items...)
	return home
}

// healthPlaneCleanItems has no citekey conflict and no duplicate, so the quick
// preset's gate is decided by the attachment check alone.
func healthPlaneCleanItems() []json.RawMessage {
	return []json.RawMessage{
		json.RawMessage(`{"key":"P2","version":1,"data":{"key":"P2","itemType":"journalArticle","title":"Complete","creators":[{"lastName":"Doe"}],"date":"2020","publicationTitle":"Journal X","DOI":"10/p2","abstractNote":"abs","tags":[{"tag":"x"}],"extra":"Citation Key: doe2020"}}`),
		json.RawMessage(`{"key":"A2","version":1,"data":{"key":"A2","itemType":"attachment","parentItem":"P2","contentType":"application/pdf"}}`),
	}
}

func decodeHealthPlaneReport(t *testing.T, stdout string) healthReport {
	t.Helper()
	var report healthReport
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("stdout is not one JSON report: %v\n%s", err, stdout)
	}
	return report
}

func assertBrokenAttachmentNotApplicable(t *testing.T, report healthReport) {
	t.Helper()
	if len(report.NotApplicable) != 1 || report.NotApplicable[0].Kind != "broken_attachment_file" || !strings.Contains(report.NotApplicable[0].Reason, "api.zotero.org") {
		t.Fatalf("not_applicable = %+v, want broken_attachment_file naming the Web base", report.NotApplicable)
	}
	for _, skip := range report.Skipped {
		if skip.Kind == "broken_attachment_file" {
			t.Fatalf("skipped = %+v, want broken_attachment_file only under not_applicable", report.Skipped)
		}
	}
	i := slices.IndexFunc(report.Checks, func(c healthCheckRun) bool { return c.Kind == "broken_attachment_file" })
	if i < 0 || !report.Checks[i].NotApplicable || report.Checks[i].Skipped || report.Checks[i].Ran {
		t.Fatalf("checks = %+v, want broken_attachment_file marked not_applicable only", report.Checks)
	}
}

// On a Web-only setup the quick preset's attachment check has no local files
// to verify: the gate is decided by findings (0 or 11), never exit 9.
func TestLibraryHealthWebPlaneQuickGateIsDecidedByFindings(t *testing.T) {
	t.Run("clean library passes", func(t *testing.T) {
		seedHealthPlaneStore(t, healthPlaneWebBase, healthPlaneCleanItems()...)
		for _, failOn := range []string{sevHigh, sevCritical} {
			stdout, err := runLibraryHealthBaselineCmd(t, nil, "--fail-on", failOn)
			if err != nil {
				t.Fatalf("--fail-on %s on the Web plane = %v (exit %d), want exit 0", failOn, err, ExitCode(err))
			}
			report := decodeHealthPlaneReport(t, stdout)
			assertBrokenAttachmentNotApplicable(t, report)
			if report.Gate == nil || report.Gate.Status != "passed" {
				t.Fatalf("gate = %+v, want passed", report.Gate)
			}
		}
	})
	t.Run("findings fail the gate", func(t *testing.T) {
		seedHealthPlaneStore(t, healthPlaneWebBase, baselineSeedHealthItems()...)
		stdout, err := runLibraryHealthBaselineCmd(t, nil, "--fail-on", sevHigh)
		if code := ExitCode(err); code != 11 {
			t.Fatalf("--fail-on high with findings on the Web plane exit = %d (%v), want 11", code, err)
		}
		report := decodeHealthPlaneReport(t, stdout)
		assertBrokenAttachmentNotApplicable(t, report)
		if report.Gate == nil || report.Gate.Status != "failed" {
			t.Fatalf("gate = %+v, want failed", report.Gate)
		}
	})
}

// The JSON report only gains fields: every field a consumer read before is
// still present on the Web plane, next to the new not_applicable list.
func TestLibraryHealthWebPlaneJSONKeepsExistingFields(t *testing.T) {
	seedHealthPlaneStore(t, healthPlaneWebBase, healthPlaneCleanItems()...)
	stdout, err := runLibraryHealthBaselineCmd(t, nil, "--fail-on", sevHigh)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, key := range []string{"schema_version", "scope", "preset", "checks", "findings", "summary", "gate", "not_applicable"} {
		if _, ok := doc[key]; !ok {
			t.Errorf("report lacks %q: %s", key, stdout)
		}
	}
	checks, _ := doc["checks"].([]any)
	for _, raw := range checks {
		check, _ := raw.(map[string]any)
		for _, key := range []string{"kind", "ran", "count"} {
			if _, ok := check[key]; !ok {
				t.Errorf("check %v lacks %q", check, key)
			}
		}
	}
}

// On the desktop plane the attachment check exists; with Zotero not verified
// it stays a gate-blocking skip (exit 9) with its remediation.
func TestLibraryHealthDesktopPlaneSkippedAttachmentCheckStillBlocks(t *testing.T) {
	seedHealthPlaneStore(t, healthPlaneDesktopBase, healthPlaneCleanItems()...)
	stdout, err := runLibraryHealthBaselineCmd(t, nil, "--fail-on", sevHigh)
	if code := ExitCode(err); code != 9 {
		t.Fatalf("--fail-on high on the desktop plane exit = %d (%v), want 9", code, err)
	}
	report := decodeHealthPlaneReport(t, stdout)
	if len(report.NotApplicable) != 0 {
		t.Fatalf("not_applicable = %+v, want none on the desktop plane", report.NotApplicable)
	}
	i := slices.IndexFunc(report.Skipped, func(s healthSkip) bool { return s.Kind == "broken_attachment_file" })
	if i < 0 || !slices.ContainsFunc(report.Skipped[i].Remediation, func(r healthRemediation) bool { return strings.Contains(r.Command, "--verify-files") }) {
		t.Fatalf("skipped = %+v, want broken_attachment_file with the --verify-files remediation", report.Skipped)
	}
	if report.Gate == nil || report.Gate.Status != "indeterminate" {
		t.Fatalf("gate = %+v, want indeterminate", report.Gate)
	}
}

// An explicit --verify-files asks for something a Web-only setup cannot do,
// so it is still refused rather than reported as not applicable.
func TestLibraryHealthWebPlaneExplicitVerifyFilesIsRefused(t *testing.T) {
	seedHealthPlaneStore(t, healthPlaneWebBase, healthPlaneCleanItems()...)
	_, err := runLibraryHealthBaselineCmd(t, nil, "--verify-files")
	if code := ExitCode(err); code != 9 {
		t.Fatalf("--verify-files on the Web plane exit = %d (%v), want 9", code, err)
	}
}

// --fail-on-new follows the same rule as --fail-on on each plane.
func TestLibraryHealthFailOnNewFollowsThePlane(t *testing.T) {
	gateRun := func(t *testing.T, base string) (string, error) {
		t.Helper()
		home := seedHealthPlaneStore(t, base, healthPlaneCleanItems()...)
		baselinePath := filepath.Join(home, "b.json")
		if _, err := runLibraryHealthBaselineCmd(t, nil, "--fail-on", "none", "--write-baseline", baselinePath); err != nil {
			t.Fatalf("write baseline: %v", err)
		}
		return runLibraryHealthBaselineCmd(t, nil, "--fail-on", "none", "--baseline", baselinePath, "--fail-on-new", sevHigh)
	}
	t.Run("web passes", func(t *testing.T) {
		stdout, err := gateRun(t, healthPlaneWebBase)
		if err != nil {
			t.Fatalf("--fail-on-new high on the Web plane = %v (exit %d), want exit 0", err, ExitCode(err))
		}
		assertBrokenAttachmentNotApplicable(t, decodeHealthPlaneReport(t, stdout))
	})
	t.Run("web new finding fails", func(t *testing.T) {
		home := seedHealthPlaneStore(t, healthPlaneWebBase, healthPlaneCleanItems()...)
		baselinePath := filepath.Join(home, "b.json")
		if _, err := runLibraryHealthBaselineCmd(t, nil, "--fail-on", "none", "--write-baseline", baselinePath); err != nil {
			t.Fatalf("write baseline: %v", err)
		}
		upsertBaselineHealthItems(t, baselineSeedHealthItems()...)
		_, err := runLibraryHealthBaselineCmd(t, nil, "--fail-on", "none", "--baseline", baselinePath, "--fail-on-new", sevHigh)
		if code := ExitCode(err); code != 11 {
			t.Fatalf("--fail-on-new high with new findings on the Web plane exit = %d (%v), want 11", code, err)
		}
	})
	t.Run("desktop still blocks", func(t *testing.T) {
		_, err := gateRun(t, healthPlaneDesktopBase)
		if code := ExitCode(err); code != 9 {
			t.Fatalf("--fail-on-new high on the desktop plane exit = %d (%v), want 9", code, err)
		}
	})
}

// A not-applicable check observed nothing: identities of its kind in the
// baseline (written on the desktop plane) are neither resolved nor dropped.
func TestLibraryHealthNotApplicableCheckKeepsBaselineIdentities(t *testing.T) {
	home := seedHealthPlaneStore(t, healthPlaneWebBase, healthPlaneCleanItems()...)
	baselinePath := filepath.Join(home, "b.json")
	if _, err := runLibraryHealthBaselineCmd(t, nil, "--fail-on", "none", "--write-baseline", baselinePath); err != nil {
		t.Fatalf("write baseline: %v", err)
	}
	prior, _, err := readHealthBaseline(baselinePath)
	if err != nil {
		t.Fatalf("read baseline: %v", err)
	}
	broken := "broken_attachment_file\x00item\x00P2"
	prior.Identities = append(prior.Identities, broken)
	data, err := json.Marshal(prior)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(baselinePath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	reportPath := filepath.Join(home, "report.json")
	if _, err := runLibraryHealthBaselineCmd(t, nil, "--fail-on", "none", "--baseline", baselinePath, "--write-baseline", baselinePath, "--report", reportPath); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if report := readHealthBaselineReportFile(t, reportPath); report.Baseline == nil || report.Baseline.ResolvedCount != 0 {
		t.Fatalf("baseline block = %+v, want the not-applicable identity not counted resolved", report.Baseline)
	}
	after, _, err := readHealthBaseline(baselinePath)
	if err != nil || !slices.Contains(after.Identities, broken) {
		t.Fatalf("rewritten identities = %q (%v), want the not-applicable identity carried forward", after.Identities, err)
	}
}
