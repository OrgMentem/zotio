// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestLibraryHealthTitleDuplicateCommandMergesTitleGroups(t *testing.T) {
	findings := duplicateTitleFindings(t, titleItem("A1", "journalArticle", "Same"), titleItem("A2", "journalArticle", "Same"))
	if len(findings) != 1 || findings[0].RecommendedAction.Command != "zotio items duplicates resolve --title" {
		t.Fatalf("findings = %+v, want the --title resolver", findings)
	}
}

func TestLibraryHealthPlanCoversMissingCitation(t *testing.T) {
	db := seedHealthStore(t)
	report, err := assembleHealthReport(context.Background(), db, newHealthCtx("vault", false), "vault", healthPresets["vault"], "", scopeResult{All: true, Expr: "library"})
	if err != nil {
		t.Fatalf("assembleHealthReport: %v", err)
	}
	for _, step := range report.RemediationPlan {
		if step.Command == "zotio items enrich --missing-citation --keys-from -" && slices.Contains(step.Keys, "P1") {
			return
		}
	}
	t.Fatalf("plan = %+v, want a missing_citation step with P1", report.RemediationPlan)
}

// `items move --from` removes one membership, and the write it sends still
// names the other stale one, so it cannot repair an item with two.
func TestLibraryHealthTwoStaleCollectionsRemedy(t *testing.T) {
	db := seedDeletedCollectionStore(t, true)
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"FFFF2345","version":1,"data":{"key":"FFFF2345","itemType":"journalArticle","title":"Two stale","collections":["TRSH2345","LIVE2345","UNKN2345"]}}`),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	report, err := assembleHealthReport(context.Background(), db, newHealthCtx("all", false), "all", []string{itemInDeletedCollectionKind}, "", scopeResult{All: true, Expr: "library"})
	if err != nil {
		t.Fatalf("assembleHealthReport: %v", err)
	}
	const want = `zotio items update FFFF2345 --collections '["LIVE2345"]'`
	for _, f := range report.Findings {
		if f.ItemKey == "FFFF2345" && f.RecommendedAction.Command != want {
			t.Errorf("command = %q, want %q", f.RecommendedAction.Command, want)
		}
	}
	found := false
	for _, step := range report.RemediationPlan {
		found = found || step.Command == want
		if strings.HasPrefix(step.Command, "zotio items move") && slices.Contains(step.Keys, "FFFF2345") {
			t.Errorf("plan step %q includes an item that the move cannot repair", step.Command)
		}
	}
	if !found {
		t.Errorf("plan = %+v, want %q", report.RemediationPlan, want)
	}
}
