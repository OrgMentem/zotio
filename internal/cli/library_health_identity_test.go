// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"zotio/internal/store"
)

// diffHealthBaseline diffs current against a baseline file holding identities.
func diffHealthBaseline(t *testing.T, identities []string, current []Finding) healthBaselineReport {
	t.Helper()
	path := filepath.Join(t.TempDir(), "baseline.json")
	data, err := json.Marshal(healthBaselineFile{SchemaVersion: 1, Identities: identities})
	if err != nil {
		t.Fatalf("marshal baseline: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write baseline: %v", err)
	}
	report := healthReport{allFindings: current, Summary: healthSummary{Total: len(current)}}
	for _, f := range current {
		report.Checks = append(report.Checks, healthCheckRun{Kind: f.Kind, Ran: true})
	}
	if err := applyHealthBaseline(&report, path, ""); err != nil {
		t.Fatalf("apply baseline: %v", err)
	}
	return *report.Baseline
}

func checkHealthDelta(t *testing.T, got healthBaselineReport, wantNew, wantResolved int) {
	t.Helper()
	if len(got.New) != wantNew || got.ResolvedCount != wantResolved {
		t.Errorf("delta = new %d resolved %d, want %d/%d (new: %+v)", len(got.New), got.ResolvedCount, wantNew, wantResolved, got.New)
	}
}

func retractionStatusFinding(status string) []Finding {
	return retractionHealthFindings([]retractionCheckFinding{{ItemKey: "RET", Status: status}}, FindingSource{})
}

func TestHealthIdentityRetractionAfterConcernIsNew(t *testing.T) {
	known := FindingIdentities(retractionStatusFinding("concern"))
	checkHealthDelta(t, diffHealthBaseline(t, known, retractionStatusFinding("retracted")), 1, 1)
	checkHealthDelta(t, diffHealthBaseline(t, known, retractionStatusFinding("concern")), 0, 0)
}

// A baseline written before the status was part of the identity cannot tell a
// concern from a retraction, so an upgrade keeps both known.
func TestHealthIdentityLegacyRetractionStaysKnown(t *testing.T) {
	legacy := []string{"retracted_item\x00item\x00RET"}
	for _, status := range []string{"concern", "retracted"} {
		checkHealthDelta(t, diffHealthBaseline(t, legacy, retractionStatusFinding(status)), 0, 0)
	}
}

func duplicateTitleFindings(t *testing.T, items ...string) []Finding {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	raw := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		raw = append(raw, json.RawMessage(item))
	}
	if _, _, err := db.UpsertBatch("items", raw); err != nil {
		t.Fatalf("seed: %v", err)
	}
	findings, _, err := runDuplicateCandidates(context.Background(), localQueryStore{db}, newHealthCtx("quick", false))
	if err != nil {
		t.Fatalf("duplicates: %v", err)
	}
	return findings
}

func titleItem(key, itemType, title string) string {
	return `{"key":"` + key + `","data":{"key":"` + key + `","itemType":"` + itemType + `","title":"` + title + `"}}`
}

func TestHealthIdentityTitleGroupsOfTwoItemTypesStayApart(t *testing.T) {
	articles := []string{titleItem("A1", "journalArticle", "Introduction"), titleItem("A2", "journalArticle", "Introduction")}
	known := FindingIdentities(duplicateTitleFindings(t, articles...))
	both := append(articles, titleItem("B1", "bookSection", "Introduction"), titleItem("B2", "bookSection", "Introduction"))
	checkHealthDelta(t, diffHealthBaseline(t, known, duplicateTitleFindings(t, both...)), 1, 0)
}

func TestHealthIdentityTitleGroupSurvivesCaseChange(t *testing.T) {
	two := []string{titleItem("A1", "journalArticle", "Deep learning"), titleItem("A2", "journalArticle", "Deep learning")}
	grown := duplicateTitleFindings(t, append(two, titleItem("A3", "journalArticle", "DEEP LEARNING"))...)
	checkHealthDelta(t, diffHealthBaseline(t, FindingIdentities(duplicateTitleFindings(t, two...)), grown), 0, 0)
	// The identity an older release wrote for the same group.
	checkHealthDelta(t, diffHealthBaseline(t, []string{"duplicate_candidates\x00group\x00title\x00Deep learning"}, grown), 0, 0)
}

func TestHealthIdentityTagDriftSurvivesCanonicalFlip(t *testing.T) {
	drift := func(canonical string) []Finding {
		return []Finding{{Kind: "tag_drift", Severity: sevHigh, Evidence: map[string]any{"canonical": canonical}}}
	}
	checkHealthDelta(t, diffHealthBaseline(t, FindingIdentities(drift("ML")), drift("ml")), 0, 0)
	checkHealthDelta(t, diffHealthBaseline(t, []string{"tag_drift\x00canonical\x00ML"}, drift("ml")), 0, 0)
}

func TestHealthIdentityStandaloneAttachmentSurvivesMovedDataDir(t *testing.T) {
	broken := func(path string, md5 string) []Finding {
		return []Finding{brokenAttachmentFinding(map[string]any{"key": "ATT1", "md5": md5}, path, "missing", FindingSource{})}
	}
	old := broken("/old/storage/ATT1/a.pdf", "")
	moved := broken("/new/storage/ATT1/a.pdf", "d41d8cd9")
	checkHealthDelta(t, diffHealthBaseline(t, FindingIdentities(old), moved), 0, 0)
	evidence, err := json.Marshal(old[0].Evidence)
	if err != nil {
		t.Fatalf("marshal evidence: %v", err)
	}
	checkHealthDelta(t, diffHealthBaseline(t, []string{"broken_attachment_file\x00evidence\x00" + string(evidence)}, moved), 0, 0)
}
