// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"testing"
)

func TestHealthBadgeWithSkippedCheckIsNotGreen(t *testing.T) {
	skipped := []healthSkip{{Kind: "broken_attachment_file"}}
	for name, report := range map[string]healthReport{
		"no findings":     {Skipped: skipped},
		"no new findings": {Skipped: skipped, Baseline: &healthBaselineReport{Established: true}},
	} {
		badge := healthBadgeForReport(report, "bibliography")
		if badge.Color == "brightgreen" || badge.Message == "healthy" || badge.Message == "no new findings" {
			t.Errorf("%s with a skipped check: badge = %+v", name, badge)
		}
	}
}

func TestLibraryHealthScopedTagDriftIsNotApplicable(t *testing.T) {
	db := seedHealthStore(t)
	report, err := assembleHealthReport(context.Background(), db, newHealthCtx("all", false), "all", []string{"tag_drift"}, sevHigh,
		scopeResult{Type: "tag", Expr: "tag:z", Keys: []string{"D1", "D2"}})
	if err != nil {
		t.Fatalf("assembleHealthReport: %v", err)
	}
	if len(report.Checks) != 1 || report.Checks[0].Ran || !report.Checks[0].NotApplicable {
		t.Errorf("checks = %+v, want tag_drift not applicable", report.Checks)
	}
	if len(report.NotApplicable) != 1 || report.NotApplicable[0].Reason == "" {
		t.Errorf("not_applicable = %+v, want one reason", report.NotApplicable)
	}
}
