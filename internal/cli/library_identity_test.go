// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"zotio/internal/config"
	"zotio/internal/store"
)

// isolateLibraryIdentityEnv points every path and credential at a temporary
// installation, so no test reads the operator's configuration or mirror.
func isolateLibraryIdentityEnv(t *testing.T, baseURL, userID string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_DATA_DIR", t.TempDir())
	t.Setenv("ZOTERO_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("ZOTERO_API_KEY", "")
	t.Setenv("ZOTERO_GROUP", "")
	t.Setenv("ZOTIO_DEMO", "")
	t.Setenv("ZOTERO_BASE_URL", baseURL)
	t.Setenv("ZOTERO_USER_ID", userID)
	saved := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(saved) })
}

// libraryIdentityFor is the configured identity of the library a write reaches.
func libraryIdentityFor(configPath, group string) (string, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return "", configErr(err)
	}
	identity, _ := configuredLibrary(cfg, group, true)
	return identity, nil
}

func TestLibraryIdentityForUsesOfflineEvidence(t *testing.T) {
	const desktop = "http://localhost:23119/api/users/0"
	cases := []struct {
		name, base, userID, group, want string
	}{
		{name: "group selector", base: desktop, group: "123", want: "groups/123"},
		{name: "leading zeros name the same group", base: desktop, group: "0123", want: "groups/123"},
		{name: "group selector wins over user", base: "https://api.zotero.org/users/456", userID: "789", group: "123", want: "groups/123"},
		{name: "web base names the user", base: "https://api.zotero.org/users/456", want: "users/456"},
		{name: "base names a group", base: "http://localhost:23119/api/groups/55", want: "groups/55"},
		{name: "desktop alias with a bound user ID", base: desktop, userID: "789", want: "users/789"},
		{name: "desktop alias alone is unknown", base: desktop, want: ""},
		{name: "a zero user ID is no identity", base: desktop, userID: "0", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateLibraryIdentityEnv(t, tc.base, tc.userID)
			got, err := libraryIdentityFor("", tc.group)
			if err != nil || got != tc.want {
				t.Fatalf("libraryIdentityFor(%q) = %q, %v; want %q", tc.group, got, err, tc.want)
			}
		})
	}
}

func seedIdentityMirror(t *testing.T, items ...string) {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	rows := make([]json.RawMessage, len(items))
	for i, item := range items {
		rows[i] = json.RawMessage(item)
	}
	if _, _, err := db.UpsertBatch("items", rows); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

func TestCanceledMirrorReadDoesNotSubstituteTheConfiguredLibrary(t *testing.T) {
	isolateLibraryIdentityEnv(t, "https://api.zotero.org/users/789", "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	id, _, err := (&rootFlags{}).readLibraryIdentityOrMirror(ctx)
	if !errors.Is(err, context.Canceled) || id != "" {
		t.Fatalf("identity = %q, error = %v; want only the cancellation", id, err)
	}
}

func TestTargetLibraryIdentityReadsTheMirrorLibrary(t *testing.T) {
	isolateLibraryIdentityEnv(t, "http://localhost:23119/api/users/0", "")
	flags := &rootFlags{maxChanges: -1}
	identity := func() (string, string, error) {
		t.Helper()
		return flags.libraryIdentityOrMirror(context.Background(), true)
	}
	if got, warning, err := identity(); err != nil || got != "" || warning != "" {
		t.Fatalf("without a mirror: %q, %q, %v; want unknown", got, warning, err)
	}
	// A row synced before desktop signed in records ID 0 and proves nothing.
	seedIdentityMirror(t, `{"key":"ABCD2345","version":1,"library":{"type":"user","id":0},"data":{"key":"ABCD2345","itemType":"book"}}`)
	if got, _, err := identity(); err != nil || got != "" {
		t.Fatalf("ID-0 mirror: %q, %v; want unknown", got, err)
	}
	seedIdentityMirror(t, `{"key":"BCDE3456","version":1,"library":{"type":"user","id":555},"data":{"key":"BCDE3456","itemType":"book"}}`)
	if got, warning, err := identity(); err != nil || got != "users/555" || warning != "" {
		t.Fatalf("signed-in mirror: %q, %q, %v; want users/555", got, warning, err)
	}
	t.Setenv("ZOTERO_USER_ID", "555")
	if got, warning, err := identity(); err != nil || got != "users/555" || warning != "" {
		t.Fatalf("mirror agreeing with the account: %q, %q, %v; want users/555", got, warning, err)
	}

	// The key belongs to another account than the desktop the mirror reads:
	// the data is the desktop's, and no sync reconciles the two.
	t.Setenv("ZOTERO_USER_ID", "789")
	got, warning, err := identity()
	if err != nil || got != "users/555" || !strings.Contains(warning, "users/789") || !strings.Contains(warning, "no sync can reconcile") {
		t.Fatalf("desktop and key on different accounts: %q, %q, %v; want users/555 with that warning", got, warning, err)
	}
	// A Web base names the configured library: a mirror of another is stale.
	t.Setenv("ZOTERO_USER_ID", "")
	t.Setenv("ZOTERO_BASE_URL", "https://api.zotero.org/users/789")
	got, warning, err = identity()
	if err != nil || got != "users/555" || !strings.Contains(warning, "zotio sync --full") {
		t.Fatalf("stale mirror: %q, %q, %v; want users/555 with a full-sync warning", got, warning, err)
	}

	// Two libraries in one mirror: no single row may vouch for it.
	seedIdentityMirror(t, `{"key":"CDEF4567","version":1,"library":{"type":"user","id":556},"data":{"key":"CDEF4567","itemType":"book"}}`)
	_, _, err = identity()
	if ExitCode(err) != 9 || !strings.Contains(err.Error(), "users/555, users/556") || !strings.Contains(err.Error(), "zotio sync --full") {
		t.Fatalf("mixed mirror: %v, want exit 9 naming both libraries and zotio sync --full", err)
	}
}

// Rows whose library has no user or group type prove nothing about the
// mirror's library and do not fail the read.
func TestMirrorLibraryIgnoresRowsWithoutALibraryType(t *testing.T) {
	isolateLibraryIdentityEnv(t, "http://localhost:23119/api/users/0", "")
	seedIdentityMirror(t,
		`{"key":"ABCD2345","version":1,"library":{"id":7},"data":{"key":"ABCD2345","itemType":"book"}}`,
		`{"key":"BCDE3456","version":1,"library":{"type":"user","id":555},"data":{"key":"BCDE3456","itemType":"book"}}`)
	if got, _, err := (&rootFlags{maxChanges: -1}).libraryIdentityOrMirror(context.Background(), true); err != nil || got != "users/555" {
		t.Fatalf("identity = %q, %v; want users/555 with the untyped row ignored", got, err)
	}
}

func TestLibraryScopedCommandAppendsOnlyTheGroupSelector(t *testing.T) {
	commands := []string{
		"zotio items duplicates resolve --doi",
		"zotio tags audit fix --yes --prefer title",
	}
	for _, command := range commands {
		if got := libraryScopedCommand(&rootFlags{}, command); got != command {
			t.Errorf("personal %q = %q, want it unchanged", command, got)
		}
		if got := libraryScopedCommand(nil, command); got != command {
			t.Errorf("no flags %q = %q, want it unchanged", command, got)
		}
		// The selector is repeated as typed: --group 0123 opens its own mirror.
		if got, want := libraryScopedCommand(&rootFlags{group: "0123"}, command), command+" --group 0123"; got != want {
			t.Errorf("group %q = %q, want %q", command, got, want)
		}
	}
	if got := libraryScopedCommand(&rootFlags{group: "123"}, "Open Zotero desktop"); got != "Open Zotero desktop" {
		t.Errorf("prose = %q, want it unchanged", got)
	}
}

// The selector depends on the flags alone: values that contain "--group" are
// quoted data and must not suppress it.
func TestRenderFollowUpCommandIgnoresGroupTextInValues(t *testing.T) {
	path := "/tmp/notes --group draft/a.pdf"
	parts := []commandPart{commandText("attachments add ABCD2345"), commandValue(path), commandText("--attach-mode stored --via web --yes")}
	personal := `zotio attachments add ABCD2345 "/tmp/notes --group draft/a.pdf" --attach-mode stored --via web --yes`
	if got := renderFollowUpCommand("", strconv.Quote, parts...); got != personal {
		t.Fatalf("personal = %q, want %q", got, personal)
	}
	if got := renderFollowUpCommand("123", strconv.Quote, parts...); got != personal+" --group 123" {
		t.Fatalf("group = %q, want the selector after the quoted path", got)
	}
	tagRows, countRows := tagAuditFixtureRows(map[string]int{"x --group y": 2, "X --group y": 1})
	plans := buildTagAuditPlansFor("123", tagRows, countRows, tagAuditPreferFrequency, nil)
	if len(plans) != 1 || len(plans[0].RenameCommands) != 1 || plans[0].RenameCommands[0] != "zotio tags rename --from 'X --group y' --to 'x --group y' --group 123" {
		t.Fatalf("rename commands = %+v, want the selector after the quoted tags", plans)
	}
}

// healthReportCommands lists every copyable command a health JSON report
// carries, in report order.
func healthReportCommands(t *testing.T, stdout string) []string {
	t.Helper()
	var report healthReport
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("decode health report %q: %v", stdout, err)
	}
	var commands []string
	for _, f := range report.Findings {
		if f.RecommendedAction != nil && f.RecommendedAction.Command != "" {
			commands = append(commands, f.RecommendedAction.Command)
		}
	}
	for _, skip := range report.Skipped {
		for _, r := range skip.Remediation {
			if r.Command != "" {
				commands = append(commands, r.Command)
			}
		}
	}
	for _, step := range report.RemediationPlan {
		commands = append(commands, step.Command)
	}
	return commands
}

func runHealthFollowUpCommands(t *testing.T, group string) []string {
	t.Helper()
	seedBaselineHealthCommandStore(t)
	if group != "" {
		// The group's own mirror, which a --group run reads.
		setActiveGroupID(group)
		upsertBaselineHealthItems(t, baselineSeedHealthItems()...)
	}
	stdout, err := runLibraryHealthBaselineCmd(t, &rootFlags{group: group, maxChanges: -1}, "--for", "all", "--fail-on", "none")
	if err != nil {
		t.Fatalf("library health (group %q): %v", group, err)
	}
	return healthReportCommands(t, stdout)
}

func TestLibraryHealthFollowUpCommandsKeepTheGroup(t *testing.T) {
	// Today's text for a personal run, byte for byte.
	personal := runHealthFollowUpCommands(t, "")
	want := []string{
		"zotio items enrich --missing-abstract --keys-from -",
		"zotio items enrich --missing-citation --keys-from -",
		"zotio items enrich --missing-doi --keys-from -",
		"zotio items enrich --missing-pdf --keys-from -",
		"zotio items enrich --missing-subjects --keys-from -",
		"zotio library health --for all --check-retractions",
		"zotio library health --for all --verify-files",
		"zotio tags audit fix",
	}
	distinct := slices.Compact(slices.Sorted(slices.Values(personal)))
	if !slices.Equal(distinct, want) {
		t.Errorf("personal commands = %q, want exactly %q", distinct, want)
	}

	grouped := runHealthFollowUpCommands(t, "123")
	if len(grouped) != len(personal) {
		t.Fatalf("group run printed %d commands, personal %d: %q vs %q", len(grouped), len(personal), grouped, personal)
	}
	for i, command := range grouped {
		if command != personal[i]+" --group 123" {
			t.Errorf("group command %d = %q, want %q", i, command, personal[i]+" --group 123")
		}
	}
}

func tagsAuditFollowUpOutput(t *testing.T, group string) (string, tagAuditResult) {
	t.Helper()
	seedBaselineHealthCommandStore(t)
	flags := &rootFlags{group: group, maxChanges: -1}
	if group != "" {
		setActiveGroupID(group)
		upsertBaselineHealthItems(t, baselineSeedHealthItems()...)
	}
	cmd := newTagsAuditCmd(flags)
	cmd.SetContext(context.Background())
	var out bytes.Buffer
	cmd.SetOut(&out)
	res, err := readTagAudit(cmd, flags, tagAuditPreferTitle)
	if err != nil {
		t.Fatalf("tags audit: %v", err)
	}
	if err := printTagAuditReport(cmd, flags, res.TotalTags, res.Plans, tagAuditPreferTitle); err != nil {
		t.Fatalf("print tags audit: %v", err)
	}
	return out.String(), res
}

func TestTagsAuditFollowUpCommandsKeepTheGroup(t *testing.T) {
	const personalFix = "zotio tags audit fix --yes --prefer title"
	const personalRename = "zotio tags rename --from 'ai' --to 'Ai'"
	out, res := tagsAuditFollowUpOutput(t, "")
	if !strings.Contains(out, personalFix) || strings.Contains(out, "--group") || !strings.Contains(out, "\n"+personalRename+"\n") {
		t.Fatalf("personal report = %q, want %q and %q unchanged", out, personalFix, personalRename)
	}
	if len(res.Findings) == 0 || res.Findings[0].RecommendedAction.Command != "zotio tags audit fix" {
		t.Fatalf("personal findings = %+v, want the unscoped fix command", res.Findings)
	}

	out, res = tagsAuditFollowUpOutput(t, "123")
	if !strings.Contains(out, personalFix+" --group 123") || !strings.Contains(out, "\n"+personalRename+" --group 123\n") {
		t.Fatalf("group report = %q, want both commands with --group 123", out)
	}
	for _, plan := range res.Plans {
		for _, command := range plan.RenameCommands {
			if !strings.HasSuffix(command, " --group 123") {
				t.Errorf("group rename command %q lacks --group 123", command)
			}
		}
	}
	for _, f := range res.Findings {
		if f.RecommendedAction.Command != "zotio tags audit fix --group 123" {
			t.Errorf("group finding command = %q, want zotio tags audit fix --group 123", f.RecommendedAction.Command)
		}
	}
}

func TestInitHealthStepRemediationKeepsTheGroup(t *testing.T) {
	isolateLibraryIdentityEnv(t, "http://localhost:23119/api/users/0", "")
	for group, want := range map[string]string{"": "run zotio sync first", "123": "run zotio sync --group 123 first"} {
		flags := &rootFlags{group: group, maxChanges: -1}
		cmd := newInitCmd(flags)
		cmd.SetContext(context.Background())
		_, step, _, err := runInitHealthStep(cmd, flags)
		if err != nil || step.Remediation != want {
			t.Errorf("group %q health remediation = %q (%v), want %q", group, step.Remediation, err, want)
		}
	}
}

func TestInitSyncConsentRemediationKeepsTheGroup(t *testing.T) {
	isolateLibraryIdentityEnv(t, "http://localhost:23119/api/users/0", "")
	for group, want := range map[string]string{
		"":    "rerun zotio init --yes to approve the first sync, or run zotio sync",
		"123": "rerun zotio init --yes --group 123 to approve the first sync, or run zotio sync --group 123",
	} {
		flags := &rootFlags{group: group, noInput: true, maxChanges: -1}
		cmd := newInitCmd(flags)
		cmd.SetContext(context.Background())
		_, step, _, err := runInitSyncStep(cmd, flags, bufio.NewReader(strings.NewReader("")), true)
		if err != nil || step.Status != "consent_required" || step.Remediation != want {
			t.Errorf("group %q sync step = %+v (%v), want remediation %q", group, step, err, want)
		}
	}
}
