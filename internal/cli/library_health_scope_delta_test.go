// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const tagDriftIdentity = "tag_drift\x00canonical\x00ai"

func writeAllHealthBaseline(t *testing.T) string {
	t.Helper()
	home := seedBaselineHealthCommandStore(t)
	path := filepath.Join(home, "baseline.json")
	if _, err := runLibraryHealthBaselineCmd(t, nil, "--for", "all", "--fail-on", "none", "--write-baseline", path); err != nil {
		t.Fatalf("write baseline: %v", err)
	}
	if !slices.Contains(readHealthIdentities(t, path), tagDriftIdentity) {
		t.Fatalf("seed baseline lacks %q", tagDriftIdentity)
	}
	return path
}

func rewriteHealthBaseline(t *testing.T, path string, args ...string) healthReport {
	t.Helper()
	reportPath := filepath.Join(filepath.Dir(path), "report.json")
	args = append(args, "--fail-on", "none", "--baseline", path, "--write-baseline", path, "--report", reportPath)
	if _, err := runLibraryHealthBaselineCmd(t, nil, args...); err != nil {
		t.Fatalf("health %v: %v", args, err)
	}
	return readHealthBaselineReportFile(t, reportPath)
}

func TestLibraryHealthBaselineUnselectedChecksAreUnobserved(t *testing.T) {
	path := writeAllHealthBaseline(t)
	report := rewriteHealthBaseline(t, path, "--for", "citation")
	if report.Baseline.ResolvedCount != 0 {
		t.Errorf("resolved = %d, want 0: nothing changed in the library", report.Baseline.ResolvedCount)
	}
	if !slices.Contains(readHealthIdentities(t, path), tagDriftIdentity) {
		t.Errorf("rewrite dropped the identity of a check the run did not select")
	}
}

func TestLibraryHealthBaselineOtherScopeResolvesNothing(t *testing.T) {
	path := writeAllHealthBaseline(t)
	report := rewriteHealthBaseline(t, path, "--for", "citation", "--scope", "tag:z")
	if report.Baseline.ResolvedCount != 0 {
		t.Errorf("resolved = %d, want 0 across scopes", report.Baseline.ResolvedCount)
	}
	if !slices.ContainsFunc(report.Warnings, func(w string) bool { return strings.Contains(w, `scope "library"`) }) {
		t.Errorf("warnings = %q, want the scope mismatch", report.Warnings)
	}
	// The rewrite keeps only what this scope observed for the checks it ran,
	// so an out-of-scope finding can never pass as known later.
	if slices.Contains(readHealthIdentities(t, path), "missing_citation\x00item\x00p1") {
		t.Errorf("out-of-scope identity survived the rewrite")
	}
	// The same scope again resolves nothing and warns nothing.
	again := rewriteHealthBaseline(t, path, "--for", "citation", "--scope", "tag:z")
	if slices.ContainsFunc(again.Warnings, func(w string) bool { return strings.Contains(w, "scope") }) {
		t.Errorf("warnings = %q, want none for a matching scope", again.Warnings)
	}
	// Nor does a wider preset: the file holds no library-wide identity of a
	// check the first scoped run left out.
	if wider := rewriteHealthBaseline(t, path, "--for", "all", "--scope", "tag:z"); wider.Baseline.ResolvedCount != 0 {
		t.Errorf("resolved = %d after the scope change, want 0", wider.Baseline.ResolvedCount)
	}
}
