// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/store"
)

// seedHealthStore builds a store exercising every local check kind:
//   - P1: bare journalArticle (missing citekey, citation core, DOI, abstract, tags, PDF)
//   - P2 + A2: a complete journalArticle with a PDF child (clean control)
//   - C1/C2: share a Better BibTeX citation key (citekey_conflict)
//   - D1/D2: share a DOI (duplicate_candidates)
//   - T1/T2: tag "AI" vs "ai" (tag_drift)
func seedHealthStore(t *testing.T) localQueryStore {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	items := []json.RawMessage{
		json.RawMessage(`{"key":"P1","version":1,"data":{"key":"P1","itemType":"journalArticle","title":"P1"}}`),
		json.RawMessage(`{"key":"P2","version":1,"data":{"key":"P2","itemType":"journalArticle","title":"Complete","creators":[{"lastName":"Doe"}],"date":"2020","publicationTitle":"Journal X","DOI":"10.1234/p2","abstractNote":"abs","tags":[{"tag":"x"}],"extra":"Citation Key: doe2020"}}`),
		json.RawMessage(`{"key":"A2","version":1,"data":{"key":"A2","itemType":"attachment","parentItem":"P2","contentType":"application/pdf","linkMode":"imported_file","filename":"paper.pdf"}}`),
		json.RawMessage(`{"key":"C1","version":1,"data":{"key":"C1","itemType":"journalArticle","title":"Conflict One","creators":[{"lastName":"A"}],"date":"2021","publicationTitle":"J","DOI":"10.1234/c1","abstractNote":"a","tags":[{"tag":"y"}],"extra":"Citation Key: same2021"}}`),
		json.RawMessage(`{"key":"C2","version":1,"data":{"key":"C2","itemType":"journalArticle","title":"Conflict Two","creators":[{"lastName":"B"}],"date":"2021","publicationTitle":"J","DOI":"10.1234/c2","abstractNote":"a","tags":[{"tag":"y"}],"extra":"Citation Key: same2021"}}`),
		json.RawMessage(`{"key":"D1","version":1,"data":{"key":"D1","itemType":"journalArticle","title":"Dup A","creators":[{"lastName":"C"}],"date":"2018","publicationTitle":"J","DOI":"10.1234/dup","abstractNote":"a","tags":[{"tag":"z"}],"extra":"Citation Key: dupa2018"}}`),
		json.RawMessage(`{"key":"D2","version":1,"data":{"key":"D2","itemType":"journalArticle","title":"Dup A.","creators":[{"lastName":"D"}],"date":"2018","publicationTitle":"J","DOI":"10.1234/dup","abstractNote":"a","tags":[{"tag":"z"}],"extra":"Citation Key: dupb2018"}}`),
		json.RawMessage(`{"key":"T1","version":1,"data":{"key":"T1","itemType":"journalArticle","title":"Tag One","tags":[{"tag":"AI"}]}}`),
		json.RawMessage(`{"key":"T2","version":1,"data":{"key":"T2","itemType":"journalArticle","title":"Tag Two","tags":[{"tag":"ai"}]}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return localQueryStore{db}
}

func newHealthCtx(preset string, verifyFiles bool) *healthContext {
	return &healthContext{
		src:         FindingSource{Kind: "local"},
		preset:      preset,
		verifyFiles: verifyFiles,
		flags:       &rootFlags{},
	}
}

func findingKinds(report healthReport) map[string]int {
	got := map[string]int{}
	for _, f := range report.Findings {
		got[f.Kind]++
	}
	return got
}

func TestLibraryHealthComposesAllChecks(t *testing.T) {
	db := seedHealthStore(t)
	report, err := assembleHealthReport(context.Background(), db, newHealthCtx("all", false), "all", healthPresets["all"], "", scopeResult{All: true, Expr: "library"})
	if err != nil {
		t.Fatalf("assembleHealthReport: %v", err)
	}

	got := findingKinds(report)
	for _, want := range []string{
		"citekey_missing", "citekey_conflict", "missing_citation", "missing_doi",
		"missing_abstract", "missing_tags", "missing_pdf", "duplicate_candidates", "tag_drift",
	} {
		if got[want] == 0 {
			t.Errorf("expected at least one %q finding, got none (%v)", want, got)
		}
	}
	if got["citekey_conflict"] != 2 {
		t.Errorf("citekey_conflict = %d, want 2 (C1+C2 share a key)", got["citekey_conflict"])
	}

	// The live opt-in checks (broken attachments, retraction probe) must be
	// loudly skipped, not silently dropped.
	skips := map[string]healthSkip{}
	for _, s := range report.Skipped {
		skips[s.Kind] = s
	}
	if len(report.Skipped) != 2 {
		t.Fatalf("expected broken_attachment_file + retracted_item skips, got %+v", report.Skipped)
	}
	if s, ok := skips["broken_attachment_file"]; !ok || s.Precondition != "live_local_api" {
		t.Errorf("broken_attachment_file skip = %+v, want live_local_api precondition", s)
	}
	if s, ok := skips["retracted_item"]; !ok || s.Precondition == "" {
		t.Errorf("retracted_item skip = %+v, want a named precondition", s)
	}
	for kind, s := range skips {
		if len(s.Remediation) == 0 {
			t.Errorf("%s skip must carry remediation steps", kind)
		}
	}

	plan := map[string]healthRemediationPlanStep{}
	for _, step := range report.RemediationPlan {
		plan[step.Kind] = step
		if !step.Preview {
			t.Errorf("remediation step %s is not preview-first: %+v", step.Kind, step)
		}
	}
	if step := plan["missing_doi"]; step.Command != "zotio items enrich --missing-doi --keys-from -" || !step.Scoped || len(step.Keys) == 0 {
		t.Errorf("missing_doi remediation step = %+v, want scoped keys-from command", step)
	}
	if step := plan["missing_abstract"]; step.Command != "zotio items enrich --missing-abstract --keys-from -" || !step.Scoped || len(step.Keys) == 0 {
		t.Errorf("missing_abstract remediation step = %+v, want scoped keys-from command", step)
	}
	if step := plan["missing_pdf"]; step.Command != "zotio items enrich --missing-pdf --keys-from -" || !step.Scoped || len(step.Keys) == 0 {
		t.Errorf("missing_pdf remediation step = %+v, want scoped keys-from command", step)
	}
	if step := plan["duplicate_candidates"]; step.Command == "" || step.Scoped {
		t.Errorf("duplicate remediation step = %+v, want broad delegated preview command", step)
	}
	if step := plan["tag_drift"]; step.Command != "zotio tags audit fix" || step.Scoped {
		t.Errorf("tag remediation step = %+v, want broad tag-audit preview", step)
	}

	// No --fail-on -> no gate, regardless of how many findings exist.
	if report.Gate != nil {
		t.Errorf("gate should be nil without --fail-on, got %+v", report.Gate)
	}
	if err := healthGateExitError(report); err != nil {
		t.Errorf("no gate -> nil exit error, got %v", err)
	}
}

func TestLibraryHealthGateFailsExit11(t *testing.T) {
	db := seedHealthStore(t)
	report, err := assembleHealthReport(context.Background(), db, newHealthCtx("citation", false), "citation", healthPresets["citation"], sevHigh, scopeResult{All: true, Expr: "library"})
	if err != nil {
		t.Fatalf("assembleHealthReport: %v", err)
	}
	if report.Gate == nil || report.Gate.Status != "failed" {
		t.Fatalf("gate = %+v, want status failed", report.Gate)
	}
	exitErr := healthGateExitError(report)
	if exitErr == nil {
		t.Fatal("expected a gate exit error")
	}
	if code := ExitCode(exitErr); code != 11 {
		t.Errorf("gate failure exit code = %d, want 11", code)
	}
}

func TestLibraryHealthGateIndeterminateExit9(t *testing.T) {
	db := seedHealthStore(t)
	// quick includes broken_attachment_file (critical, live). Without --verify-files
	// it is skipped; with --fail-on critical the gate cannot be certified -> exit 9.
	report, err := assembleHealthReport(context.Background(), db, newHealthCtx("quick", false), "quick", healthPresets["quick"], sevCritical, scopeResult{All: true, Expr: "library"})
	if err != nil {
		t.Fatalf("assembleHealthReport: %v", err)
	}
	if report.Gate == nil || report.Gate.Status != "indeterminate" {
		t.Fatalf("gate = %+v, want status indeterminate", report.Gate)
	}
	if code := ExitCode(healthGateExitError(report)); code != 9 {
		t.Errorf("indeterminate gate exit code = %d, want 9", code)
	}
}

func TestLibraryHealthCleanStorePassesGate(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	items := []json.RawMessage{
		json.RawMessage(`{"key":"P2","version":1,"data":{"key":"P2","itemType":"journalArticle","title":"Complete","creators":[{"lastName":"Doe"}],"date":"2020","publicationTitle":"Journal X","DOI":"10.1234/p2","abstractNote":"abs","tags":[{"tag":"x"}],"extra":"Citation Key: doe2020"}}`),
		json.RawMessage(`{"key":"A2","version":1,"data":{"key":"A2","itemType":"attachment","parentItem":"P2","contentType":"application/pdf"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	qs := localQueryStore{db}

	report, err := assembleHealthReport(context.Background(), qs, newHealthCtx("citation", false), "citation", healthPresets["citation"], sevHigh, scopeResult{All: true, Expr: "library"})
	if err != nil {
		t.Fatalf("assembleHealthReport: %v", err)
	}
	if report.Summary.Total != 0 {
		t.Errorf("clean store should have no findings, got %d (%v)", report.Summary.Total, findingKinds(report))
	}
	if report.Gate == nil || report.Gate.Status != "passed" {
		t.Fatalf("gate = %+v, want status passed", report.Gate)
	}
	if err := healthGateExitError(report); err != nil {
		t.Errorf("passed gate -> nil exit error, got %v", err)
	}
}

// The live check probed "/", which the client resolves against a base ending
// in /users/0. Zotero answers /api/users/0/ with 404 and only /api/ with 200,
// so the probe failed whether or not Zotero was running and this sevCritical
// check skipped forever. Verified live on 2026-09-10: with Zotero running,
// the old probe still skipped; the library endpoint reported 179 broken
// attachments. Port 23119 belongs to the running Zotero, so the endpoint
// choice is pinned here rather than exercised over a socket.
func TestBrokenAttachmentProbeUsesALibraryEndpoint(t *testing.T) {
	path := brokenAttachmentProbe()
	if path == "/" || path == "" {
		t.Fatalf("probe path = %q; a bare root resolves to /api/users/0/, which Zotero 404s", path)
	}
	if !strings.HasPrefix(path, "/items?") {
		t.Fatalf("probe path = %q, want a library-relative items path", path)
	}
	// Cheap: the probe proves reachability, so it must not pull a page of
	// items on every health run.
	if !strings.Contains(path, "limit=1") {
		t.Errorf("probe path = %q, want limit=1", path)
	}
}

func TestBrokenAttachmentSkipsLoudlyWithoutVerifyFiles(t *testing.T) {
	findings, skip, err := runBrokenAttachmentFile(context.Background(), localQueryStore{}, newHealthCtx("systematic-review", false))
	if err != nil {
		t.Fatalf("runBrokenAttachmentFile: %v", err)
	}
	if findings != nil {
		t.Errorf("expected no findings when skipped, got %v", findings)
	}
	if skip == nil || skip.Precondition != "live_local_api" {
		t.Fatalf("expected a live_local_api skip, got %+v", skip)
	}
	var sawVerify bool
	for _, r := range skip.Remediation {
		if strings.Contains(r.Command, "--verify-files") {
			sawVerify = true
		}
	}
	if !sawVerify {
		t.Errorf("skip remediation should suggest --verify-files, got %+v", skip.Remediation)
	}
}

func TestRetractedItemSkipsLoudlyWithoutCheckRetractions(t *testing.T) {
	findings, skip, err := runRetractedItem(context.Background(), localQueryStore{}, &healthContext{preset: "all", flags: &rootFlags{}})
	if err != nil {
		t.Fatalf("runRetractedItem: %v", err)
	}
	if findings != nil {
		t.Fatalf("findings = %+v, want none when live retraction check is disabled", findings)
	}
	if skip == nil || skip.Kind != "retracted_item" || skip.Precondition != "external_crossref" {
		t.Fatalf("skip = %+v, want external_crossref retracted_item skip", skip)
	}
	if !strings.Contains(skip.Detail, "off by default") {
		t.Fatalf("skip detail = %q, want loud opt-in explanation", skip.Detail)
	}
	var sawCheckRetractions bool
	for _, r := range skip.Remediation {
		if strings.Contains(r.Command, "--check-retractions") {
			sawCheckRetractions = true
		}
	}
	if !sawCheckRetractions {
		t.Fatalf("skip remediation = %+v, want --check-retractions command", skip.Remediation)
	}
}

func TestLibraryHealthCheckRetractionsInjectsIntoQuickPresetAndRunsProbe(t *testing.T) {
	seedRetractionDefaultStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"RET","version":1,"data":{"key":"RET","itemType":"journalArticle","title":"Retracted Work","creators":[{"lastName":"Author"}],"date":"2020","publicationTitle":"Journal","DOI":"10.777/retracted","extra":"Citation Key: author2020"}}`),
	})

	var sawProbe bool
	var sawWork bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/works" && r.URL.Query().Get("rows") == "0":
			sawProbe = true
			_, _ = w.Write([]byte(`{"message":{}}`))
		case r.URL.EscapedPath() == "/works/10.777%2Fretracted":
			sawWork = true
			_, _ = w.Write([]byte(`{"message":{"DOI":"10.777/retracted","updated-by":[{"DOI":"10.777/retraction-notice","type":"retraction","label":"Retracted","source":"publisher","updated":{"date-parts":[[2025,1,15]]}}]}}`))
		default:
			http.Error(w, "unexpected CrossRef request", http.StatusNotFound)
			t.Errorf("unexpected CrossRef request path=%q rawQuery=%q", r.URL.Path, r.URL.RawQuery)
		}
	}))
	t.Cleanup(srv.Close)
	withBase(t, &crossrefRetractionBaseURL, srv.URL)

	cmd := newLibraryHealthCmd(&rootFlags{asJSON: true, timeout: time.Second})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--for", "quick", "--check-retractions"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("library health --check-retractions: %v", err)
	}
	if !sawProbe || !sawWork {
		t.Fatalf("CrossRef calls: probe=%v work=%v, want probe and work lookup", sawProbe, sawWork)
	}

	var report healthReport
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &report); err != nil {
		t.Fatalf("decode health report %q: %v", out.String(), err)
	}
	var retractedCheck healthCheckRun
	for _, check := range report.Checks {
		if check.Kind == "retracted_item" {
			retractedCheck = check
		}
	}
	if !retractedCheck.Ran || retractedCheck.Count != 1 {
		t.Fatalf("retracted_item check = %+v, want injected run with one finding", retractedCheck)
	}
	var sawFinding bool
	for _, finding := range report.Findings {
		if finding.Kind != "retracted_item" {
			continue
		}
		sawFinding = true
		if finding.ItemKey != "RET" || finding.Severity != sevCritical || sqlStringValue(finding.Evidence["status"]) != "retracted" {
			t.Fatalf("retracted finding = %+v, want critical RET status=retracted", finding)
		}
	}
	if !sawFinding {
		t.Fatalf("findings = %+v, want retracted_item finding", report.Findings)
	}
}

func TestLibraryHealthCheckRetractionsScopeLimitsCrossrefRequests(t *testing.T) {
	items := []json.RawMessage{}
	for i, coll := range []string{"C1", "C1", "C2", "C2", "C2"} {
		key := fmt.Sprintf("K%d", i)
		items = append(items, json.RawMessage(fmt.Sprintf(`{"key":%q,"version":1,"data":{"key":%q,"itemType":"journalArticle","title":"Work","creators":[{"lastName":"Author"}],"date":"2020","publicationTitle":"Journal","DOI":"10.777/%s","collections":[%q]}}`, key, key, strings.ToLower(key), coll)))
	}
	for _, tc := range []struct {
		scope string
		want  int
	}{{"collection:C1", 2}, {"library", 5}} {
		t.Run(tc.scope, func(t *testing.T) {
			seedRetractionDefaultStore(t, items)
			var mu sync.Mutex
			works := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/works/") {
					mu.Lock()
					works++
					mu.Unlock()
					_, _ = fmt.Fprintf(w, `{"message":{"DOI":%q}}`, strings.TrimPrefix(r.URL.Path, "/works/"))
					return
				}
				_, _ = w.Write([]byte(`{"message":{}}`))
			}))
			t.Cleanup(srv.Close)
			withBase(t, &crossrefRetractionBaseURL, srv.URL)

			cmd := newLibraryHealthCmd(&rootFlags{asJSON: true, timeout: 5 * time.Second})
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetArgs([]string{"--for", "quick", "--scope", tc.scope, "--check-retractions"})
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("library health: %v", err)
			}
			if works != tc.want {
				t.Fatalf("CrossRef work lookups = %d, want %d", works, tc.want)
			}
		})
	}
}

// saved-search:KEY used to exit 9 even with Zotero running. With the desktop
// local API answering, the report must cover exactly the search's items.
func TestLibraryHealthSavedSearchScopeResolvesLive(t *testing.T) {
	seedRetractionDefaultStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"IN1","version":1,"data":{"key":"IN1","itemType":"journalArticle","title":"In Search"}}`),
		json.RawMessage(`{"key":"OUT1","version":1,"data":{"key":"OUT1","itemType":"journalArticle","title":"Outside Search"}}`),
	})
	stubSavedSearchLocalAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/users/0/searches/S1/items" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`[{"key":"IN1","data":{}}]`))
	})

	cmd := newLibraryHealthCmd(&rootFlags{asJSON: true, timeout: time.Second})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--for", "all", "--scope", "saved-search:S1"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("library health --scope saved-search:S1: %v (exit %d)", err, ExitCode(err))
	}
	var report healthReport
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &report); err != nil {
		t.Fatalf("decode health report %q: %v", out.String(), err)
	}
	if report.Scope.Expr != "saved-search:S1" {
		t.Fatalf("scope expr = %q, want saved-search:S1", report.Scope.Expr)
	}
	var sawIn bool
	for _, f := range report.Findings {
		switch f.ItemKey {
		case "IN1":
			sawIn = true
		case "OUT1":
			t.Fatalf("finding %s for OUT1 leaked outside the saved search", f.Kind)
		}
	}
	if !sawIn {
		t.Fatalf("findings = %+v, want at least one for IN1", report.Findings)
	}
}

func TestGateCrossed(t *testing.T) {
	cases := []struct {
		name    string
		summary healthSummary
		failOn  string
		want    bool
	}{
		{"critical-hit", healthSummary{Critical: 1}, sevCritical, true},
		{"critical-miss-on-high", healthSummary{High: 3}, sevCritical, false},
		{"high-hit-via-critical", healthSummary{Critical: 1}, sevHigh, true},
		{"high-hit-via-high", healthSummary{High: 1}, sevHigh, true},
		{"high-miss-on-info", healthSummary{Info: 9}, sevHigh, false},
		{"any-hit-on-info", healthSummary{Info: 1, Total: 1}, "any", true},
		{"any-miss-empty", healthSummary{}, "any", false},
		{"none-never", healthSummary{Critical: 9, Total: 9}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := gateCrossed(tc.summary, tc.failOn); got != tc.want {
				t.Errorf("gateCrossed(%+v, %q) = %v, want %v", tc.summary, tc.failOn, got, tc.want)
			}
		})
	}
}

func TestSelectHealthChecksReturnsRegistryOrder(t *testing.T) {
	checks := selectHealthChecks(healthPresets["citation"])
	got := make([]string, len(checks))
	for i, c := range checks {
		got[i] = c.kind
	}
	// citation kinds, in registry order (conflict before missing).
	want := []string{"citekey_conflict", "citekey_missing", "duplicate_candidates", "missing_citation"}
	if len(got) != len(want) {
		t.Fatalf("selected = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("selected = %v, want %v", got, want)
		}
	}
}

func TestHealthPresetsReferenceRealKinds(t *testing.T) {
	known := map[string]bool{}
	for _, c := range healthCheckRegistry() {
		known[c.kind] = true
	}
	for preset, kinds := range healthPresets {
		for _, k := range kinds {
			if !known[k] {
				t.Errorf("preset %q references unknown check kind %q", preset, k)
			}
		}
	}
	if len(healthPresets["all"]) != len(known) {
		t.Errorf("preset \"all\" lists %d kinds, registry has %d", len(healthPresets["all"]), len(known))
	}
}

func TestLibraryHealthFreshnessGate(t *testing.T) {
	db := seedHealthStore(t)
	freshCtx := func(syncedAt *time.Time) *healthContext {
		return &healthContext{src: FindingSource{Kind: "local", SyncedAt: syncedAt}, preset: "quick", flags: &rootFlags{}, requireFresh: 24 * time.Hour}
	}
	all := scopeResult{All: true, Expr: "library"}

	// Stale: synced 48h ago, require 24h -> exit 12.
	old := time.Now().Add(-48 * time.Hour)
	stale, err := assembleHealthReport(context.Background(), db, freshCtx(&old), "quick", healthPresets["quick"], "", all)
	if err != nil {
		t.Fatalf("assembleHealthReport: %v", err)
	}
	if stale.Freshness == nil || !stale.Freshness.Stale {
		t.Fatalf("expected stale freshness, got %+v", stale.Freshness)
	}
	if code := ExitCode(healthFreshnessExitError(stale)); code != 12 {
		t.Errorf("stale exit code = %d, want 12", code)
	}

	// Fresh: synced now -> no freshness error.
	now := time.Now()
	fresh, err := assembleHealthReport(context.Background(), db, freshCtx(&now), "quick", healthPresets["quick"], "", all)
	if err != nil {
		t.Fatalf("assembleHealthReport: %v", err)
	}
	if fresh.Freshness == nil || fresh.Freshness.Stale {
		t.Errorf("expected fresh, got %+v", fresh.Freshness)
	}
	if err := healthFreshnessExitError(fresh); err != nil {
		t.Errorf("fresh -> nil exit error, got %v", err)
	}

	// Never synced -> stale.
	never, err := assembleHealthReport(context.Background(), db, freshCtx(nil), "quick", healthPresets["quick"], "", all)
	if err != nil {
		t.Fatalf("assembleHealthReport: %v", err)
	}
	if never.Freshness == nil || !never.Freshness.Stale {
		t.Errorf("never-synced should be stale, got %+v", never.Freshness)
	}
}

func TestHealthBadgeForReportVerdicts(t *testing.T) {
	cases := []struct {
		name   string
		report healthReport
		want   healthBadge
	}{
		{
			name:   "zero findings is healthy",
			report: healthReport{},
			want:   healthBadge{SchemaVersion: 1, Label: "bibliography", Message: "healthy", Color: "brightgreen"},
		},
		{
			name: "failed gate reports nonzero severities most severe first",
			report: healthReport{
				Summary: healthSummary{Critical: 2, High: 1, Info: 3, Total: 6},
				Gate:    &healthGate{Status: "failed"},
			},
			want: healthBadge{SchemaVersion: 1, Label: "bibliography", Message: "2 critical, 1 high, 3 info", Color: "red"},
		},
		{
			name: "indeterminate gate asks for setup",
			report: healthReport{
				Summary: healthSummary{Critical: 1, Total: 1},
				Gate:    &healthGate{Status: "indeterminate"},
			},
			want: healthBadge{SchemaVersion: 1, Label: "bibliography", Message: "setup required", Color: "orange"},
		},
		{
			name: "passing gate with findings stays yellow",
			report: healthReport{
				Summary: healthSummary{High: 2, Total: 2},
				Gate:    &healthGate{Status: "passed"},
			},
			want: healthBadge{SchemaVersion: 1, Label: "bibliography", Message: "2 findings", Color: "yellow"},
		},
		{
			name: "stale freshness takes sync-needed precedence",
			report: healthReport{
				Summary:   healthSummary{Critical: 1, Total: 1},
				Gate:      &healthGate{Status: "failed"},
				Freshness: &healthFreshness{Stale: true},
			},
			want: healthBadge{SchemaVersion: 1, Label: "bibliography", Message: "stale — sync needed", Color: "lightgrey"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := healthBadgeForReport(tc.report, "bibliography"); got != tc.want {
				t.Fatalf("badge = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestLibraryHealthBadgeRejectsJSONBeforeStoreAccess(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	flags := &rootFlags{asJSON: true}
	cmd := newLibraryHealthCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--badge"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected --badge with --json to fail as a usage error")
	}
	if code := ExitCode(err); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q, want no badge when usage is invalid", out.String())
	}
}

func TestLibraryHealthBadgeEmptyStorePrintsNotSyncedAndPrecondition(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	cmd := newLibraryHealthCmd(&rootFlags{})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--badge", "--badge-label", "library"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected empty local store to return a precondition error in badge mode")
	}
	if code := ExitCode(err); code != 9 {
		t.Fatalf("exit code = %d, want 9", code)
	}
	var badge healthBadge
	if decodeErr := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &badge); decodeErr != nil {
		t.Fatalf("decode badge %q: %v", out.String(), decodeErr)
	}
	want := healthBadge{SchemaVersion: 1, Label: "library", Message: "not synced", Color: "lightgrey"}
	if badge != want {
		t.Fatalf("badge = %+v, want %+v", badge, want)
	}
}

// colorTestReport is the smallest report that exercises every styled token:
// verdict, both severity groups, a finding kind label, the gate, and freshness.
func colorTestReport() healthReport {
	return healthReport{
		Summary: healthSummary{Critical: 1, High: 1, Total: 2},
		Scope:   healthScope{Expr: "library", Items: 2, Source: "local"},
		Preset:  "quick",
		Findings: []Finding{
			{Kind: "citekey_conflict", Severity: sevCritical, ItemKey: "C1", Title: "Tidy Data"},
			{Kind: "duplicate_candidates", Severity: sevHigh, Evidence: map[string]any{"group": "doi", "value": "10.1/x", "count": 2}},
		},
		RemediationPlan: []healthRemediationPlanStep{
			{Kind: "duplicate_candidates", Command: "zotio items duplicates resolve --doi", Notes: "preview first"},
		},
		Gate:      &healthGate{FailOn: "high", Status: "failed"},
		Freshness: &healthFreshness{Stale: false},
	}
}

func renderHealthReport(t *testing.T, report healthReport) string {
	t.Helper()
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	printHealthReport(cmd, report)
	return out.String()
}

// Severity has to survive as color, not just as a group header: a finding line
// scrolled away from its header must still be classifiable, and the CI gate
// verdict must be readable at a glance.
func TestPrintHealthReportColorsSeverity(t *testing.T) {
	oldNoColor, oldHumanFriendly := noColor, humanFriendly
	noColor = false
	humanFriendly = true
	t.Cleanup(func() { noColor, humanFriendly = oldNoColor, oldHumanFriendly })
	// NO_COLOR and TERM=dumb outrank --human-friendly, and both are common in
	// CI and agent shells; neutralize them so the assertion is hermetic.
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")

	got := renderHealthReport(t, colorTestReport())
	for _, want := range []string{
		"\033[31mcritical\033[0m",               // verdict tracks the worst severity
		"\033[31m[citekey_conflict]\033[0m",     // critical finding reads red
		"\033[33m[duplicate_candidates]\033[0m", // high finding reads yellow
		"\033[31mFAILED\033[0m",                 // gate verdict
		"\033[32mOK\033[0m",                     // freshness
	} {
		if !strings.Contains(got, want) {
			t.Errorf("health report missing styled token %q\ngot:\n%s", want, got)
		}
	}
}

// The gate exit path, --agent, and piped consumers all read this text; a stray
// escape would corrupt CI logs and golden comparisons.
func TestPrintHealthReportPlainWhenColorDisabled(t *testing.T) {
	oldNoColor, oldHumanFriendly := noColor, humanFriendly
	noColor = true
	humanFriendly = false
	t.Cleanup(func() { noColor, humanFriendly = oldNoColor, oldHumanFriendly })

	got := renderHealthReport(t, colorTestReport())
	if strings.Contains(got, "\033") {
		t.Fatalf("health report leaked ANSI escapes with color disabled:\n%q", got)
	}
	for _, want := range []string{"Health: critical", "[citekey_conflict]", "Gate: fail-on high -> FAILED", "Freshness: OK"} {
		if !strings.Contains(got, want) {
			t.Errorf("plain health report missing %q\ngot:\n%s", want, got)
		}
	}
}

// TestLibraryTopLevelItemDefinitionIsShared guards
// dev/field-report-2026-08-08-library-hygiene.md finding 9: `library health`,
// `items audit`, and the raw store row count each reported a different number
// for "the library". Seeds a store where a naive count would disagree with
// the top-level-item definition, and asserts health and audit agree, and that
// both exclude attachments/notes/annotations and child items — including a
// malformed child whose item_type is not one of the three known child types,
// which only the parent_key clause (not the item_type clause) catches.
func TestLibraryTopLevelItemDefinitionIsShared(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	items := []json.RawMessage{
		// Two ordinary top-level items — the only rows that should count.
		json.RawMessage(`{"key":"P1","version":1,"data":{"key":"P1","itemType":"journalArticle","title":"P1"}}`),
		json.RawMessage(`{"key":"P2","version":1,"data":{"key":"P2","itemType":"book","title":"P2"}}`),
		// A PDF attachment child of P1.
		json.RawMessage(`{"key":"A1","version":1,"data":{"key":"A1","itemType":"attachment","parentItem":"P1","contentType":"application/pdf"}}`),
		// A standalone note (no parent) — excluded by item_type alone.
		json.RawMessage(`{"key":"N1","version":1,"data":{"key":"N1","itemType":"note"}}`),
		// An annotation child of the attachment.
		json.RawMessage(`{"key":"AN1","version":1,"data":{"key":"AN1","itemType":"annotation","parentItem":"A1"}}`),
		// A malformed child row: a "book"-typed row carrying a parentItem.
		// Zotero's data model never produces this (only attachments, notes and
		// annotations can have a parent), but the store doesn't enforce it —
		// the predicate must exclude it via the parent_key clause, not just
		// the item_type clause.
		json.RawMessage(`{"key":"C1","version":1,"data":{"key":"C1","itemType":"book","title":"Child of P2","parentItem":"P2"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	qs := localQueryStore{db}

	summary, err := queryItemsAuditSummary(context.Background(), qs)
	if err != nil {
		t.Fatalf("queryItemsAuditSummary: %v", err)
	}
	healthItems, healthLabel, mirroredRows, err := scopeItemStats(context.Background(), qs, scopeResult{All: true, Expr: "library"})
	if err != nil {
		t.Fatalf("scopeItemStats: %v", err)
	}

	const wantTopLevel = 2 // P1, P2 only
	if summary.TopLevelItems != wantTopLevel {
		t.Errorf("items audit TopLevelItems = %d, want %d", summary.TopLevelItems, wantTopLevel)
	}
	if healthItems != wantTopLevel {
		t.Errorf("library health Items = %d, want %d", healthItems, wantTopLevel)
	}
	if healthItems != summary.TopLevelItems {
		t.Errorf("library health (%d) and items audit (%d) disagree on the library item count", healthItems, summary.TopLevelItems)
	}
	if healthLabel != "top-level items" {
		t.Errorf("scope item label = %q, want %q", healthLabel, "top-level items")
	}
	// All 6 seeded rows are mirrored (P1, P2, A1, N1, AN1, C1); only 2 are top-level items.
	if mirroredRows != 6 {
		t.Errorf("mirrored rows = %d, want 6", mirroredRows)
	}
}

// TestLibraryHealthScopeLineNamesDefinition asserts the whole-library scope
// line spells out what its count measures and surfaces the mirrored-row total
// alongside it, so the two numbers stop looking like a contradiction.
func TestLibraryHealthScopeLineNamesDefinition(t *testing.T) {
	report := healthReport{
		Scope:  healthScope{Expr: "library", Items: 928, ItemsLabel: "top-level items", MirroredRows: 4306, Source: "local"},
		Preset: "quick",
	}
	got := renderHealthReport(t, report)
	flag := newLibraryHealthCmd(&rootFlags{}).Flags().Lookup("for")
	if flag == nil {
		t.Fatal("library health is missing the --for flag")
	}
	want := "Scope: library · 928 top-level items (4306 mirrored rows) · source local · --" + flag.Name + " " + report.Preset
	if !strings.Contains(got, want) {
		t.Errorf("scope line = %q, want it to contain %q", got, want)
	}
	if strings.Contains(got, "preset quick") {
		t.Errorf("scope line = %q, must use the accepted --for spelling", got)
	}
}

// TestLibraryHealthScopeLineScopedRunOmitsMirroredRows asserts a key/collection/
// tag/query scope — already an exact resolved set — keeps the plain "N items"
// phrasing with no mirrored-row aside, since there is nothing to disambiguate.
func TestLibraryHealthScopeLineScopedRunOmitsMirroredRows(t *testing.T) {
	report := healthReport{
		Scope:  healthScope{Expr: "item:P1", Items: 1, ItemsLabel: "items", Source: "local"},
		Preset: "quick",
	}
	got := renderHealthReport(t, report)
	want := "Scope: item:P1 · 1 items · source local"
	if !strings.Contains(got, want) {
		t.Errorf("scope line = %q, want it to contain %q", got, want)
	}
	if strings.Contains(got, "mirrored rows") {
		t.Errorf("scoped run scope line should not mention mirrored rows:\n%s", got)
	}
}

// zotio-4062cb6: a Web API base must not be probed for file verification; it
// must yield a loud live_local_api skip with zero broken-attachment findings.
func TestBrokenAttachmentFile_WebBaseYieldsRedactedSkip(t *testing.T) {
	const secret = "HEALTH-URL-SECRET"
	t.Setenv("ZOTERO_BASE_URL", "https://api.zotero.org/users/123?api_key="+secret)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	flags := &rootFlags{timeout: time.Second}
	c, clientErr := flags.newClient()
	if clientErr != nil {
		t.Fatalf("new client: %v", clientErr)
	}
	requests := 0
	c.HTTPClient.Transport = auditRoundTripFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return nil, fmt.Errorf("unexpected request")
	})

	db := seedHealthStore(t)
	ctx := &healthContext{
		src:         FindingSource{Kind: "local"},
		preset:      "quick",
		verifyFiles: true,
		flags:       flags,
	}
	findings, skip, err := runBrokenAttachmentFileWithClient(context.Background(), db, ctx, c)
	if err != nil {
		t.Fatalf("runBrokenAttachmentFile: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("want zero findings on Web base, got %d: %+v", len(findings), findings)
	}
	if skip == nil || skip.Precondition != "live_local_api" || skip.Kind != "broken_attachment_file" {
		t.Fatalf("skip = %+v, want live_local_api broken_attachment_file", skip)
	}
	// The detail must state the requirement and name the base it rejected.
	// It deliberately does not assert the phrase "Web API": the base here is
	// remote, but an unreachable localhost port is equally "not the desktop
	// local API", and calling that the Web API was wrong.
	if !strings.Contains(skip.Detail, "local API") || !strings.Contains(skip.Detail, "api.zotero.org") {
		t.Fatalf("skip.Detail = %q, want the requirement and the rejected base", skip.Detail)
	}
	if strings.Contains(skip.Detail, secret) {
		t.Fatalf("skip.Detail leaked the API key: %q", skip.Detail)
	}
	if requests != 0 {
		t.Fatalf("Web base was probed %d times, want 0", requests)
	}
}

func TestBrokenAttachmentFile_LocalProbeErrorYieldsSkip(t *testing.T) {
	fastRetryBackoff(t)
	t.Setenv("ZOTERO_BASE_URL", "http://localhost:23119/api/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	flags := &rootFlags{timeout: time.Second}
	c, clientErr := flags.newClient()
	if clientErr != nil {
		t.Fatalf("new client: %v", clientErr)
	}
	c.HTTPClient.Transport = auditRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("connection refused")
	})

	db := seedHealthStore(t)
	ctx := &healthContext{
		src:         FindingSource{Kind: "local"},
		preset:      "quick",
		verifyFiles: true,
		flags:       flags,
	}
	findings, skip, runErr := runBrokenAttachmentFileWithClient(context.Background(), db, ctx, c)
	if runErr != nil {
		t.Fatalf("runBrokenAttachmentFile: %v", runErr)
	}
	if len(findings) != 0 {
		t.Fatalf("want zero findings when local probe fails, got %d", len(findings))
	}
	if skip == nil || skip.Kind != "broken_attachment_file" || skip.Precondition != "live_local_api" {
		t.Fatalf("want live_local_api broken_attachment_file skip, got %+v", skip)
	}
	if !strings.Contains(skip.Detail, "GET /items?limit=1 failed: connection refused") {
		t.Fatalf("skip.Detail = %q, want safe request context", skip.Detail)
	}
}

func TestBrokenAttachmentFile_AttachmentRequestErrorYieldsSkip(t *testing.T) {
	restoreBackoff := client.SetRetryBackoffBaseForTest(time.Millisecond)
	t.Cleanup(restoreBackoff)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/items"):
			fmt.Fprint(w, `[]`)
		case strings.HasSuffix(r.URL.Path, "/items/A2/file/view/url"):
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", "http://localhost:23119/api/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	flags := &rootFlags{timeout: time.Second}
	c, clientErr := flags.newClient()
	if clientErr != nil {
		t.Fatalf("new client: %v", clientErr)
	}
	redirectAuditLocalAPI(t, srv, c)

	db := seedHealthStore(t)
	ctx := &healthContext{
		src:         FindingSource{Kind: "local"},
		preset:      "quick",
		verifyFiles: true,
		flags:       flags,
	}
	findings, skip, runErr := runBrokenAttachmentFileWithClient(context.Background(), db, ctx, c)
	if runErr != nil {
		t.Fatalf("runBrokenAttachmentFile: %v", runErr)
	}
	if len(findings) != 0 {
		t.Fatalf("attachment API failure produced partial findings: %+v", findings)
	}
	if skip == nil || skip.Kind != "broken_attachment_file" || skip.Precondition != "live_local_api" {
		t.Fatalf("skip = %+v, want loud live_local_api broken_attachment_file skip", skip)
	}
	if !strings.Contains(skip.Detail, "attachment A2") || !strings.Contains(skip.Detail, "HTTP 503") {
		t.Fatalf("skip.Detail = %q, want attachment context and HTTP status", skip.Detail)
	}
	if len(skip.Remediation) == 0 {
		t.Fatalf("skip = %+v, want remediation", skip)
	}
}

// zotio-2f8ea9a: retraction checks must respect cancellation via the command context.
func TestRetractedItem_RespectsCancellation(t *testing.T) {
	seedRetractionDefaultStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"RET1","version":1,"data":{"key":"RET1","itemType":"journalArticle","title":"A","DOI":"10.777/one"}}`),
		json.RawMessage(`{"key":"RET2","version":1,"data":{"key":"RET2","itemType":"journalArticle","title":"B","DOI":"10.777/two"}}`),
	})

	// CrossRef server that hangs on the probe so cancellation can win.
	// If the retraction code ignores the command context, this would block
	// until the http.Client timeout instead of returning promptly.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	withBase(t, &crossrefRetractionBaseURL, srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already canceled before the call

	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	qs := localQueryStore{db}

	hctx := &healthContext{
		preset:           "all",
		checkRetractions: true,
		flags:            &rootFlags{timeout: 5 * time.Second},
	}
	start := time.Now()
	findings, skip, retErr := runRetractedItem(ctx, qs, hctx)
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("cancellation did not abort promptly, elapsed %s", elapsed)
	}
	// Canceled probe yields a skip; canceled loop yields an error. Either
	// must be quick and must not produce findings.
	if retErr == nil && skip == nil && len(findings) != 0 {
		t.Fatalf("want skip or error on canceled context, got findings %v", findings)
	}
	if retErr != nil {
		if !strings.Contains(retErr.Error(), "canceled") && !strings.Contains(retErr.Error(), "cancelled") && !strings.Contains(strings.ToLower(retErr.Error()), "context") {
			// Context errors may be wrapped; allow skip-based handling too.
			if skip == nil {
				t.Logf("retErr = %v", retErr)
			}
		}
	}
}

// vaultPresetItems seeds the exact hazards the "vault" preset exists for:
// V1/V2 collide on one Better BibTeX key, V3 has no key so its note would be
// named after its opaque Zotero key, and V4 is the clean control. Every item
// carries complete citation-core metadata (creators, title, date,
// publicationTitle) so missing_citation stays silent and the assertions below
// are about note filenames alone.
func vaultPresetItems() []json.RawMessage {
	return []json.RawMessage{
		json.RawMessage(`{"key":"V1","version":1,"data":{"key":"V1","itemType":"journalArticle","title":"Vault One","creators":[{"lastName":"A"}],"date":"2024","publicationTitle":"J","extra":"Citation Key: shared2024"}}`),
		json.RawMessage(`{"key":"V2","version":1,"data":{"key":"V2","itemType":"journalArticle","title":"Vault Two","creators":[{"lastName":"B"}],"date":"2024","publicationTitle":"J","extra":"Citation Key: shared2024"}}`),
		json.RawMessage(`{"key":"V3","version":1,"data":{"key":"V3","itemType":"journalArticle","title":"Vault Three","creators":[{"lastName":"C"}],"date":"2024","publicationTitle":"J"}}`),
		json.RawMessage(`{"key":"V4","version":1,"data":{"key":"V4","itemType":"journalArticle","title":"Vault Four","creators":[{"lastName":"D"}],"date":"2024","publicationTitle":"J","extra":"Citation Key: solo2024"}}`),
	}
}

func findingItemKeys(report healthReport, kind string) []string {
	keys := []string{}
	for _, f := range report.Findings {
		if f.Kind == kind && f.ItemKey != "" {
			keys = append(keys, f.ItemKey)
		}
	}
	slices.Sort(keys)
	return keys
}

// TestHealthVaultPresetMembership pins what `--for vault` means. The preset is
// the vault-sync filename contract expressed as checks, so widening or
// narrowing it silently changes the meaning of a gate somebody already put in
// CI. Membership is therefore asserted exactly, not by containment.
func TestHealthVaultPresetMembership(t *testing.T) {
	want := []string{"citekey_missing", "citekey_conflict", "missing_citation"}
	if got := healthPresets["vault"]; !slices.Equal(got, want) {
		t.Fatalf("healthPresets[\"vault\"] = %v, want exactly %v", got, want)
	}
	// The preset must stay decidable offline: a live check would make the gate
	// indeterminate (exit 9) at exactly the moment a user wants a yes/no answer
	// before `vault push`.
	for _, kind := range healthPresets["vault"] {
		switch kind {
		case "broken_attachment_file", "retracted_item":
			t.Errorf("vault preset includes live check %q; the preset must run offline", kind)
		}
	}
	// Same default gate as the other readiness presets, not a vault-specific bar.
	if got := healthPresetFailOn["vault"]; got != healthPresetFailOn["citation"] {
		t.Errorf("healthPresetFailOn[\"vault\"] = %q, want %q like the other readiness presets", got, healthPresetFailOn["citation"])
	}
}

func TestLibraryHealthForFlagAdvertisesEveryPreset(t *testing.T) {
	cmd := newLibraryHealthCmd(&rootFlags{})
	flag := cmd.Flags().Lookup("for")
	if flag == nil {
		t.Fatal("library health is missing the --for flag")
	}
	// A preset nobody can discover is a preset nobody uses, so the flag usage
	// and the long description must both name every key in the registry.
	for preset := range healthPresets {
		if !strings.Contains(flag.Usage, preset) {
			t.Errorf("--for usage %q does not list preset %q", flag.Usage, preset)
		}
		if !strings.Contains(cmd.Long, "--for "+preset) {
			t.Errorf("long description does not document --for %s", preset)
		}
	}
}

func TestLibraryHealthRejectsUnknownForPreset(t *testing.T) {
	cmd := newLibraryHealthCmd(&rootFlags{})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--for", "obsidian"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("unknown --for value was accepted")
	}
	if code := ExitCode(err); code != 2 {
		t.Errorf("unknown --for exit code = %d, want 2 (usage error)", code)
	}
	for preset := range healthPresets {
		if !strings.Contains(err.Error(), preset) {
			t.Errorf("error %q does not list valid preset %q", err, preset)
		}
	}
}

func TestLibraryHealthVaultPresetRunsOnlyFilenameChecks(t *testing.T) {
	got := []string{}
	for _, c := range selectHealthChecks(healthPresets["vault"]) {
		got = append(got, c.kind)
	}
	// vault kinds, in registry order (conflict before missing).
	want := []string{"citekey_conflict", "citekey_missing", "missing_citation"}
	if !slices.Equal(got, want) {
		t.Fatalf("selected = %v, want %v", got, want)
	}

	// The seeded store trips every registered local check (duplicates, tag
	// drift, missing DOI/PDF/abstract/tags). A vault run must still report only
	// the three kinds its preset selects.
	db := seedHealthStore(t)
	report, err := assembleHealthReport(context.Background(), db, newHealthCtx("vault", false), "vault", healthPresets["vault"], healthPresetFailOn["vault"], scopeResult{All: true, Expr: "library"})
	if err != nil {
		t.Fatalf("assembleHealthReport: %v", err)
	}
	kinds := findingKinds(report)
	for kind := range kinds {
		if !slices.Contains(want, kind) {
			t.Errorf("vault run produced out-of-preset finding kind %q (%v)", kind, kinds)
		}
	}
	for _, kind := range want {
		if kinds[kind] == 0 {
			t.Errorf("expected at least one %q finding, got none (%v)", kind, kinds)
		}
	}
	if len(report.Skipped) != 0 {
		t.Errorf("vault preset must be decidable offline, got skips %+v", report.Skipped)
	}
	if report.Gate == nil || report.Gate.Status != "failed" {
		t.Fatalf("gate = %+v, want status failed at the preset default", report.Gate)
	}
	if code := ExitCode(healthGateExitError(report)); code != 11 {
		t.Errorf("vault gate failure exit code = %d, want 11", code)
	}
}

// TestLibraryHealthVaultPresetMatchesVaultFilenameCollisions ties the preset to
// the writer it protects. The expected finding set is derived by running the
// seeded payloads through vaultItemMeta + vaultFilename — the same two
// functions `vault sync` uses to name a note — rather than restated by hand, so
// the test fails if either side of the correspondence drifts.
func TestLibraryHealthVaultPresetMatchesVaultFilenameCollisions(t *testing.T) {
	items := vaultPresetItems()
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	qs := localQueryStore{db}

	filenames := func(raws []json.RawMessage) (colliding []string, keyless []string) {
		byFile := map[string][]string{}
		for _, raw := range raws {
			meta := vaultItemMeta(raw)
			fn := vaultFilename(meta)
			byFile[fn] = append(byFile[fn], meta.Key)
			if meta.CiteKey == "" {
				keyless = append(keyless, meta.Key)
			}
		}
		for _, keys := range byFile {
			if len(keys) > 1 {
				colliding = append(colliding, keys...)
			}
		}
		slices.Sort(colliding)
		slices.Sort(keyless)
		return colliding, keyless
	}

	wantColliding, wantKeyless := filenames(items)
	if len(wantColliding) == 0 || len(wantKeyless) == 0 {
		t.Fatalf("fixture no longer exercises the hazard: colliding=%v keyless=%v", wantColliding, wantKeyless)
	}

	report, err := assembleHealthReport(context.Background(), qs, newHealthCtx("vault", false), "vault", healthPresets["vault"], healthPresetFailOn["vault"], scopeResult{All: true, Expr: "library"})
	if err != nil {
		t.Fatalf("assembleHealthReport: %v", err)
	}
	if got := findingItemKeys(report, "citekey_conflict"); !slices.Equal(got, wantColliding) {
		t.Errorf("citekey_conflict items = %v, want the colliding note filenames %v", got, wantColliding)
	}
	if got := findingItemKeys(report, "citekey_missing"); !slices.Equal(got, wantKeyless) {
		t.Errorf("citekey_missing items = %v, want the citekey-less notes %v", got, wantKeyless)
	}
	if n := len(report.Findings); n != len(wantColliding)+len(wantKeyless) {
		t.Errorf("vault run reported %d findings (%v), want only the %d filename hazards", n, findingKinds(report), len(wantColliding)+len(wantKeyless))
	}

	// Fix both hazards: V2 gets its own key, V3 gets a key at all. The store's
	// upsert is version-monotonic, so a correction needs a higher version or it
	// is retained-as-newer and silently dropped.
	fixed := []json.RawMessage{
		json.RawMessage(`{"key":"V2","version":2,"data":{"key":"V2","itemType":"journalArticle","title":"Vault Two","creators":[{"lastName":"B"}],"date":"2024","publicationTitle":"J","extra":"Citation Key: second2024"}}`),
		json.RawMessage(`{"key":"V3","version":2,"data":{"key":"V3","itemType":"journalArticle","title":"Vault Three","creators":[{"lastName":"C"}],"date":"2024","publicationTitle":"J","extra":"Citation Key: third2024"}}`),
	}
	if stored, _, err := db.UpsertBatch("items", fixed); err != nil || stored != len(fixed) {
		t.Fatalf("apply fixes: stored=%d err=%v", stored, err)
	}
	if colliding, keyless := filenames([]json.RawMessage{items[0], fixed[0], fixed[1], items[3]}); len(colliding) != 0 || len(keyless) != 0 {
		t.Fatalf("fixed payloads still collide: colliding=%v keyless=%v", colliding, keyless)
	}

	// A fresh context is required: healthContext memoizes the citekey scan.
	clean, err := assembleHealthReport(context.Background(), qs, newHealthCtx("vault", false), "vault", healthPresets["vault"], healthPresetFailOn["vault"], scopeResult{All: true, Expr: "library"})
	if err != nil {
		t.Fatalf("assembleHealthReport after fixes: %v", err)
	}
	if clean.Summary.Total != 0 {
		t.Errorf("fixed library still reports %d findings (%v)", clean.Summary.Total, findingKinds(clean))
	}
	if clean.Gate == nil || clean.Gate.Status != "passed" {
		t.Fatalf("gate after fixes = %+v, want status passed", clean.Gate)
	}
}

// TestLibraryHealthVaultPresetCommandEndToEnd drives the real command, not just
// the assembler: `--for vault` must reach the store, report only the three
// preset kinds, and gate at the preset default without an explicit --fail-on.
func TestLibraryHealthVaultPresetCommandEndToEnd(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTIO_DEMO", "")
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })

	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", vaultPresetItems()); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	if err := db.SaveSyncState("items", "", len(vaultPresetItems())); err != nil {
		t.Fatalf("save sync state: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	cmd := newLibraryHealthCmd(&rootFlags{asJSON: true, dataSource: "local"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--for", "vault"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})

	// The preset default gate is high and the fixture holds a critical citekey
	// conflict, so the report prints and the process exits 11.
	if code := ExitCode(cmd.Execute()); code != 11 {
		t.Fatalf("library health --for vault exit code = %d, want 11; output=%s", code, out.String())
	}
	var report healthReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v; output=%s", err, out.String())
	}
	if report.Preset != "vault" {
		t.Errorf("report preset = %q, want vault", report.Preset)
	}
	if got := findingItemKeys(report, "citekey_conflict"); !slices.Equal(got, []string{"V1", "V2"}) {
		t.Errorf("citekey_conflict items = %v, want [V1 V2]", got)
	}
	if got := findingItemKeys(report, "citekey_missing"); !slices.Equal(got, []string{"V3"}) {
		t.Errorf("citekey_missing items = %v, want [V3]", got)
	}
	if n := len(report.Findings); n != 3 {
		t.Errorf("report has %d findings (%v), want the 3 filename hazards", n, findingKinds(report))
	}
}

// --limit trims the listed findings only. The retraction probe must still
// look up every DOI item, not the N newest: otherwise an old retracted paper
// is never checked and a gate on critical findings passes.
func TestLibraryHealthLimitDoesNotCapRetractionLookups(t *testing.T) {
	items := []json.RawMessage{
		json.RawMessage(`{"key":"OLD","version":1,"data":{"key":"OLD","itemType":"journalArticle","title":"Old Retracted","DOI":"10.777/old","dateAdded":"2019-01-01T00:00:00Z"}}`),
	}
	for i := 0; i < 4; i++ {
		items = append(items, json.RawMessage(fmt.Sprintf(`{"key":"NEW%d","version":1,"data":{"key":"NEW%d","itemType":"journalArticle","title":"Recent","DOI":"10.777/new%d","dateAdded":"2026-01-0%dT00:00:00Z"}}`, i, i, i, i+1)))
	}
	seedRetractionDefaultStore(t, items)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() == "/works/10.777%2Fold" {
			_, _ = w.Write([]byte(`{"message":{"DOI":"10.777/old","updated-by":[{"DOI":"10.777/notice","type":"retraction","label":"Retracted","source":"publisher","updated":{"date-parts":[[2025,1,15]]}}]}}`))
			return
		}
		if doi, ok := strings.CutPrefix(r.URL.Path, "/works/"); ok {
			_, _ = fmt.Fprintf(w, `{"message":{"DOI":%q}}`, doi)
			return
		}
		_, _ = w.Write([]byte(`{"message":{}}`))
	}))
	t.Cleanup(srv.Close)
	withBase(t, &crossrefRetractionBaseURL, srv.URL)

	cmd := newLibraryHealthCmd(&rootFlags{asJSON: true, timeout: 5 * time.Second})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--for", "quick", "--check-retractions", "--limit", "2"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("library health: %v", err)
	}
	var report healthReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode report %q: %v", out.String(), err)
	}
	if countFindingsByKind(report.Findings, "retracted_item") != 1 {
		t.Fatalf("findings = %+v, want the OLD retraction found beyond --limit", report.Findings)
	}
}
