// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// --quiet promises to print nothing, also for commands with a text renderer of
// their own; a file sink still receives the output.
func TestQuietPrintsNothing(t *testing.T) {
	isolateAuthHome(t)
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0")
	fastRetryBackoff(t)
	spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		root := RootCmd()
		root.SilenceErrors, root.SilenceUsage = true, true
		root.SetOut(&out)
		root.SetErr(io.Discard)
		root.SetArgs(args)
		_ = ExecuteRootInProcess(t.Context(), root)
		return out.String()
	}
	for _, args := range [][]string{
		{"doctor"},
		{"workflow", "run", spec},
		{"feedback", "text"},
		{"profile", "save", "p", "--compact"},
		{"demo"},
	} {
		if out := run(append(args, "--dry-run")...); out == "" && args[0] != "doctor" {
			t.Fatalf("%v prints nothing without --quiet, so this case proves nothing", args)
		}
		if out := run(append(args, "--dry-run", "--quiet")...); out != "" {
			t.Errorf("%v --quiet printed %q", args, out)
		}
	}

	target := filepath.Join(t.TempDir(), "report.txt")
	if out := run("workflow", "run", spec, "--quiet", "--deliver", "file:"+target); out != "" {
		t.Errorf("--quiet with --deliver printed %q", out)
	}
	if data, err := os.ReadFile(target); err != nil || len(data) == 0 {
		t.Errorf("delivered report = %q, %v; want the output that --quiet hides", data, err)
	}
}

// An argument substituted from library data must not drive the terminal or add
// a report line.
func TestWorkflowRunTextReportIsSanitized(t *testing.T) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	report := workflowRunReport{Mode: workflowRunModePreview, Steps: []workflowRunStepReport{
		{Index: 1, Status: "ok", Args: []string{"items", "find", "--title", "x\x1b]0;title\a\n2\tforged\tok"}},
		{Index: 2, Status: "failed", Args: []string{"sync"}, Error: "remote said \x1b[2J"},
		{Index: 3, Status: "ok", Args: []string{"items"}, Destructive: true, Output: "a\u009bb\u202e"},
	}}
	if err := renderWorkflowRunReport(cmd, &rootFlags{}, report); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.ContainsAny(got, "\x1b\a\u009b\u202e") || strings.Count(got, "\n") != 6 {
		t.Fatalf("report = %q, want six lines without control bytes", got)
	}
}

// A question that --quiet hides must not be asked: Enter would answer it.
func TestInitQuietAsksNothing(t *testing.T) {
	isolateAuthHome(t)
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0")
	fastRetryBackoff(t)
	in := strings.NewReader("\n\n\n")
	root := RootCmd()
	root.SilenceErrors, root.SilenceUsage = true, true
	root.SetIn(in)
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"init", "--quiet"})
	_ = ExecuteRootInProcess(t.Context(), root)
	if in.Len() != 3 {
		t.Fatalf("init --quiet read %d bytes of input for questions it did not show", 3-in.Len())
	}
}

func TestPlainCellKeepsBidirectionalMarks(t *testing.T) {
	if got, want := plainCell("\u2067שלום\u2069\x1b"), "\u2067שלום\u2069\ufffd"; got != want {
		t.Fatalf("plainCell = %q, want %q", got, want)
	}
}
