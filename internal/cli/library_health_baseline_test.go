// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"zotio/internal/store"
)

func TestLibraryHealthBaselineMissingFileReportsNotFoundAndWritesSchema(t *testing.T) {
	home := seedBaselineHealthCommandStore(t)
	baselinePath := filepath.Join(home, "health-baseline.json")
	reportPath := filepath.Join(home, "establish-report.json")

	_, err := runLibraryHealthBaselineCmd(t, nil,
		"--for", "citation",
		"--fail-on", "none",
		"--baseline", baselinePath,
		"--write-baseline", baselinePath,
		"--report", reportPath,
	)
	if err != nil {
		t.Fatalf("missing-baseline run returned %v, want nil", err)
	}

	report := readHealthBaselineReportFile(t, reportPath)
	if report.Baseline == nil {
		t.Fatal("report.baseline is nil, want baseline block")
	}
	if report.Baseline.Established || report.Baseline.Status != "not_found" {
		t.Fatalf("report.baseline = %+v, want established=false status=not_found for missing baseline", report.Baseline)
	}
	if len(report.Baseline.New) != 0 {
		t.Fatalf("missing-baseline run baseline.new = %+v, want zero new findings", report.Baseline.New)
	}
	if report.Summary.Total == 0 {
		t.Fatal("seeded citation store unexpectedly produced zero absolute findings")
	}

	expectedIdentities := expectedHealthBaselineIdentities(t, "citation")
	assertHealthBaselineFileSchema(t, baselinePath, "citation", expectedIdentities)
	assertNoHealthBaselineTempFiles(t, baselinePath)
}

func TestLibraryHealthFailOnNewWithMissingBaselineIsPreconditionExit9(t *testing.T) {
	home := seedBaselineHealthCommandStore(t)
	missing := filepath.Join(home, "missing-baseline.json")
	for _, extra := range [][]string{nil, {"--badge"}} {
		args := append([]string{
			"--for", "citation",
			"--fail-on", "none",
			"--baseline", missing,
			"--fail-on-new", "high",
		}, extra...)
		_, err := runLibraryHealthBaselineCmd(t, nil, args...)
		if code := ExitCode(err); code != 9 {
			t.Fatalf("--fail-on-new with missing baseline (%v) exit = %d (%v), want precondition exit 9", extra, code, err)
		}
	}
	if _, statErr := os.Stat(missing); !os.IsNotExist(statErr) {
		t.Fatalf("missing baseline was created by a refused run: %v", statErr)
	}
}

func TestLibraryHealthBaselineUnchangedStoreIsBrightgreen(t *testing.T) {
	home := seedBaselineHealthCommandStore(t)
	baselinePath := filepath.Join(home, "health-baseline.json")
	if _, err := runLibraryHealthBaselineCmd(t, nil,
		"--for", "citation",
		"--fail-on", "none",
		"--write-baseline", baselinePath,
	); err != nil {
		t.Fatalf("write baseline: %v", err)
	}

	reportPath := filepath.Join(home, "unchanged-report.json")
	badgeOut, err := runLibraryHealthBaselineCmd(t, nil,
		"--for", "citation",
		"--fail-on", "none",
		"--baseline", baselinePath,
		"--fail-on-new", "high",
		"--badge",
		"--report", reportPath,
	)
	if err != nil {
		t.Fatalf("unchanged baseline run returned %v, want nil", err)
	}

	report := readHealthBaselineReportFile(t, reportPath)
	if report.Summary.Total == 0 {
		t.Fatal("seeded store has no standing findings; test cannot prove badge ignores absolute findings")
	}
	if report.Baseline == nil || !report.Baseline.Established {
		t.Fatalf("report.baseline = %+v, want established baseline", report.Baseline)
	}
	if len(report.Baseline.New) != 0 || report.Baseline.ResolvedCount != 0 {
		t.Fatalf("baseline delta = new %d resolved %d, want 0/0", len(report.Baseline.New), report.Baseline.ResolvedCount)
	}
	badge := decodeHealthBaselineBadge(t, badgeOut)
	wantBadge := healthBadge{SchemaVersion: 1, Label: "bibliography", Message: "no new findings", Color: "brightgreen"}
	if badge != wantBadge {
		t.Fatalf("unchanged badge = %+v, want %+v", badge, wantBadge)
	}

	badgeOut, err = runLibraryHealthBaselineCmd(t, nil,
		"--for", "citation",
		"--fail-on", "high",
		"--baseline", baselinePath,
		"--fail-on-new", "high",
		"--badge",
	)
	if code := ExitCode(err); code != 11 {
		t.Fatalf("absolute gate with unchanged baseline exit = %d (%v), want 11", code, err)
	}
	badge = decodeHealthBaselineBadge(t, badgeOut)
	if badge.Color != "red" || badge.Message != healthBadgeSeverityMessage(report.Summary) {
		t.Fatalf("absolute gate with unchanged baseline badge = %+v, want red absolute verdict", badge)
	}
}

func TestLibraryHealthBaselineNewFindingsGateHumanAndBadge(t *testing.T) {
	home := seedBaselineHealthCommandStore(t)
	baselinePath := filepath.Join(home, "health-baseline.json")
	if _, err := runLibraryHealthBaselineCmd(t, nil,
		"--for", "citation",
		"--fail-on", "none",
		"--write-baseline", baselinePath,
	); err != nil {
		t.Fatalf("write baseline: %v", err)
	}
	upsertBaselineHealthItems(t, baselineNewIncompleteItem())

	humanReportPath := filepath.Join(home, "new-human-report.json")
	stdout, err := runLibraryHealthBaselineCmd(t, nil,
		"--for", "citation",
		"--fail-on", "none",
		"--baseline", baselinePath,
		"--fail-on-new", "high",
		"--report", humanReportPath,
	)
	if code := ExitCode(err); code != 11 {
		t.Fatalf("new finding run exit = %d (%v), want gate exit 11", code, err)
	}
	if !strings.Contains(stdout, `"NEW1"`) || !strings.Contains(stdout, `"baseline"`) {
		t.Fatalf("stdout = %q, want the piped JSON report carrying the baseline delta and NEW1", stdout)
	}
	humanReport := readHealthBaselineReportFile(t, humanReportPath)
	assertNewBaselineFindingForKey(t, humanReport, "NEW1")

	badgeReportPath := filepath.Join(home, "new-badge-report.json")
	badgeOut, err := runLibraryHealthBaselineCmd(t, nil,
		"--for", "citation",
		"--fail-on", "none",
		"--baseline", baselinePath,
		"--fail-on-new", "high",
		"--badge",
		"--report", badgeReportPath,
	)
	if code := ExitCode(err); code != 11 {
		t.Fatalf("new finding badge exit = %d (%v), want gate exit 11", code, err)
	}
	badgeReport := readHealthBaselineReportFile(t, badgeReportPath)
	assertNewBaselineFindingForKey(t, badgeReport, "NEW1")
	newSummary := healthSummaryForFindings(badgeReport.Baseline.New)
	if newSummary.High == 0 || newSummary.Critical != 0 {
		t.Fatalf("new summary = %+v, want new high findings and no new critical findings", newSummary)
	}
	if badgeReport.Summary.Critical == 0 {
		t.Fatal("seeded store has no standing critical findings; test cannot prove badge counts new findings only")
	}
	badge := decodeHealthBaselineBadge(t, badgeOut)
	wantBadge := healthBadge{SchemaVersion: 1, Label: "bibliography", Message: healthBadgeSeverityMessage(newSummary), Color: "red"}
	if badge != wantBadge {
		t.Fatalf("new-finding badge = %+v, want new-only severity badge %+v", badge, wantBadge)
	}
}

func TestLibraryHealthBaselineResolvedUsageReportConflictAndFailOnNone(t *testing.T) {
	home := seedBaselineHealthCommandStore(t)
	baselinePath := filepath.Join(home, "health-baseline.json")
	if _, err := runLibraryHealthBaselineCmd(t, nil,
		"--for", "citation",
		"--fail-on", "none",
		"--write-baseline", baselinePath,
	); err != nil {
		t.Fatalf("write baseline: %v", err)
	}
	upsertBaselineHealthItems(t, baselineCompleteP1Item())

	resolvedReportPath := filepath.Join(home, "resolved-report.json")
	stdout, err := runLibraryHealthBaselineCmd(t, nil,
		"--for", "citation",
		"--fail-on", "none",
		"--baseline", baselinePath,
		"--fail-on-new", "high",
		"--report", resolvedReportPath,
	)
	if err != nil {
		t.Fatalf("resolved baseline run returned %v, want nil", err)
	}
	resolvedReport := readHealthBaselineReportFile(t, resolvedReportPath)
	if resolvedReport.Baseline == nil || !resolvedReport.Baseline.Established {
		t.Fatalf("resolved report baseline = %+v, want established baseline", resolvedReport.Baseline)
	}
	if resolvedReport.Baseline.ResolvedCount == 0 {
		t.Fatalf("resolved_count = 0 after fixing P1; report = %+v", resolvedReport.Baseline)
	}
	if !strings.Contains(stdout, `"resolved_count"`) {
		t.Fatalf("stdout = %q, want the piped JSON report with resolved_count", stdout)
	}

	failOnNoneReportPath := filepath.Join(home, "fail-on-none-report.json")
	stdout, err = runLibraryHealthBaselineCmd(t, nil,
		"--for", "citation",
		"--fail-on", "none",
		"--report", failOnNoneReportPath,
	)
	if err != nil {
		t.Fatalf("--fail-on none returned %v, want nil despite citation preset findings", err)
	}
	failOnNoneReport := readHealthBaselineReportFile(t, failOnNoneReportPath)
	if failOnNoneReport.Summary.Total == 0 {
		t.Fatal("seeded citation store unexpectedly has no findings")
	}
	if failOnNoneReport.Gate != nil || strings.Contains(stdout, `"gate"`) {
		t.Fatalf("--fail-on none gate = %+v stdout = %q, want preset gate disabled", failOnNoneReport.Gate, stdout)
	}

	_, err = runLibraryHealthBaselineCmd(t, nil,
		"--for", "citation",
		"--fail-on-new", "high",
	)
	if code := ExitCode(err); code != 2 {
		t.Fatalf("--fail-on-new without --baseline exit = %d (%v), want usage exit 2", code, err)
	}

	stdout, err = runLibraryHealthBaselineCmd(t, &rootFlags{asJSON: true}, "--badge")
	if code := ExitCode(err); code != 2 {
		t.Fatalf("--badge --json exit = %d (%v), want usage exit 2", code, err)
	}
	if stdout != "" {
		t.Fatalf("--badge --json stdout = %q, want empty stdout", stdout)
	}
}

func seedBaselineHealthCommandStore(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTIO_DEMO", "")
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })
	upsertBaselineHealthItems(t, baselineSeedHealthItems()...)
	return home
}

func runLibraryHealthBaselineCmd(t *testing.T, flags *rootFlags, args ...string) (string, error) {
	t.Helper()
	if flags == nil {
		flags = &rootFlags{}
	}
	cmd := newLibraryHealthCmd(flags)
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetArgs(args)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	return out.String(), err
}

func upsertBaselineHealthItems(t *testing.T, items ...json.RawMessage) {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			t.Fatalf("close store: %v", closeErr)
		}
	}()
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	if err := db.SaveSyncState("items", "", len(items)); err != nil {
		t.Fatalf("save sync state: %v", err)
	}
}

func baselineSeedHealthItems() []json.RawMessage {
	return []json.RawMessage{
		json.RawMessage(`{"key":"P1","version":1,"data":{"key":"P1","itemType":"journalArticle","title":"P1"}}`),
		json.RawMessage(`{"key":"P2","version":1,"data":{"key":"P2","itemType":"journalArticle","title":"Complete","creators":[{"lastName":"Doe"}],"date":"2020","publicationTitle":"Journal X","DOI":"10/p2","abstractNote":"abs","tags":[{"tag":"x"}],"extra":"Citation Key: doe2020"}}`),
		json.RawMessage(`{"key":"A2","version":1,"data":{"key":"A2","itemType":"attachment","parentItem":"P2","contentType":"application/pdf"}}`),
		json.RawMessage(`{"key":"C1","version":1,"data":{"key":"C1","itemType":"journalArticle","title":"Conflict One","creators":[{"lastName":"A"}],"date":"2021","publicationTitle":"J","DOI":"10/c1","abstractNote":"a","tags":[{"tag":"y"}],"extra":"Citation Key: same2021"}}`),
		json.RawMessage(`{"key":"C2","version":1,"data":{"key":"C2","itemType":"journalArticle","title":"Conflict Two","creators":[{"lastName":"B"}],"date":"2021","publicationTitle":"J","DOI":"10/c2","abstractNote":"a","tags":[{"tag":"y"}],"extra":"Citation Key: same2021"}}`),
		json.RawMessage(`{"key":"D1","version":1,"data":{"key":"D1","itemType":"journalArticle","title":"Dup A","creators":[{"lastName":"C"}],"date":"2018","publicationTitle":"J","DOI":"10/dup","abstractNote":"a","tags":[{"tag":"z"}],"extra":"Citation Key: dupa2018"}}`),
		json.RawMessage(`{"key":"D2","version":1,"data":{"key":"D2","itemType":"journalArticle","title":"Dup B","creators":[{"lastName":"D"}],"date":"2018","publicationTitle":"J","DOI":"10/dup","abstractNote":"a","tags":[{"tag":"z"}],"extra":"Citation Key: dupb2018"}}`),
		json.RawMessage(`{"key":"T1","version":1,"data":{"key":"T1","itemType":"journalArticle","title":"Tag One","tags":[{"tag":"AI"}]}}`),
		json.RawMessage(`{"key":"T2","version":1,"data":{"key":"T2","itemType":"journalArticle","title":"Tag Two","tags":[{"tag":"ai"}]}}`),
	}
}

func baselineNewIncompleteItem() json.RawMessage {
	return json.RawMessage(`{"key":"NEW1","version":1,"data":{"key":"NEW1","itemType":"journalArticle","title":"New Incomplete"}}`)
}

func baselineCompleteP1Item() json.RawMessage {
	return json.RawMessage(`{"key":"P1","version":2,"data":{"key":"P1","itemType":"journalArticle","title":"P1 Complete","creators":[{"lastName":"Fixed"}],"date":"2024","publicationTitle":"Journal Fixed","DOI":"10/p1","abstractNote":"abs","tags":[{"tag":"fixed"}],"extra":"Citation Key: fixed2024"}}`)
}

func expectedHealthBaselineIdentities(t *testing.T, preset string) []string {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store for expected identities: %v", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			t.Fatalf("close expected identity store: %v", closeErr)
		}
	}()
	report, err := assembleHealthReport(localQueryStore{db}, newHealthCtx(preset, false), preset, healthPresets[preset], "", scopeResult{All: true, Expr: "library"})
	if err != nil {
		t.Fatalf("assemble expected report: %v", err)
	}
	return FindingIdentities(healthCurrentFindings(report))
}

func readHealthBaselineReportFile(t *testing.T, path string) healthReport {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read report %s: %v", path, err)
	}
	var report healthReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("decode report %s: %v\n%s", path, err, string(data))
	}
	return report
}

func decodeHealthBaselineBadge(t *testing.T, stdout string) healthBadge {
	t.Helper()
	var badge healthBadge
	if err := json.Unmarshal(bytes.TrimSpace([]byte(stdout)), &badge); err != nil {
		t.Fatalf("decode badge %q: %v", stdout, err)
	}
	return badge
}

func assertHealthBaselineFileSchema(t *testing.T, path string, wantPreset string, wantIdentities []string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read baseline %s: %v", path, err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode baseline object: %v\n%s", err, string(data))
	}
	for _, key := range []string{"schema_version", "generated_at", "preset", "identities"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("baseline keys = %v, missing %q", raw, key)
		}
	}
	if len(raw) != 4 {
		t.Fatalf("baseline schema keys = %v, want exactly schema_version/generated_at/preset/identities", raw)
	}
	var baseline healthBaselineFile
	if err := json.Unmarshal(data, &baseline); err != nil {
		t.Fatalf("decode baseline schema: %v", err)
	}
	if baseline.SchemaVersion != 1 {
		t.Fatalf("schema_version = %d, want 1", baseline.SchemaVersion)
	}
	if _, err := time.Parse(time.RFC3339, baseline.GeneratedAt); err != nil {
		t.Fatalf("generated_at = %q, want RFC3339: %v", baseline.GeneratedAt, err)
	}
	if baseline.Preset != wantPreset {
		t.Fatalf("preset = %q, want %q", baseline.Preset, wantPreset)
	}
	if !slices.IsSorted(baseline.Identities) {
		t.Fatalf("identities are not sorted: %+v", baseline.Identities)
	}
	if !slices.Equal(baseline.Identities, wantIdentities) {
		t.Fatalf("identities = %+v, want %+v", baseline.Identities, wantIdentities)
	}
}

func assertNoHealthBaselineTempFiles(t *testing.T, path string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("read baseline dir: %v", err)
	}
	prefix := "." + filepath.Base(path) + ".tmp-"
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			t.Fatalf("atomic baseline write left temp file %q", entry.Name())
		}
	}
}

func assertNewBaselineFindingForKey(t *testing.T, report healthReport, key string) {
	t.Helper()
	if report.Baseline == nil || !report.Baseline.Established {
		t.Fatalf("report.baseline = %+v, want established baseline", report.Baseline)
	}
	for _, finding := range report.Baseline.New {
		if finding.ItemKey == key {
			return
		}
	}
	t.Fatalf("baseline.new = %+v, want a finding for item %s", report.Baseline.New, key)
}

// A busy --write-baseline target must refuse before any baseline read and
// leave the artifact untouched. The sentinel proves no publication happened.
func TestLibraryHealthWriteBaselineBusyPreservesArtifact(t *testing.T) {
	seedBaselineHealthCommandStore(t)
	baseline := filepath.Join(t.TempDir(), "health-baseline.json")
	const sentinel = `{"sentinel":true}` + "\n"
	if err := os.WriteFile(baseline, []byte(sentinel), 0o600); err != nil {
		t.Fatalf("seed baseline: %v", err)
	}
	holdOutputWriterLock(t, baseline)
	_, err := runLibraryHealthBaselineCmd(t, &rootFlags{}, "--write-baseline", baseline)
	assertBusyPrecondition(t, err, "library health --write-baseline")
	got, err := os.ReadFile(baseline)
	if err != nil {
		t.Fatalf("read baseline: %v", err)
	}
	if string(got) != sentinel {
		t.Fatalf("baseline = %q, want sentinel preserved %q", got, sentinel)
	}
	assertNoHealthBaselineTempFiles(t, baseline)
}

// A busy --report target must refuse even with no baseline flags: the
// report-only path still names an output in the collision namespace.
func TestLibraryHealthReportOnlyBusyPreservesArtifact(t *testing.T) {
	seedBaselineHealthCommandStore(t)
	reportPath := filepath.Join(t.TempDir(), "health-report.json")
	const sentinel = `{"sentinel":true}` + "\n"
	if err := os.WriteFile(reportPath, []byte(sentinel), 0o600); err != nil {
		t.Fatalf("seed report: %v", err)
	}
	holdOutputWriterLock(t, reportPath)
	_, err := runLibraryHealthBaselineCmd(t, &rootFlags{}, "--report", reportPath)
	assertBusyPrecondition(t, err, "library health --report")
	got, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	if string(got) != sentinel {
		t.Fatalf("report = %q, want sentinel preserved %q", got, sentinel)
	}
}

// Naming the same file for --write-baseline and --report must acquire one
// lock, not deadlock on a double acquisition: a busy target refuses once,
// and a free target publishes without self-contention.
func TestLibraryHealthSameBaselineAndReportDedupesLock(t *testing.T) {
	seedBaselineHealthCommandStore(t)
	shared := filepath.Join(t.TempDir(), "shared.json")
	holdOutputWriterLock(t, shared)
	_, err := runLibraryHealthBaselineCmd(t, &rootFlags{}, "--write-baseline", shared, "--report", shared)
	assertBusyPrecondition(t, err, "library health shared baseline/report")
}

func TestLibraryHealthSameBaselineAndReportSucceedsWhenFree(t *testing.T) {
	seedBaselineHealthCommandStore(t)
	shared := filepath.Join(t.TempDir(), "shared.json")
	if _, err := runLibraryHealthBaselineCmd(t, &rootFlags{}, "--write-baseline", shared, "--report", shared); err != nil {
		t.Fatalf("shared baseline/report: %v", err)
	}
	if _, err := os.Stat(shared); err != nil {
		t.Fatalf("shared artifact: %v", err)
	}
	assertNoHealthBaselineTempFiles(t, shared)
}

// Read-only health runs name no sidecar and must stay lock-free while an
// unrelated output lock is held.
func TestLibraryHealthReadOnlyStaysLockFreeWhileOutputHeld(t *testing.T) {
	seedBaselineHealthCommandStore(t)
	unrelated := filepath.Join(t.TempDir(), "unrelated.json")
	holdOutputWriterLock(t, unrelated)
	if _, err := runLibraryHealthBaselineCmd(t, &rootFlags{}); err != nil {
		t.Fatalf("read-only health while output held: %v", err)
	}
}

// A run that fails --fail-on-new must not record the findings that failed it:
// the documented CI recipe reads and writes one baseline file, so a rerun of
// the failed job (or the next scheduled run) has to fail again until the
// finding is fixed or the baseline is deliberately refreshed.
func TestLibraryHealthFailedNewGateDoesNotAdvanceBaseline(t *testing.T) {
	home := seedBaselineHealthCommandStore(t)
	baselinePath := filepath.Join(home, "health-baseline.json")
	if _, err := runLibraryHealthBaselineCmd(t, nil,
		"--for", "citation", "--fail-on", "none", "--write-baseline", baselinePath,
	); err != nil {
		t.Fatalf("write baseline: %v", err)
	}
	seeded, err := os.ReadFile(baselinePath)
	if err != nil {
		t.Fatalf("read seeded baseline: %v", err)
	}
	upsertBaselineHealthItems(t, baselineNewIncompleteItem())

	recipe := []string{
		"--for", "citation", "--fail-on", "none",
		"--baseline", baselinePath, "--write-baseline", baselinePath,
		"--fail-on-new", "high",
	}
	for run := 1; run <= 2; run++ {
		_, err := runLibraryHealthBaselineCmd(t, nil, recipe...)
		if code := ExitCode(err); code != 11 {
			t.Fatalf("run %d exit = %d (%v), want gate exit 11 every time the new finding is unfixed", run, code, err)
		}
		got, err := os.ReadFile(baselinePath)
		if err != nil {
			t.Fatalf("read baseline after run %d: %v", run, err)
		}
		if string(got) != string(seeded) {
			t.Fatalf("baseline after failed run %d = %q, want it untouched %q", run, got, seeded)
		}
	}

	// Without --fail-on-new the same invocation accepts the finding.
	if _, err := runLibraryHealthBaselineCmd(t, nil,
		"--for", "citation", "--fail-on", "none",
		"--baseline", baselinePath, "--write-baseline", baselinePath,
	); err != nil {
		t.Fatalf("accepting run: %v", err)
	}
	if _, err := runLibraryHealthBaselineCmd(t, nil, recipe...); err != nil {
		t.Fatalf("run after the baseline accepted the finding = %v, want exit 0", err)
	}
}

// A skipped check observed nothing. Rewriting the baseline must keep the
// identities it already holds for that kind and must not count them resolved,
// or the next healthy run re-alerts every known finding as new.
func TestLibraryHealthSkippedCheckKeepsBaselineIdentities(t *testing.T) {
	home := seedBaselineHealthCommandStore(t)
	baselinePath := filepath.Join(home, "health-baseline.json")
	if _, err := runLibraryHealthBaselineCmd(t, nil,
		"--for", "all", "--fail-on", "none", "--write-baseline", baselinePath,
	); err != nil {
		t.Fatalf("write baseline: %v", err)
	}
	retracted := "retracted_item\x00item\x00RET"
	resolvedMissing := "missing_doi\x00item\x00GONE"
	prior, _, err := readHealthBaseline(baselinePath)
	if err != nil {
		t.Fatalf("read baseline: %v", err)
	}
	prior.Identities = append(prior.Identities, retracted, resolvedMissing)
	data, err := json.Marshal(prior)
	if err != nil {
		t.Fatalf("marshal baseline: %v", err)
	}
	if err := os.WriteFile(baselinePath, data, 0o600); err != nil {
		t.Fatalf("seed baseline: %v", err)
	}

	// --check-retractions is off, so retracted_item is skipped this run.
	reportPath := filepath.Join(home, "skip-report.json")
	if _, err := runLibraryHealthBaselineCmd(t, nil,
		"--for", "all", "--fail-on", "none",
		"--baseline", baselinePath, "--write-baseline", baselinePath,
		"--report", reportPath,
	); err != nil {
		t.Fatalf("skipping run: %v", err)
	}
	report := readHealthBaselineReportFile(t, reportPath)
	if report.Baseline == nil || report.Baseline.ResolvedCount != 1 {
		t.Fatalf("baseline block = %+v, want only the missing_doi identity resolved (the skipped retracted_item one is not)", report.Baseline)
	}
	after, _, err := readHealthBaseline(baselinePath)
	if err != nil {
		t.Fatalf("read rewritten baseline: %v", err)
	}
	if !slices.Contains(after.Identities, retracted) {
		t.Fatalf("rewritten identities = %q, want the skipped check's retracted_item identity carried forward", after.Identities)
	}
	if slices.Contains(after.Identities, resolvedMissing) {
		t.Fatalf("rewritten identities = %q, want the resolved missing_doi identity dropped", after.Identities)
	}
}

// A scope that resolves to no mirrored item inspected nothing, so a gated or
// badge run must refuse instead of reporting a healthy library.
func TestLibraryHealthScopeResolvingNoItemsRefusesGatedRuns(t *testing.T) {
	seedBaselineHealthCommandStore(t)

	for _, scope := range []string{"collection:ZZZZ9999", "tag:no-such-tag"} {
		_, err := runLibraryHealthBaselineCmd(t, nil, "--for", "citation", "--fail-on", "high", "--scope", scope)
		if code := ExitCode(err); code != 9 {
			t.Errorf("--scope %s gated exit = %d (%v), want precondition exit 9", scope, code, err)
		}
	}
	out, err := runLibraryHealthBaselineCmd(t, nil, "--for", "citation", "--scope", "tag:no-such-tag", "--badge")
	if code := ExitCode(err); code != 9 {
		t.Errorf("--badge on an empty scope exit = %d (%v), want 9", code, err)
	}
	if badge := decodeHealthBaselineBadge(t, out); badge.Color == "brightgreen" {
		t.Errorf("badge = %+v, want no green badge for an uninspected scope", badge)
	}

	_, err = runLibraryHealthBaselineCmd(t, nil, "--for", "citation", "--fail-on", "high", "--scope", "item:ZZZZ9999")
	if code := ExitCode(err); code != 3 {
		t.Errorf("--scope item:<phantom> exit = %d (%v), want not-found exit 3", code, err)
	}

	// An ungated informational run may still report the empty cohort.
	if _, err := runLibraryHealthBaselineCmd(t, nil, "--for", "citation", "--fail-on", "none", "--scope", "tag:no-such-tag"); err != nil {
		t.Errorf("ungated empty-scope run = %v, want an informational exit 0", err)
	}

	// A scope that does hold the failing items still trips the gate.
	_, err = runLibraryHealthBaselineCmd(t, nil, "--for", "citation", "--fail-on", "high", "--scope", "tag:y")
	if code := ExitCode(err); code != 11 {
		t.Errorf("--scope tag:y exit = %d (%v), want gate exit 11", code, err)
	}
}
