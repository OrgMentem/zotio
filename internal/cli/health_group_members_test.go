// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func doiGroupFinding(keys ...string) []Finding {
	return []Finding{{Kind: "duplicate_candidates", Severity: sevHigh, Evidence: map[string]any{
		"group": "doi", "value": "10.1000/x", "count": len(keys), "keys": keys,
	}}}
}

func tagGroupFinding(canonical string, aliases ...string) []Finding {
	return []Finding{{Kind: "tag_drift", Severity: sevHigh, Evidence: map[string]any{
		"canonical": canonical, "aliases": aliases,
	}}}
}

// diffGroupBaseline writes known as a baseline file and diffs current against it.
func diffGroupBaseline(t *testing.T, known, current []Finding) healthBaselineReport {
	t.Helper()
	path := filepath.Join(t.TempDir(), "baseline.json")
	if err := writeHealthBaseline(path, "quick", "library", "", known, nil); err != nil {
		t.Fatalf("write baseline: %v", err)
	}
	report := healthReport{allFindings: current, Summary: healthSummary{Total: len(current)}}
	report.Scope.Expr = "library"
	for _, f := range current {
		report.Checks = append(report.Checks, healthCheckRun{Kind: f.Kind, Ran: true})
	}
	if err := applyHealthBaseline(&report, path, ""); err != nil {
		t.Fatalf("apply baseline: %v", err)
	}
	return *report.Baseline
}

func TestHealthBaselineGroupIsNewOnlyWhenItGainsAMember(t *testing.T) {
	for _, tc := range []struct {
		name           string
		known, current []Finding
		wantNew        int
	}{
		{"duplicate unchanged, other order", doiGroupFinding("A", "B"), doiGroupFinding("B", "A"), 0},
		{"duplicate gains", doiGroupFinding("A", "B"), doiGroupFinding("A", "B", "C"), 1},
		{"duplicate loses", doiGroupFinding("A", "B", "C"), doiGroupFinding("A", "C"), 0},
		{"duplicate swaps at equal size", doiGroupFinding("A", "B"), doiGroupFinding("A", "C"), 1},
		{"tag canonical flips", tagGroupFinding("ML", "ml"), tagGroupFinding("ml", "ML"), 0},
		{"tag gains a spelling", tagGroupFinding("ML", "ml"), tagGroupFinding("ml", "ML", "Ml"), 1},
		{"tag loses a spelling", tagGroupFinding("ML", "Ml", "ml"), tagGroupFinding("ml", "ML"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A group that grew is still there, so it never counts as resolved.
			checkHealthDelta(t, diffGroupBaseline(t, tc.known, tc.current), tc.wantNew, 0)
		})
	}
}

func TestHealthGroupGainedAcceptsUnsortedBaselineMembers(t *testing.T) {
	known := []string{"B", "A"}
	if healthGroupGained(doiGroupFinding("A", "B")[0], known) {
		t.Fatal("an unchanged duplicate group would trip --fail-on-new")
	}
	if !healthGroupGained(doiGroupFinding("A", "C")[0], known) {
		t.Fatal("the new member C would pass --fail-on-new")
	}
}

// A baseline of an older release has no members and keeps its old rule.
func TestHealthBaselineWithoutMembersKeepsGrownGroupsKnown(t *testing.T) {
	for _, pair := range [][2][]Finding{
		{doiGroupFinding("A", "B"), doiGroupFinding("A", "B", "C")},
		{tagGroupFinding("ML", "ml"), tagGroupFinding("ML", "ml", "Ml")},
	} {
		checkHealthDelta(t, diffHealthBaseline(t, FindingIdentities(pair[0]), pair[1]), 0, 0)
	}
}

// A check that did not run keeps the members its groups had, or the group
// would fall back to the old rule after one narrower run.
func TestWriteHealthBaselineCarriesMembersOfUnobservedGroups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.json")
	write := func(findings []Finding, observed map[string]bool) healthBaselineFile {
		t.Helper()
		if err := writeHealthBaseline(path, "quick", "library", "", findings, observed); err != nil {
			t.Fatalf("write baseline: %v", err)
		}
		file, _, err := readHealthBaseline(path)
		if err != nil {
			t.Fatalf("read baseline: %v", err)
		}
		return file
	}
	id := watchHealthFindingKey(doiGroupFinding("B", "A")[0])
	write(doiGroupFinding("B", "A"), nil)
	if got := write(nil, map[string]bool{"tag_drift": true}).GroupMembers[id]; !slices.Equal(got, []string{"A", "B"}) {
		t.Errorf("members after an unobserved run = %q, want A and B", got)
	}
	if got := write(nil, map[string]bool{"duplicate_candidates": true}).GroupMembers; len(got) != 0 {
		t.Errorf("members after the group was resolved = %q, want none", got)
	}
}

func groupItem(key, doi, tag string) json.RawMessage {
	return json.RawMessage(`{"key":"` + key + `","version":1,"data":{"key":"` + key + `","itemType":"journalArticle","title":"Shared Work ` + doi + `","DOI":"` + doi + `","tags":[{"tag":"` + tag + `"}]}}`)
}

func TestLibraryHealthFailOnNewGatesAGrownDuplicateGroup(t *testing.T) {
	home := seedBaselineHealthCommandStore(t)
	t.Setenv("ZOTERO_USER_ID", "")
	t.Setenv("ZOTERO_BASE_URL", "https://api.zotero.org/users/111")
	upsertBaselineHealthItems(t, groupItem("G1", "10.1000/x", "graph"), groupItem("G2", "10.1000/x", "graph"))
	path := filepath.Join(home, "baseline.json")
	reportPath := filepath.Join(home, "report.json")
	accept := []string{"--for", "citation", "--fail-on", "none", "--baseline", path, "--write-baseline", path}
	gate := append(slices.Clone(accept), "--fail-on-new", "high", "--report", reportPath)
	if _, err := runLibraryHealthBaselineCmd(t, nil, accept...); err != nil {
		t.Fatalf("write baseline: %v", err)
	}
	if _, err := runLibraryHealthBaselineCmd(t, nil, gate...); err != nil {
		t.Fatalf("unchanged library = %v, want a pass", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// The third copy is complete, so only its groups can fail the gate.
	third := `{"key":"G3","version":1,"data":{"key":"G3","itemType":"journalArticle","title":"Shared Work 10.1000/x","creators":[{"lastName":"Doe"}],"date":"2020","publicationTitle":"J","DOI":"10.1000/x","extra":"Citation Key: third2020"}}`
	upsertBaselineHealthItems(t, json.RawMessage(third))
	if _, err := runLibraryHealthBaselineCmd(t, nil, gate...); err == nil || ExitCode(err) != 11 {
		t.Fatalf("third copy = %v, want exit 11", err)
	}
	report := readHealthBaselineReportFile(t, reportPath)
	for _, f := range report.Baseline.New {
		if f.Kind != "duplicate_candidates" {
			t.Errorf("unexpected new finding %+v", f)
		}
	}
	if report.Baseline.ResolvedCount != 0 {
		t.Errorf("resolved = %d, want 0", report.Baseline.ResolvedCount)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Errorf("failed gate changed the baseline (%v)", err)
	}

	if _, err := runLibraryHealthBaselineCmd(t, nil, accept...); err != nil {
		t.Fatalf("accepting run: %v", err)
	}
	if _, err := runLibraryHealthBaselineCmd(t, nil, gate...); err != nil {
		t.Fatalf("after accepting the third copy = %v, want a pass", err)
	}
}

// Only --for all checks tag drift, and its gate needs the CrossRef check, so
// this reads the delta instead of the exit code.
func TestLibraryHealthBaselineReportsAGrownTagGroup(t *testing.T) {
	path := writeAllHealthBaseline(t)
	upsertBaselineHealthItems(t, groupItem("G3", "10.1000/other", "Ai"))
	isDrift := func(f Finding) bool { return f.Kind == "tag_drift" }
	if report := rewriteHealthBaseline(t, path, "--for", "all"); !slices.ContainsFunc(report.Baseline.New, isDrift) {
		t.Errorf("new = %+v, want the tag group that gained a spelling", report.Baseline.New)
	}
	if report := rewriteHealthBaseline(t, path, "--for", "all"); len(report.Baseline.New) != 0 {
		t.Errorf("new after the rewrite = %+v, want none", report.Baseline.New)
	}
}

// watch applies the same rule on stdout and in the webhook, and a failed POST
// keeps the grown group for the next cycle.
func TestWatchHealthReportsAGrownGroupOnce(t *testing.T) {
	oldAllow := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllow) })
	status := http.StatusNoContent
	var received []byte
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
	}))
	t.Cleanup(hook.Close)

	seedWatchHealthDefaultStore(t, []json.RawMessage{groupItem("G1", "10.1000/x", "graph"), groupItem("G2", "10.1000/x", "graph")})
	monitor := &watchHealthMonitor{enabled: true, preset: "quick", kinds: []string{"duplicate_candidates"}, flags: &rootFlags{}, webhook: hook.URL}
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cycle := func() (string, watchHealthWebhookPayload) {
		t.Helper()
		out.Reset()
		monitor.run(context.Background(), cmd, time.Date(2026, 7, 6, 12, 0, 0, 0, time.UTC))
		var payload watchHealthWebhookPayload
		if err := json.Unmarshal(received, &payload); err != nil {
			t.Fatalf("decode webhook payload: %v", err)
		}
		return out.String(), payload
	}
	const line = "[health] new high duplicate_candidates doi:10.1000/x"
	cycle()

	upsertWatchHealthDefaultStore(t, []json.RawMessage{groupItem("G3", "10.1000/x", "graph")})
	status = http.StatusInternalServerError
	if got, payload := cycle(); !strings.Contains(got, line) || !strings.Contains(got, "resolved_count 0") || len(payload.New) == 0 {
		t.Fatalf("grown group: stdout %q, webhook new %+v, want it in both", got, payload.New)
	}
	status = http.StatusNoContent
	if got, payload := cycle(); strings.Contains(got, line) || len(payload.New) == 0 {
		t.Fatalf("after a failed POST: stdout %q, webhook new %+v, want only the webhook to repeat it", got, payload.New)
	}
	if got, payload := cycle(); strings.Contains(got, line) || len(payload.New) != 0 {
		t.Fatalf("unchanged cycle: stdout %q, webhook new %+v, want neither", got, payload.New)
	}
}
