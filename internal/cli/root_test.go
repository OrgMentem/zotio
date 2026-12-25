// Copyright 2026 OrgMentem and contributors. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// TestIsCobraUsageError covers the six pre-RunE error shapes Cobra and
// pflag can produce before any user RunE runs. Each must be detected so
// the caller can wrap in usageErr() and yield exit code 2.
func TestIsCobraUsageError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		errIn error
		want  bool
	}{
		{"nil", nil, false},
		{"unknown flag", errors.New("unknown flag: --foob"), true},
		{"unknown shorthand flag", errors.New("unknown shorthand flag: 'x' in -x"), true},
		{"unknown command", errors.New("unknown command \"foo\" for \"cli\""), true},
		{"required flag (singular)", errors.New("required flag \"query\" not set"), true},
		{"required flag(s) (plural)", errors.New("required flag(s) \"query\", \"vault\" not set"), true},
		{"flag needs argument", errors.New("flag needs an argument: --query"), true},
		{"invalid argument", errors.New("invalid argument \"abc\" for \"--limit\" flag: strconv.ParseInt: parsing \"abc\": invalid syntax"), true},
		// Non-usage errors must NOT be flagged — they should retain their
		// original (or wrapped *cliError) exit code.
		{"API error pass-through", errors.New("API returned 500"), false},
		{"network error pass-through", errors.New("dial tcp: connection refused"), false},
		// Pattern-tightness regressions: application RunE errors that
		// happen to mention "required flag" / "flag needs an argument" /
		// "invalid argument" as prose must NOT classify as usage errors.
		// The anchored prefixes guard against this; if the patterns are
		// ever loosened back to Contains() these tests catch the drift.
		{"app msg containing 'required flag' as prose", errors.New("the required flag config is missing from the manifest"), false},
		{"app msg containing 'flag needs an argument' as prose", errors.New("this flag needs an argument upstream before retry"), false},
		{"app msg containing 'invalid argument' as prose", errors.New("invalid argument provided to handler at /foo"), false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isCobraUsageError(tc.errIn); got != tc.want {
				t.Errorf("isCobraUsageError(%v) = %v, want %v", tc.errIn, got, tc.want)
			}
		})
	}
}

// TestIsCobraUsageError_SurvivesHintRewrap covers the hint-suggestion
// path in Execute(): after rewrapping an "unknown flag" error with
// fmt.Errorf("%w\nhint: ...", err, ...), the rewrapped error must still
// classify as a usage error so the exit code stays at 2 rather than
// silently falling through to 1.
func TestIsCobraUsageError_SurvivesHintRewrap(t *testing.T) {
	t.Parallel()
	original := errors.New("unknown flag: --foob")
	wrapped := fmt.Errorf("%w\nhint: did you mean --foo?", original)
	if !isCobraUsageError(wrapped) {
		t.Errorf("hint-rewrapped unknown-flag error must still classify as usage error, got: %v", wrapped)
	}
}

// TestExitCode_UsageError_WrappedAsCode2 covers the end-to-end contract:
// after Execute() wraps a Cobra usage error in usageErr(), ExitCode()
// must return 2, not 1. This is the user-visible promise — a bad flag
// exits 2 (POSIX usage convention), not the generic-error-1 fallback.
func TestExitCode_UsageError_WrappedAsCode2(t *testing.T) {
	t.Parallel()
	wrapped := usageErr(errors.New("unknown flag: --foob"))
	if got := ExitCode(wrapped); got != 2 {
		t.Errorf("ExitCode(usageErr(...)) = %d, want 2 (POSIX usage convention)", got)
	}
}

func TestExecuteDeliverRoutesQualityGateFailureReport(t *testing.T) {
	home := seedBaselineHealthCommandStore(t)
	target := filepath.Join(home, "deliver-health-gate.json")

	stdout, _, err := executeRootForDeliverTest(t,
		"--json",
		"--deliver", "file:"+target,
		"library", "health",
		"--for", "citation",
	)
	if code := ExitCode(err); code != 11 {
		t.Fatalf("ExitCode(err) = %d (%v), want quality gate exit 11", code, err)
	}
	if !strings.Contains(err.Error(), "library health gate failed") {
		t.Fatalf("err = %v, want original health gate error", err)
	}
	delivered, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("read delivered report: %v", readErr)
	}
	if string(delivered) != stdout {
		t.Fatalf("delivered report differs from stdout\nstdout=%q\ndelivered=%q", stdout, delivered)
	}
	var report healthReport
	if err := json.Unmarshal(delivered, &report); err != nil {
		t.Fatalf("decode delivered health report %q: %v", delivered, err)
	}
	if report.Gate == nil || report.Gate.Status != "failed" {
		t.Fatalf("delivered gate = %+v, want failed gate report", report.Gate)
	}
}

func TestExecuteDeliverRoutesFreshnessGateFailureReport(t *testing.T) {
	home := seedBaselineHealthCommandStore(t)
	target := filepath.Join(home, "deliver-health-freshness.json")

	stdout, _, err := executeRootForDeliverTest(t,
		"--json",
		"--deliver", "file:"+target,
		"library", "health",
		"--for", "citation",
		"--require-fresh", "1ns",
	)
	if code := ExitCode(err); code != 12 {
		t.Fatalf("ExitCode(err) = %d (%v), want freshness exit 12", code, err)
	}
	if !strings.Contains(err.Error(), "run 'zotio sync' and retry") {
		t.Fatalf("err = %v, want original freshness remediation", err)
	}
	delivered, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("read delivered report: %v", readErr)
	}
	if string(delivered) != stdout {
		t.Fatalf("delivered report differs from stdout\nstdout=%q\ndelivered=%q", stdout, delivered)
	}
	var report healthReport
	if err := json.Unmarshal(delivered, &report); err != nil {
		t.Fatalf("decode delivered health report %q: %v", delivered, err)
	}
	if report.Freshness == nil || !report.Freshness.Stale {
		t.Fatalf("delivered freshness = %+v, want stale freshness report", report.Freshness)
	}
}

func TestExecuteDeliverSkipsUsageErrors(t *testing.T) {
	target := filepath.Join(t.TempDir(), "should-not-exist.json")

	_, _, err := executeRootForDeliverTest(t,
		"--deliver", "file:"+target,
		"--definitely-not-a-zotio-flag",
	)
	if code := ExitCode(err); code != 2 {
		t.Fatalf("ExitCode(err) = %d (%v), want usage exit 2", code, err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("delivered file stat err = %v, want file absent", statErr)
	}
}

func TestExecuteDeliverFailureKeepsCommandOutcome(t *testing.T) {
	home := seedBaselineHealthCommandStore(t)
	targetDir := filepath.Join(home, "deliver-target-dir")
	if err := os.Mkdir(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir deliver target: %v", err)
	}

	_, stderr, err := executeRootForDeliverTest(t,
		"--json",
		"--deliver", "file:"+targetDir,
		"library", "health",
		"--for", "citation",
	)
	// The command's own failure wins over a delivery failure.
	if code := ExitCode(err); code != 11 {
		t.Fatalf("ExitCode(err) = %d (%v), want original quality gate exit 11 despite delivery failure", code, err)
	}
	if !strings.Contains(err.Error(), "library health gate failed") {
		t.Fatalf("err = %v, want original health gate error", err)
	}
	if !strings.Contains(stderr, "warning: deliver to file:") {
		t.Fatalf("stderr = %q, want a warning that the report was not delivered", stderr)
	}
}

func TestExecuteDeliverFailureOnSuccessfulCommandIsNonZero(t *testing.T) {
	home := seedBaselineHealthCommandStore(t)
	targetDir := filepath.Join(home, "deliver-target-dir")
	if err := os.Mkdir(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir deliver target: %v", err)
	}

	_, _, err := executeRootForDeliverTest(t, "--json", "--deliver", "file:"+targetDir, "which", "citation")
	if err == nil {
		t.Fatal("a failed delivery exited 0")
	}
}

func TestExecuteDeliverIsOutputRoutingUnderDryRun(t *testing.T) {
	target := filepath.Join(t.TempDir(), "out.json")
	_, _, err := executeRootForDeliverTest(t, "--dry-run", "--deliver", "file:"+target, "which", "citation")
	if err != nil {
		t.Fatalf("dry-run deliver: %v", err)
	}
	if data, readErr := os.ReadFile(target); readErr != nil || len(data) == 0 {
		t.Fatalf("--deliver under --dry-run wrote %q (err %v), want the command output", data, readErr)
	}
}

func executeRootForDeliverTest(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	// Execute installs the production mutation hooks, which are package
	// globals; scope them to this test so later unit tests do not journal
	// through hooks they never installed.
	installOutcomeHooks(t)

	oldArgs := os.Args
	oldStdout := os.Stdout
	oldStderr := os.Stderr

	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		t.Fatalf("stderr pipe: %v", err)
	}

	stdoutCh := make(chan string, 1)
	stderrCh := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(stdoutR)
		stdoutCh <- string(b)
	}()
	go func() {
		b, _ := io.ReadAll(stderrR)
		stderrCh <- string(b)
	}()

	os.Args = append([]string{"zotio"}, args...)
	os.Stdout = stdoutW
	os.Stderr = stderrW
	execErr := Execute()
	os.Args = oldArgs
	os.Stdout = oldStdout
	os.Stderr = oldStderr

	_ = stdoutW.Close()
	_ = stderrW.Close()
	stdout := <-stdoutCh
	stderr := <-stderrCh
	_ = stdoutR.Close()
	_ = stderrR.Close()

	return stdout, stderr, execErr
}

// TestFilterFields covers --select projection against the four payload
// shapes printed CLIs see in practice: bare arrays, direct objects,
// list envelopes (Stripe/GitHub/Notion-style wrapper + array), and
// flat objects. The envelope cases guard against a regression where
// wrapper-key + array responses returned `{}` because the selector
// heads matched the inner record fields, not the wrapper key.
func TestFilterFields(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		input  string
		fields string
		want   string
	}{
		{
			name:   "bare array element-wise",
			input:  `[{"id":"a","name":"x","other":"y"},{"id":"b","name":"z","other":"w"}]`,
			fields: "id,name",
			want:   `[{"id":"a","name":"x"},{"id":"b","name":"z"}]`,
		},
		{
			name:   "direct object top-level match",
			input:  `{"id":"a","name":"b","other":"c"}`,
			fields: "id,name",
			want:   `{"id":"a","name":"b"}`,
		},
		{
			name:   "envelope single array sibling (orgo {projects:[...]})",
			input:  `{"projects":[{"id":"a","name":"x","other":"y"}]}`,
			fields: "id,name",
			want:   `{"projects":[{"id":"a","name":"x"}]}`,
		},
		{
			name:   "envelope with metadata sibling (github {total_count,items:[...]})",
			input:  `{"total_count":2,"items":[{"id":"a","name":"x","other":"y"},{"id":"b","name":"z","other":"w"}]}`,
			fields: "id,name",
			want:   `{"items":[{"id":"a","name":"x"},{"id":"b","name":"z"}],"total_count":2}`,
		},
		{
			name:   "envelope with metadata sibling (stripe {object,data:[...]})",
			input:  `{"object":"list","data":[{"id":"a","name":"x","other":"y"}]}`,
			fields: "id,name",
			want:   `{"data":[{"id":"a","name":"x"}],"object":"list"}`,
		},
		{
			name:   "selector matches envelope key (no descent into array)",
			input:  `{"projects":[{"id":"a","name":"x","other":"y"}]}`,
			fields: "projects",
			want:   `{"projects":[{"id":"a","name":"x","other":"y"}]}`,
		},
		{
			name:   "dotted-path through envelope key still descends",
			input:  `{"projects":[{"id":"a","name":"x","other":"y"}]}`,
			fields: "projects.id",
			want:   `{"projects":[{"id":"a"}]}`,
		},
		{
			name:   "flat object no match returns empty (no array fallback)",
			input:  `{"a":1,"b":2}`,
			fields: "c",
			want:   `{}`,
		},
		{
			// Null pagination cursors are common envelope metadata.
			// json.Unmarshal accepts JSON null into []json.RawMessage as
			// a nil slice without error, so the array check must reject
			// nil explicitly or null siblings would be coerced to `[]`.
			name:   "envelope preserves null sibling verbatim",
			input:  `{"items":[{"id":"a","name":"x"}],"next_cursor":null}`,
			fields: "id,name",
			want:   `{"items":[{"id":"a","name":"x"}],"next_cursor":null}`,
		},
		{
			// Without a real array sibling the envelope fallback does not
			// fire, so a flat object whose only "extra" key is null still
			// returns {} for a non-matching selector.
			name:   "flat object with null sibling no match returns empty",
			input:  `{"a":1,"b":null}`,
			fields: "c",
			want:   `{}`,
		},
		{
			// Multiple array siblings at the same level each receive the
			// selector independently. Documents that the projection fans
			// out across every array, not just the first one found.
			name:   "envelope with two array siblings filters both",
			input:  `{"events":[{"id":"e1","other":"x"}],"speakers":[{"id":"s1","other":"y"}]}`,
			fields: "id",
			want:   `{"events":[{"id":"e1"}],"speakers":[{"id":"s1"}]}`,
		},
		{
			// Envelope fallback is intentionally one level deep. A nested
			// object envelope like {"data":{"items":[...]}} surfaces no
			// array at the outer level, so the fallback does not fire and
			// the result is the empty-object that flat-no-match would
			// produce. Pins the boundary so a future deeper-walk change
			// is an explicit decision, not an accident.
			name:   "nested object envelope returns empty (one-level only)",
			input:  `{"data":{"items":[{"id":"a","other":"y"}]}}`,
			fields: "id",
			want:   `{}`,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := filterFields(json.RawMessage(tc.input), tc.fields)
			// Normalize both sides through json.Unmarshal+Marshal so
			// map-iteration order does not produce false negatives.
			var gotV, wantV interface{}
			if err := json.Unmarshal(got, &gotV); err != nil {
				t.Fatalf("got is invalid json: %v (raw=%s)", err, string(got))
			}
			if err := json.Unmarshal([]byte(tc.want), &wantV); err != nil {
				t.Fatalf("want is invalid json: %v (raw=%s)", err, tc.want)
			}
			gotBytes, _ := json.Marshal(gotV)
			wantBytes, _ := json.Marshal(wantV)
			if string(gotBytes) != string(wantBytes) {
				t.Errorf("filterFields(%q, %q) = %s, want %s",
					tc.input, tc.fields, string(gotBytes), string(wantBytes))
			}
		})
	}
}

// A mistyped subcommand under a grouping command used to print help and exit
// 0. For a scripted or agent consumer that is a mutation that never ran,
// reported as success — `zotio items empty-trash` was found this way.
func TestUnknownSubcommandUnderAGroupIsAUsageError(t *testing.T) {
	// Not parallel: RootCmd() binds the package-level globals noColor and
	// humanFriendly as flag targets (root.go:271-272), so pflag writes them on
	// every tree construction and two concurrent RootCmd() calls are a data
	// race. Production serialises tree building (Execute builds one; the MCP
	// server holds the mirrored-command slot), so this is a latent coupling
	// these tests must not trip rather than a live defect.
	root := RootCmd()

	cases := []struct {
		name string
		args []string
		want bool
	}{
		{"group with a mistyped subcommand", []string{"items", "empty-trash"}, true},
		{"another group, to prove it is not items-specific", []string{"tags", "nonsense"}, true},
		{"group alone still prints help", []string{"items"}, false},
		{"help flag is not a positional", []string{"items", "--help"}, false},
		// A flag VALUE must not be mistaken for a subcommand: this is why the
		// check parses flags instead of scanning for a leading non-dash token.
		{"flag value is not a positional", []string{"items", "--group", "12345"}, false},
		{"runnable leaf takes its own arguments", []string{"items", "children", "ABCD1234"}, false},
		{"no arguments at all", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := unknownSubcommandErr(root, tc.args)
			if tc.want != (err != nil) {
				t.Fatalf("unknownSubcommandErr(%q) = %v, want error: %v", tc.args, err, tc.want)
			}
			if err == nil {
				return
			}
			// Exit 2 is the conventional usage code; 1 would make a typo
			// indistinguishable from a genuine command failure.
			if got := ExitCode(err); got != 2 {
				t.Fatalf("ExitCode = %d, want 2 for a usage error", got)
			}
			if !strings.Contains(err.Error(), tc.args[1]) {
				t.Fatalf("error = %q, want the rejected token named", err)
			}
		})
	}
}

// Root already reported unknown commands. The fix must not silence it, which
// is exactly what setting Args on the tree did: Cobra consults legacyArgs only
// while Args is nil, and legacyArgs is what makes root's case an error.
func TestRootUnknownCommandStillReportedByCobra(t *testing.T) {
	// Not parallel: see TestUnknownSubcommandUnderAGroupIsAUsageError.
	if _, _, err := RootCmd().Find([]string{"bogus"}); err == nil {
		t.Fatal("root Find accepted an unknown command; legacyArgs no longer applies")
	}
}

// The other tempting fix — giving these groups a RunE — would make them
// Runnable, and Runnable is the predicate the MCP mirror
// (internal/mcp/cobratree/walker.go) and the capability registry use to decide
// what to expose. That would silently publish each group as an agent tool.
//
// Only pure groups are listed. Commands that are deliberately runnable AND
// have subcommands (`export`, `items tags`, `creators audit`, …) are a
// different, legitimate shape: they take their own arguments, so Cobra already
// rejects a bad one and unknownSubcommandErr correctly stands aside.
func TestPureGroupCommandsStayNonRunnable(t *testing.T) {
	// Not parallel: see TestUnknownSubcommandUnderAGroupIsAUsageError.
	root := RootCmd()
	for _, path := range [][]string{{"items"}, {"tags"}, {"collections"}, {"attachments"}, {"auth"}} {
		cmd, _, err := root.Find(path)
		if err != nil || cmd == nil || cmd.CommandPath() != "zotio "+path[0] {
			t.Fatalf("Find(%q) = %v, %v; the command was renamed or removed", path, cmd, err)
		}
		if !cmd.HasSubCommands() {
			t.Fatalf("%q has no subcommands; it is no longer a group and this guard is vacuous", path[0])
		}
		if cmd.Runnable() {
			t.Fatalf("%q became runnable: it would now be exposed as an agent tool, and "+
				"unknownSubcommandErr would stop rejecting its mistyped subcommands", path[0])
		}
	}
}

// ExecuteRootInProcess is the only place that owns the --deliver spool, so an
// in-process caller that never goes through Execute() must still see the
// captured output delivered to the sink, keep its own capture, and be left with
// no spool temp file.
func TestExecuteRootInProcessDeliversCapturedOutputAndRemovesSpool(t *testing.T) {
	// Not parallel: RootCmd() binds package-level globals.
	target := filepath.Join(t.TempDir(), "out.json")
	root := RootCmd()
	var captured, capturedErr bytes.Buffer
	root.SetOut(&captured)
	root.SetErr(&capturedErr)
	root.SetArgs([]string{"which", "citation", "--deliver", "file:" + target})

	if err := ExecuteRootInProcess(context.Background(), root); err != nil {
		t.Fatalf("ExecuteRootInProcess: %v (stderr %q)", err, capturedErr.String())
	}

	delivered, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("deliver sink: %v", err)
	}
	if len(delivered) == 0 {
		t.Fatal("deliver sink is empty: the captured output never reached it")
	}
	// The spool is a copy, not a diversion: an in-process caller reads the same
	// bytes from the writer it installed.
	if captured.String() != string(delivered) {
		t.Fatalf("caller capture = %q, delivered = %q; want identical", captured.String(), delivered)
	}
	assertNoDeliverTemp(t, target)
}

// The case a PersistentPostRunE hook cannot cover: Cobra abandons the execution
// as soon as a persistent pre-run hook, flag validation or RunE returns an
// error, so no post-run hook fires — and the spool is opened by that very
// pre-run hook, one statement before this failure. --data-source is validated
// after the spool is created, which makes it the smallest reproduction.
func TestExecuteRootInProcessRemovesSpoolWhenCommandFails(t *testing.T) {
	// Not parallel: RootCmd() binds package-level globals.
	target := filepath.Join(t.TempDir(), "out.json")
	root := RootCmd()
	var captured bytes.Buffer
	root.SetOut(&captured)
	root.SetErr(&captured)
	root.SetArgs([]string{"which", "citation", "--deliver", "file:" + target, "--data-source", "bogus"})

	err := ExecuteRootInProcess(context.Background(), root)
	if err == nil {
		t.Fatal("ExecuteRootInProcess succeeded; --data-source bogus must fail after the spool is opened")
	}
	if !strings.Contains(err.Error(), "--data-source") {
		t.Fatalf("error = %v, want the --data-source validation failure", err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("target exists after a failed command: %v", statErr)
	}
	assertNoDeliverTemp(t, target)
}

// The lifecycle case no persistent post-run hook can reach, and the one the
// pre-run failure above cannot prove: Cobra abandons the execution the moment
// RunE returns an error, so a spool claimed in a PersistentPostRunE would leak
// its temp file AND drop output the command had already written — output the
// user asked to have delivered. A leaf added to the real tree here because no
// shipped command writes and then fails without a live library.
func TestExecuteRootInProcessDeliversAndRemovesSpoolAfterRunEError(t *testing.T) {
	// Not parallel: RootCmd() binds package-level globals.
	target := filepath.Join(t.TempDir(), "out.json")
	const payload = "{\"probe\":\"written before the failure\"}\n"
	failure := errors.New("probe failed after writing its output")

	root := RootCmd()
	root.AddCommand(&cobra.Command{
		Use: "run-failure-probe",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := io.WriteString(cmd.OutOrStdout(), payload); err != nil {
				return err
			}
			return failure
		},
	})
	var captured, capturedErr bytes.Buffer
	root.SetOut(&captured)
	root.SetErr(&capturedErr)
	root.SetArgs([]string{"run-failure-probe", "--deliver", "file:" + target})

	err := ExecuteRootInProcess(context.Background(), root)
	if !errors.Is(err, failure) {
		t.Fatalf("error = %v (stderr %q), want the RunE failure", err, capturedErr.String())
	}

	delivered, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("deliver sink after a RunE error: %v", readErr)
	}
	if string(delivered) != payload {
		t.Fatalf("delivered = %q, want the output the failing command produced (%q)", delivered, payload)
	}
	if captured.String() != payload {
		t.Fatalf("caller capture = %q, want %q", captured.String(), payload)
	}
	assertNoDeliverTemp(t, target)
}

// --data-source live asks for the current answer; the Web read client must not
// serve it from the response cache.
func TestWebReadClientSkipsCacheForLiveSource(t *testing.T) {
	isolateAuthHome(t)
	t.Setenv("ZOTERO_API_KEY", "test-key")
	t.Setenv("ZOTERO_USER_ID", "1")
	for source, want := range map[string]bool{"auto": false, "live": true} {
		flags := &rootFlags{dataSource: source}
		c, err := flags.newWebReadClient(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if c.NoCache != want {
			t.Errorf("--data-source %s: NoCache = %v, want %v", source, c.NoCache, want)
		}
	}
}

// A command that refused to start has no result: its refusal envelope must not
// replace the file a previous run delivered.
func TestPreconditionRefusalKeepsThePreviousDeliveredFile(t *testing.T) {
	target := filepath.Join(t.TempDir(), "refs.bib")
	if err := os.WriteFile(target, []byte("PREVIOUS"), 0o600); err != nil {
		t.Fatal(err)
	}
	flags := &rootFlags{}
	root := newRootCmd(flags)
	root.SilenceErrors, root.SilenceUsage = true, true
	var out bytes.Buffer
	root.SetOut(&out)
	root.AddCommand(&cobra.Command{Use: "refuse", RunE: func(cmd *cobra.Command, _ []string) error {
		return emitPreconditionUnmetWithRemediation(cmd.OutOrStdout(), flags, "refuse", preconditionLiveLocalAPI, "Zotero is closed", nil)
	}})
	root.SetArgs([]string{"refuse", "--json", "--deliver", "file:" + target})
	if err := ExecuteRootInProcess(context.Background(), root); ExitCode(err) != 9 {
		t.Fatalf("error = %v (exit %d), want exit 9", err, ExitCode(err))
	}
	if !strings.Contains(out.String(), "precondition_unmet") {
		t.Fatalf("stdout = %q, want the refusal", out.String())
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "PREVIOUS" {
		t.Fatalf("delivered file = %q, %v; want the previous content", got, err)
	}
}

// An export delivered to a file publishes like --output: a run that stopped
// halfway keeps the previous file, and an empty result replaces it. Any other
// command delivers its report, also a failed one.
func TestDeliveredFileFollowsTheResultOfAnExport(t *testing.T) {
	for name, tc := range map[string]struct {
		use, output string
		err         error
		args        []string
		want        string
	}{
		"export failed halfway":  {use: "export", output: "page one", err: apiErr(errors.New("page two failed")), want: "PREVIOUS"},
		"export empty":           {use: "export", want: ""},
		"export quiet and empty": {use: "export", args: []string{"--quiet"}, want: "PREVIOUS"},
		"export to --output":     {use: "export", args: []string{"--output", "elsewhere"}, want: "PREVIOUS"},
		"report of a failed run": {use: "probe", output: "report", err: errors.New("one entry failed"), want: "report"},
		"report on stderr only":  {use: "probe", want: "PREVIOUS"},
		"indeterminate gate, 9":  {use: "probe", output: "report", err: preconditionErr(errors.New("gate")), want: "report"},
	} {
		t.Run(name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "refs.bib")
			if err := os.WriteFile(target, []byte("PREVIOUS"), 0o600); err != nil {
				t.Fatal(err)
			}
			root := RootCmd()
			root.SilenceErrors, root.SilenceUsage = true, true
			root.SetOut(io.Discard)
			for _, cmd := range root.Commands() {
				if cmd.Name() == tc.use {
					root.RemoveCommand(cmd)
				}
			}
			probe := &cobra.Command{Use: tc.use, RunE: func(cmd *cobra.Command, _ []string) error {
				if tc.output != "" {
					fmt.Fprint(cmd.OutOrStdout(), tc.output)
				}
				return tc.err
			}}
			probe.Flags().String("output", "", "")
			root.AddCommand(probe)
			root.SetArgs(append([]string{tc.use, "--deliver", "file:" + target}, tc.args...))
			if err := ExecuteRootInProcess(t.Context(), root); !errors.Is(err, tc.err) {
				t.Fatalf("error = %v, want %v", err, tc.err)
			}
			if got, err := os.ReadFile(target); err != nil || string(got) != tc.want {
				t.Fatalf("delivered file = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// The outer workflow run delivers for the ambient profile and holds the lock of
// its file; a step must not claim the same sink.
func TestWorkflowStepLeavesTheAmbientProfileSinkToTheRun(t *testing.T) {
	isolateAuthHome(t)
	target := filepath.Join(t.TempDir(), "run.json")
	if _, err := executeRootForTest(t, "profile", "save", "nightly", "--agent", "--deliver", "file:"+target); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZOTERO_PROFILE", "nightly")
	spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	if out, err := executeRootForTest(t, "workflow", "run", spec, "--yes"); err != nil {
		t.Fatalf("workflow run = %v\n%s", err, out)
	}
	if data, err := os.ReadFile(target); err != nil || !strings.Contains(string(data), `"steps"`) {
		t.Fatalf("delivered = %q, %v; want the report of the run", data, err)
	}
}

func executeRootForTest(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	root := RootCmd()
	root.SilenceErrors, root.SilenceUsage = true, true
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(args)
	err := ExecuteRootInProcess(t.Context(), root)
	return out.String(), err
}
