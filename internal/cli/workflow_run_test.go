// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"zotio/internal/config"
	"zotio/internal/desktop"
)

func writeWorkflowRunTestSpec(t *testing.T, spec workflowRunSpec) string {
	t.Helper()
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal workflow spec: %v", err)
	}
	path := filepath.Join(t.TempDir(), "workflow.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write workflow spec: %v", err)
	}
	return path
}

func runWorkflowRunTestCmd(t *testing.T, spec workflowRunSpec) (workflowRunReport, string, error) {
	t.Helper()
	return runWorkflowRunTestCmdAtPath(t, writeWorkflowRunTestSpec(t, spec), false, false)
}

func runWorkflowRunApplyTestCmd(t *testing.T, spec workflowRunSpec) (workflowRunReport, string, error) {
	t.Helper()
	return runWorkflowRunTestCmdAtPath(t, writeWorkflowRunTestSpec(t, spec), true, false)
}

func runWorkflowRunTestCmdAtPath(t *testing.T, path string, apply, resume bool) (workflowRunReport, string, error) {
	t.Helper()
	return runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: apply, Resume: resume})
}

func runWorkflowRunTestCmdAtPathWithVars(t *testing.T, path string, apply, resume bool, vars []string) (workflowRunReport, string, error) {
	t.Helper()
	return runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{
		Yes:          apply,
		Resume:       resume,
		VarOverrides: vars,
	})
}

func runWorkflowRunTestCmdAtPathWithInvocation(t *testing.T, path string, inv workflowRunInvocation) (workflowRunReport, string, error) {
	t.Helper()
	cmd := RootCmd()
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	args := []string{"--json"}
	if inv.Yes {
		args = append(args, "--yes")
	}
	if inv.DryRun {
		args = append(args, "--dry-run")
	}
	if inv.Group != "" {
		args = append(args, "--group", inv.Group)
	}
	if inv.Agent {
		args = append(args, "--agent")
	}
	if inv.NoInput {
		args = append(args, "--no-input")
	}
	args = append(args, "workflow", "run")
	if inv.Resume {
		args = append(args, "--resume")
	}
	for _, variable := range inv.VarOverrides {
		args = append(args, "--var", variable)
	}
	args = append(args, path)
	cmd.SetArgs(args)
	err := cmd.Execute()
	var report workflowRunReport
	if out.Len() > 0 {
		if decodeErr := json.Unmarshal(out.Bytes(), &report); decodeErr != nil {
			t.Fatalf("decode workflow report %q: %v", out.String(), decodeErr)
		}
	}
	return report, errOut.String(), err
}

func TestWorkflowRunReportsSuccessfulSteps(t *testing.T) {
	report, stderr, err := runWorkflowRunTestCmd(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
		{Args: []string{"--help"}},
	}})
	if err != nil {
		t.Fatalf("workflow run succeeded steps: %v; stderr=%s", err, stderr)
	}
	if !report.OK {
		t.Fatalf("report.OK = false, want true: %+v", report)
	}
	if report.Mode != workflowRunModePreview || report.RunID != "" {
		t.Fatalf("preview report = %+v, want mode=%q without run ID", report, workflowRunModePreview)
	}
	if len(report.Steps) != 2 {
		t.Fatalf("steps = %d, want 2", len(report.Steps))
	}
	for _, step := range report.Steps {
		if !step.OK || step.Status != "ok" || step.Error != "" {
			t.Fatalf("step = %+v, want ok without error", step)
		}
	}
}

// A step whose command rejects --dry-run (sync, watch, init)
// is skipped in a preview with an explicit reason, and later steps still run.
// Running it would perform the write; injecting --dry-run would fail the
// preview with exit 2.
func TestWorkflowRunPreviewSkipsStepsThatCannotPreview(t *testing.T) {
	report, stderr, err := runWorkflowRunTestCmd(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Name: "refresh", Args: []string{"sync"}},
		{Name: "after", Args: []string{"version"}},
	}})
	if err != nil {
		t.Fatalf("preview with a sync step: %v; stderr=%s", err, stderr)
	}
	if !report.OK || len(report.Steps) != 2 {
		t.Fatalf("report = %+v, want ok with 2 steps", report)
	}
	if got := report.Steps[0]; !got.OK || got.Status != "skipped" || got.Reason != workflowRunNotPreviewableReason {
		t.Fatalf("sync step = %+v, want skipped with reason %q", got, workflowRunNotPreviewableReason)
	}
	if got := report.Steps[1]; !got.OK || got.Status != "ok" {
		t.Fatalf("step after sync = %+v, want it to run", got)
	}
}

func TestWorkflowRunStopsAfterFailureByDefault(t *testing.T) {
	report, _, err := runWorkflowRunTestCmd(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"definitely-not-a-command"}},
		{Args: []string{"--help"}},
	}})
	if err == nil {
		t.Fatal("expected workflow error")
	}
	if report.OK {
		t.Fatalf("report.OK = true, want false: %+v", report)
	}
	if len(report.Steps) != 2 {
		t.Fatalf("steps = %d, want 2", len(report.Steps))
	}
	if report.Steps[0].OK || report.Steps[0].Status != "failed" || !strings.Contains(report.Steps[0].Error, "unknown command") {
		t.Fatalf("first step = %+v, want failed unknown command", report.Steps[0])
	}
	if report.Steps[1].OK || report.Steps[1].Status != "not_attempted" || report.Steps[1].Output != "" {
		t.Fatalf("second step = %+v, want not_attempted", report.Steps[1])
	}
}

func TestWorkflowCancellationStopsBeforeDispatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	spec := workflowRunSpec{
		ContinueOnError: true,
		Steps:           []workflowRunStepSpec{{Args: []string{"version"}}, {Args: []string{"--help"}}},
	}
	report, err := executeWorkflowRunSpecWithRootFactory(ctx, spec, workflowRunExecution{Mode: workflowRunModePreview}, RootCmd)
	if !errors.Is(err, context.Canceled) || report.OK || len(report.Steps) != 2 {
		t.Fatalf("cancelled workflow: %+v, %v", report, err)
	}
	for _, step := range report.Steps {
		if step.Status != "not_attempted" {
			t.Fatalf("workflow dispatched a step after cancellation: %+v", step)
		}
	}
}

func TestWorkflowRunContinueOnErrorRunsLaterSteps(t *testing.T) {
	report, _, err := runWorkflowRunTestCmd(t, workflowRunSpec{
		ContinueOnError: true,
		Steps: []workflowRunStepSpec{
			{Args: []string{"definitely-not-a-command"}},
			{Args: []string{"--help"}},
		},
	})
	if err == nil {
		t.Fatal("expected workflow error")
	}
	if report.OK {
		t.Fatalf("report.OK = true, want false: %+v", report)
	}
	if len(report.Steps) != 2 {
		t.Fatalf("steps = %d, want 2", len(report.Steps))
	}
	if report.Steps[0].OK || report.Steps[0].Status != "failed" {
		t.Fatalf("first step = %+v, want failed", report.Steps[0])
	}
	if !report.Steps[1].OK || report.Steps[1].Status != "ok" || report.Steps[1].Output == "" {
		t.Fatalf("second step = %+v, want executed ok", report.Steps[1])
	}
}

func TestWorkflowRunRejectsWorkflowStep(t *testing.T) {
	_, _, err := runWorkflowRunTestCmd(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"workflow", "run", "again.json"}},
	}})
	if err == nil {
		t.Fatal("expected workflow recursion rejection")
	}
	if !strings.Contains(err.Error(), "cannot invoke workflow commands") {
		t.Fatalf("error = %v, want workflow recursion rejection", err)
	}
}

// A command annotated read-only that declares its own --dry-run (and no
// mcp:writes-files) is annotation drift: the preview must not run it for real.
// The local --dry-run arm is the only thing that catches it.
func TestWorkflowRunStepWithOwnDryRunFlagIsNotReadOnly(t *testing.T) {
	root := &cobra.Command{Use: "zotio"}
	writer := &cobra.Command{Use: "child", Annotations: map[string]string{"mcp:read-only": "true"}}
	writer.Flags().Bool("dry-run", false, "")
	reader := &cobra.Command{Use: "plain", Annotations: map[string]string{"mcp:read-only": "true"}}
	root.AddCommand(writer, reader)

	if workflowRunStepIsReadOnlyWithRoot(root, []string{"child"}) {
		t.Fatal("a command declaring its own --dry-run was resolved as read-only; the preview would run it for real")
	}
	if !workflowRunStepIsReadOnlyWithRoot(root, []string{"plain"}) {
		t.Fatal("control: a read-only command without --dry-run must stay read-only")
	}
	got := workflowRunStepArgs(workflowRunModePreview, workflowRunStepIsReadOnlyWithRoot(root, []string{"child"}), []string{"child"})
	if want := []string{"child", "--dry-run"}; strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("preview args = %q, want %q", got, want)
	}
}

func TestWorkflowRunTransformsStepArgsByMode(t *testing.T) {
	readOnlyArgs := []string{"journal", "list"}
	mutatingArgs := []string{"journal", "undo", "RUN-ID"}
	if !workflowRunStepIsReadOnlyWithRoot(RootCmd(), readOnlyArgs) {
		t.Fatalf("read-only step %q was not resolved as read-only", readOnlyArgs)
	}
	if workflowRunStepIsReadOnlyWithRoot(RootCmd(), mutatingArgs) {
		t.Fatalf("mutating step %q was resolved as read-only", mutatingArgs)
	}
	for _, fileWriterArgs := range [][]string{
		{"export", "snapshot", "--output", "x.jsonl"},
		{"library", "wrapped", "--card", "c.svg"},
		{"collections", "export", "ABCD2345", "--output", "c.bib"},
	} {
		if workflowRunStepIsReadOnlyWithRoot(RootCmd(), fileWriterArgs) {
			t.Fatalf("file-writing step %q was resolved as read-only; the preview would write the file", fileWriterArgs)
		}
	}

	readOnlyValueFlagArgs := []string{"items", "list", "--limit", "5", "--format", "bibtex"}
	if !workflowRunStepIsReadOnlyWithRoot(RootCmd(), readOnlyValueFlagArgs) {
		t.Fatalf("read-only step with value flags %q was not resolved as read-only", readOnlyValueFlagArgs)
	}

	tests := []struct {
		name     string
		mode     string
		readOnly bool
		args     []string
		want     []string
	}{
		{
			name:     "preview mutating",
			mode:     workflowRunModePreview,
			readOnly: false,
			args:     mutatingArgs,
			want:     []string{"journal", "undo", "RUN-ID", "--dry-run"},
		},
		{
			name:     "preview read only",
			mode:     workflowRunModePreview,
			readOnly: true,
			args:     readOnlyArgs,
			want:     []string{"journal", "list"},
		},
		{
			name:     "apply mutating",
			mode:     workflowRunModeApply,
			readOnly: false,
			args:     mutatingArgs,
			want:     []string{"journal", "undo", "RUN-ID", "--yes"},
		},
		{
			name:     "apply read only",
			mode:     workflowRunModeApply,
			readOnly: true,
			args:     readOnlyArgs,
			want:     []string{"journal", "list", "--yes"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := workflowRunStepArgs(test.mode, test.readOnly, test.args)
			if strings.Join(got, "\x00") != strings.Join(test.want, "\x00") {
				t.Fatalf("workflowRunStepArgs(%q, %t, %q) = %q, want %q", test.mode, test.readOnly, test.args, got, test.want)
			}
		})
	}
}

func TestWorkflowRunRejectsWorkflowOwnedStepFlags(t *testing.T) {
	tests := []struct {
		name string
		arg  string
	}{
		{name: "yes", arg: "--yes"},
		{name: "yes assignment", arg: "--yes=true"},
		{name: "dry run", arg: "--dry-run"},
		{name: "dry run assignment", arg: "--dry-run=true"},
		{name: "resume", arg: "--resume"},
		{name: "resume assignment", arg: "--resume=true"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
				{Args: []string{"version", test.arg}},
			}})
			_, err := readWorkflowRunSpec(path)
			if err == nil {
				t.Fatalf("readWorkflowRunSpec(%q) succeeded, want workflow-owned flag rejection", test.arg)
			}
			if !strings.Contains(err.Error(), "workflow owns approval: pass --yes to zotio workflow run itself") {
				t.Fatalf("error = %v, want workflow approval ownership message", err)
			}
		})
	}
}

func TestWorkflowRunApplyReportHasRunID(t *testing.T) {
	report, stderr, err := runWorkflowRunApplyTestCmd(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})
	if err != nil {
		t.Fatalf("apply workflow: %v; stderr=%s", err, stderr)
	}
	if !report.OK || report.Mode != workflowRunModeApply || report.RunID == "" {
		t.Fatalf("apply report = %+v, want successful apply with run ID", report)
	}
}

func TestWorkflowRunApplyLeavesCheckpointAfterFailure(t *testing.T) {
	spec := workflowRunSpec{
		Vars: map[string]string{"CONFIG": "from-spec"},
		Steps: []workflowRunStepSpec{
			{Name: "source", Args: []string{"version", "--config=${vars.CONFIG}"}},
			{Args: []string{"definitely-not-a-command"}},
		},
	}
	path := writeWorkflowRunTestSpec(t, spec)
	report, stderr, err := runWorkflowRunTestCmdAtPathWithVars(t, path, true, false, []string{"CONFIG=override"})
	if err == nil {
		t.Fatal("apply workflow succeeded, want failure")
	}
	if report.RunID == "" {
		t.Fatalf("apply report has empty run ID: %+v; stderr=%s", report, stderr)
	}

	checkpoint, err := readWorkflowRunCheckpoint(workflowRunCheckpointPath(path))
	if err != nil {
		t.Fatalf("read workflow checkpoint: %v", err)
	}
	if checkpoint.RunID != report.RunID {
		t.Fatalf("checkpoint run ID = %q, want %q", checkpoint.RunID, report.RunID)
	}
	if checkpoint.SchemaVersion != workflowRunCheckpointSchemaVersion || checkpoint.SpecSHA256 == "" {
		t.Fatalf("checkpoint = %+v, want schema version and spec hash", checkpoint)
	}
	if checkpoint.Vars["CONFIG"] != "override" {
		t.Fatalf("checkpoint vars = %v, want resolved override", checkpoint.Vars)
	}
	if len(checkpoint.Completed) != 2 {
		t.Fatalf("checkpoint completed = %v, want completed source and failed step", checkpoint.Completed)
	}
	completed := checkpoint.Completed[0]
	if completed.Index != 1 || completed.Name != "source" || completed.Status != "ok" || completed.Output != report.Steps[0].Output {
		t.Fatalf("checkpoint completed step = %+v, want captured successful source step", completed)
	}
	failed := checkpoint.Completed[1]
	if failed.Index != 2 || failed.Status != "failed" {
		t.Fatalf("checkpoint second step = %+v, want failed step", failed)
	}
}

func TestWorkflowRunApplyRemovesCheckpointAfterSuccess(t *testing.T) {
	spec := workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
		{Args: []string{"--help"}},
	}}
	path := writeWorkflowRunTestSpec(t, spec)
	report, stderr, err := runWorkflowRunTestCmdAtPath(t, path, true, false)
	if err != nil {
		t.Fatalf("apply workflow: %v; stderr=%s", err, stderr)
	}
	if !report.OK || report.Mode != workflowRunModeApply || report.RunID == "" {
		t.Fatalf("apply report = %+v, want successful apply with run ID", report)
	}
	if _, err := os.Stat(workflowRunCheckpointPath(path)); !os.IsNotExist(err) {
		t.Fatalf("checkpoint stat error = %v, want no checkpoint", err)
	}
}

func TestRunWorkflowRunFilePreviewDoesNotCheckpoint(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})

	report, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{})
	if err != nil {
		t.Fatalf("preview workflow: %v", err)
	}
	if !report.OK || report.Mode != workflowRunModePreview || report.RunID != "" {
		t.Fatalf("preview report = %+v, want successful preview", report)
	}
	if _, err := os.Stat(workflowRunCheckpointPath(path)); !os.IsNotExist(err) {
		t.Fatalf("checkpoint stat error = %v, want no checkpoint", err)
	}
}

func TestRunWorkflowRunFileApplyFailureReturnsReportAndKeepsCheckpoint(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"definitely-not-a-command"}},
	}})

	report, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Yes: true})
	if err == nil {
		t.Fatal("apply workflow succeeded, want failure")
	}
	if report.OK || report.Mode != workflowRunModeApply || report.RunID == "" || len(report.Steps) != 1 || report.Steps[0].Status != "failed" {
		t.Fatalf("apply report = %+v, want failed apply report with run ID", report)
	}
	if _, err := os.Stat(workflowRunCheckpointPath(path)); err != nil {
		t.Fatalf("checkpoint stat error = %v, want checkpoint", err)
	}
}

// assertWorkflowRunResumeRequiresYes pins the one --resume usage contract both
// invocation harnesses must enforce: resuming in preview mode is a usage error
// naming --yes, whatever entry point the operator used.
func assertWorkflowRunResumeRequiresYes(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("preview resume succeeded, want usage error")
	}
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "requires --yes") {
		t.Fatalf("error = %v, want --resume usage error requiring --yes", err)
	}
}

func TestRunWorkflowRunFileResumeWithoutApprovalReturnsUsageError(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})

	_, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Resume: true})
	assertWorkflowRunResumeRequiresYes(t, err)
}

func TestWorkflowRunResumeRequiresApplyMode(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})
	_, _, err := runWorkflowRunTestCmdAtPath(t, path, false, true)
	assertWorkflowRunResumeRequiresYes(t, err)
}

func TestWorkflowRunResumeRequiresCheckpoint(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})
	_, _, err := runWorkflowRunTestCmdAtPath(t, path, true, true)
	if err == nil {
		t.Fatal("resume without checkpoint succeeded")
	}
	if !strings.Contains(err.Error(), "requires an existing checkpoint") {
		t.Fatalf("error = %v, want missing checkpoint error", err)
	}
}

func TestWorkflowRunResumeRejectsChangedSpec(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})
	checkpoint := workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion,
		RunID:         "workflow-run-id",
		SpecSHA256:    "changed",
	}
	if err := writeWorkflowRunCheckpoint(workflowRunCheckpointPath(path), checkpoint); err != nil {
		t.Fatalf("write workflow checkpoint: %v", err)
	}

	_, _, err := runWorkflowRunTestCmdAtPath(t, path, true, true)
	if err == nil {
		t.Fatal("resume with changed spec succeeded")
	}
	if !strings.Contains(err.Error(), "spec changed since the checkpoint") || !strings.Contains(err.Error(), "delete") {
		t.Fatalf("error = %v, want changed-spec recovery instruction", err)
	}
}

func TestWorkflowRunResumeSkipsCompletedStepsAndReusesRunID(t *testing.T) {
	spec := workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
		{Args: []string{"--help"}},
	}}
	path := writeWorkflowRunTestSpec(t, spec)
	_, rawSpec, err := readWorkflowRunSpecFile(path)
	if err != nil {
		t.Fatalf("read workflow spec: %v", err)
	}
	checkpoint := workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion,
		RunID:         "workflow-run-id",
		SpecSHA256:    workflowRunSpecSHA256(rawSpec),
		Completed: []workflowRunCheckpointStep{{
			Index:  1,
			Status: "ok",
			Output: "zotio test\n",
		}},
	}
	if err := writeWorkflowRunCheckpoint(workflowRunCheckpointPath(path), checkpoint); err != nil {
		t.Fatalf("write workflow checkpoint: %v", err)
	}

	report, stderr, err := runWorkflowRunTestCmdAtPath(t, path, true, true)
	if err != nil {
		t.Fatalf("resume workflow: %v; stderr=%s", err, stderr)
	}
	if !report.OK || report.Mode != workflowRunModeApply || report.RunID != checkpoint.RunID {
		t.Fatalf("resume report = %+v, want successful apply with reused run ID", report)
	}
	if len(report.Steps) != 2 {
		t.Fatalf("steps = %d, want 2", len(report.Steps))
	}
	if !report.Steps[0].OK || report.Steps[0].Status != "skipped" || report.Steps[0].Reason != "resume" {
		t.Fatalf("first step = %+v, want resume-skipped", report.Steps[0])
	}
	if !report.Steps[1].OK || report.Steps[1].Status != "ok" {
		t.Fatalf("second step = %+v, want executed ok", report.Steps[1])
	}
}

func TestWorkflowRunResumeRetriesFailedStep(t *testing.T) {
	spec := workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
		{Args: []string{"--help"}},
	}}
	path := writeWorkflowRunTestSpec(t, spec)
	_, rawSpec, err := readWorkflowRunSpecFile(path)
	if err != nil {
		t.Fatalf("read workflow spec: %v", err)
	}
	checkpoint := workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion,
		RunID:         "workflow-run-id",
		SpecSHA256:    workflowRunSpecSHA256(rawSpec),
		Completed: []workflowRunCheckpointStep{
			{Index: 1, Status: "ok", Output: "zotio test\n"},
			{Index: 2, Status: "failed"},
		},
	}
	if err := writeWorkflowRunCheckpoint(workflowRunCheckpointPath(path), checkpoint); err != nil {
		t.Fatalf("write workflow checkpoint: %v", err)
	}

	report, stderr, err := runWorkflowRunTestCmdAtPath(t, path, true, true)
	if err != nil {
		t.Fatalf("resume workflow: %v; stderr=%s", err, stderr)
	}
	if len(report.Steps) != 2 || report.Steps[0].Status != "skipped" || report.Steps[1].Status != "ok" {
		t.Fatalf("resume report = %+v, want completed first step skipped and failed step retried", report)
	}
}

func TestWorkflowRunApplyRefusesInterruptedRunWithoutResume(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})
	checkpoint := workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion,
		RunID:         "workflow-run-id",
		SpecSHA256:    "unchanged",
	}
	if err := writeWorkflowRunCheckpoint(workflowRunCheckpointPath(path), checkpoint); err != nil {
		t.Fatalf("write workflow checkpoint: %v", err)
	}

	_, _, err := runWorkflowRunTestCmdAtPath(t, path, true, false)
	if err == nil {
		t.Fatal("second apply succeeded while checkpoint exists")
	}
	if !strings.Contains(err.Error(), "interrupted workflow run exists") || !strings.Contains(err.Error(), "--resume") || !strings.Contains(err.Error(), workflowRunCheckpointPath(path)) {
		t.Fatalf("error = %v, want interrupted-run recovery instruction", err)
	}
}

func TestWorkflowRunSpecValidation(t *testing.T) {
	tests := []struct {
		name string
		spec workflowRunSpec
		want string
	}{
		{
			name: "bad variable name",
			spec: workflowRunSpec{
				Vars:  map[string]string{"bad.name": "value"},
				Steps: []workflowRunStepSpec{{Args: []string{"version"}}},
			},
			want: "invalid name",
		},
		{
			name: "duplicate step names",
			spec: workflowRunSpec{Steps: []workflowRunStepSpec{
				{Name: "source", Args: []string{"version"}},
				{Name: "source", Args: []string{"version"}},
			}},
			want: "duplicate name",
		},
		{
			name: "unknown stdin source",
			spec: workflowRunSpec{Steps: []workflowRunStepSpec{
				{Name: "consumer", Args: []string{"version"}, StdinFrom: "missing"},
			}},
			want: "workflow step 1 stdin_from",
		},
		{
			name: "forward stdin source",
			spec: workflowRunSpec{Steps: []workflowRunStepSpec{
				{Name: "consumer", Args: []string{"version"}, StdinFrom: "source"},
				{Name: "source", Args: []string{"version"}},
			}},
			want: "workflow step 1 stdin_from",
		},
		{
			name: "self stdin source",
			spec: workflowRunSpec{Steps: []workflowRunStepSpec{
				{Name: "source", Args: []string{"version"}, StdinFrom: "source"},
			}},
			want: "workflow step 1 stdin_from",
		},
		{
			name: "unknown when source",
			spec: workflowRunSpec{Steps: []workflowRunStepSpec{
				{Name: "consumer", Args: []string{"version"}, When: &workflowRunStepWhen{Step: "missing", Is: "ok"}},
			}},
			want: "workflow step 1 when.step",
		},
		{
			name: "forward when source",
			spec: workflowRunSpec{Steps: []workflowRunStepSpec{
				{Name: "consumer", Args: []string{"version"}, When: &workflowRunStepWhen{Step: "source", Is: "ok"}},
				{Name: "source", Args: []string{"version"}},
			}},
			want: "workflow step 1 when.step",
		},
		{
			name: "self when source",
			spec: workflowRunSpec{Steps: []workflowRunStepSpec{
				{Name: "source", Args: []string{"version"}, When: &workflowRunStepWhen{Step: "source", Is: "ok"}},
			}},
			want: "workflow step 1 when.step",
		},
		{
			name: "invalid when status",
			spec: workflowRunSpec{Steps: []workflowRunStepSpec{
				{Name: "source", Args: []string{"version"}},
				{Args: []string{"version"}, When: &workflowRunStepWhen{Step: "source", Is: "unknown"}},
			}},
			want: "when.is",
		},
		{
			name: "malformed placeholder",
			spec: workflowRunSpec{
				Vars:  map[string]string{"NAME": "value"},
				Steps: []workflowRunStepSpec{{Args: []string{"version", "${vars.NAME"}}},
			},
			want: "invalid placeholder",
		},
		{
			name: "unknown variable placeholder",
			spec: workflowRunSpec{Steps: []workflowRunStepSpec{
				{Args: []string{"version", "${vars.MISSING}"}},
			}},
			want: "invalid placeholder",
		},
		{
			name: "unknown step placeholder",
			spec: workflowRunSpec{Steps: []workflowRunStepSpec{
				{Args: []string{"version", "${steps.missing.output}"}},
			}},
			want: "invalid placeholder",
		},
		{
			name: "forward step placeholder",
			spec: workflowRunSpec{Steps: []workflowRunStepSpec{
				{Name: "consumer", Args: []string{"version", "${steps.source.output}"}},
				{Name: "source", Args: []string{"version"}},
			}},
			want: "invalid placeholder",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writeWorkflowRunTestSpec(t, test.spec)
			_, err := readWorkflowRunSpec(path)
			if err == nil {
				t.Fatalf("readWorkflowRunSpec succeeded, want %s rejection", test.name)
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestWorkflowRunSubstitutesVarsAndOverrides(t *testing.T) {
	spec := workflowRunSpec{
		Vars: map[string]string{"CONFIG": "from-spec"},
		Steps: []workflowRunStepSpec{
			{Args: []string{"version", "--config=${vars.CONFIG}"}},
		},
	}
	tests := []struct {
		name      string
		overrides []string
		want      string
	}{
		{name: "spec value", want: "from-spec"},
		{name: "override", overrides: []string{"CONFIG=from-flag"}, want: "from-flag"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writeWorkflowRunTestSpec(t, spec)
			report, stderr, err := runWorkflowRunTestCmdAtPathWithVars(t, path, false, false, test.overrides)
			if err != nil {
				t.Fatalf("workflow run: %v; stderr=%s", err, stderr)
			}
			if len(report.Steps) != 1 || report.Steps[0].Status != "ok" {
				t.Fatalf("report = %+v, want successful step", report)
			}
			if got, want := report.Steps[0].Args, []string{"version", "--config=" + test.want}; strings.Join(got, "\x00") != strings.Join(want, "\x00") {
				t.Fatalf("executed args = %q, want %q", got, want)
			}
		})
	}
}

func TestWorkflowRunRejectsInvalidVarOverrides(t *testing.T) {
	spec := workflowRunSpec{
		Vars:  map[string]string{"CONFIG": "from-spec"},
		Steps: []workflowRunStepSpec{{Args: []string{"version"}}},
	}
	tests := []struct {
		name      string
		overrides []string
		want      string
	}{
		{name: "undeclared", overrides: []string{"MISSING=value"}, want: "not declared"},
		{name: "missing equals", overrides: []string{"CONFIG"}, want: "must be NAME=value"},
		{name: "empty name", overrides: []string{"=value"}, want: "must be NAME=value"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writeWorkflowRunTestSpec(t, spec)
			_, _, err := runWorkflowRunTestCmdAtPathWithVars(t, path, false, false, test.overrides)
			if err == nil {
				t.Fatal("workflow run succeeded, want usage error")
			}
			if ExitCode(err) != 2 || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want usage error containing %q", err, test.want)
			}
		})
	}
}

func TestWorkflowRunSubstitutesEarlierStepOutput(t *testing.T) {
	report, stderr, err := runWorkflowRunTestCmd(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Name: "source", Args: []string{"version"}},
		{Name: "consumer", Args: []string{"version", "--config=${steps.source.output}"}},
	}})
	if err != nil {
		t.Fatalf("workflow run: %v; stderr=%s", err, stderr)
	}
	if len(report.Steps) != 2 || report.Steps[0].Status != "ok" || report.Steps[1].Status != "ok" {
		t.Fatalf("report = %+v, want two successful steps", report)
	}
	if got, want := report.Steps[1].Args, []string{"version", "--config=" + strings.TrimSpace(report.Steps[0].Output)}; strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("consumer args = %q, want trimmed source output %q", got, want)
	}
}

func TestExecuteWorkflowRunStepPassesStdin(t *testing.T) {
	root := &cobra.Command{
		Use: "stdin",
		RunE: func(cmd *cobra.Command, _ []string) error {
			data, err := io.ReadAll(cmd.InOrStdin())
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(data)
			return err
		},
	}
	sourceOutput := " raw output\n"
	stdin, err := workflowRunAvailableStepOutput("source", map[string]workflowRunStepResult{
		"source": {Status: "ok", Output: sourceOutput},
	})
	if err != nil {
		t.Fatalf("resolve workflow stdin: %v", err)
	}
	output, _, err := executeWorkflowRunStepWithRoot(context.Background(), root, nil, &stdin)
	if err != nil {
		t.Fatalf("execute workflow step: %v", err)
	}
	if output != sourceOutput {
		t.Fatalf("workflow stdin output = %q, want raw source output", output)
	}
}

func TestWorkflowRunWhenConditions(t *testing.T) {
	t.Run("true runs", func(t *testing.T) {
		report, stderr, err := runWorkflowRunTestCmd(t, workflowRunSpec{Steps: []workflowRunStepSpec{
			{Name: "source", Args: []string{"version"}},
			{Name: "conditional", Args: []string{"version"}, When: &workflowRunStepWhen{Step: "source", Is: "ok"}},
		}})
		if err != nil {
			t.Fatalf("workflow run: %v; stderr=%s", err, stderr)
		}
		if report.Steps[1].Status != "ok" || !report.Steps[1].OK {
			t.Fatalf("conditional step = %+v, want executed ok", report.Steps[1])
		}
	})

	t.Run("false skips", func(t *testing.T) {
		report, _, err := runWorkflowRunTestCmd(t, workflowRunSpec{
			ContinueOnError: true,
			Steps: []workflowRunStepSpec{
				{Name: "source", Args: []string{"definitely-not-a-command"}},
				{Name: "conditional", Args: []string{"version"}, When: &workflowRunStepWhen{Step: "source", Is: "ok"}},
			},
		})
		if err == nil {
			t.Fatal("workflow run succeeded, want source failure")
		}
		if report.Steps[1].Status != "skipped" || !report.Steps[1].OK || report.Steps[1].Reason != "when: source is failed, want ok" {
			t.Fatalf("conditional step = %+v, want condition skip", report.Steps[1])
		}
	})

	t.Run("fail fast does not resurrect", func(t *testing.T) {
		report, _, err := runWorkflowRunTestCmd(t, workflowRunSpec{Steps: []workflowRunStepSpec{
			{Name: "source", Args: []string{"definitely-not-a-command"}},
			{Name: "conditional", Args: []string{"version"}, When: &workflowRunStepWhen{Step: "source", Is: "failed"}},
		}})
		if err == nil {
			t.Fatal("workflow run succeeded, want source failure")
		}
		if report.Steps[1].Status != "not_attempted" || report.Steps[1].OK {
			t.Fatalf("conditional step = %+v, want not attempted after fail-fast", report.Steps[1])
		}
	})
}

func TestWorkflowRunResumeRejectsChangedVariables(t *testing.T) {
	spec := workflowRunSpec{
		Vars:  map[string]string{"CONFIG": "from-spec"},
		Steps: []workflowRunStepSpec{{Args: []string{"version", "--config=${vars.CONFIG}"}}},
	}
	path := writeWorkflowRunTestSpec(t, spec)
	_, rawSpec, err := readWorkflowRunSpecFile(path)
	if err != nil {
		t.Fatalf("read workflow spec: %v", err)
	}
	checkpoint := workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion,
		RunID:         "workflow-run-id",
		SpecSHA256:    workflowRunSpecSHA256(rawSpec),
		Vars:          map[string]string{"CONFIG": "from-spec"},
	}
	if err := writeWorkflowRunCheckpoint(workflowRunCheckpointPath(path), checkpoint); err != nil {
		t.Fatalf("write workflow checkpoint: %v", err)
	}

	_, _, err = runWorkflowRunTestCmdAtPathWithVars(t, path, true, true, []string{"CONFIG=override"})
	if err == nil {
		t.Fatal("resume with changed variables succeeded")
	}
	if !strings.Contains(err.Error(), "approved with different variables") || !strings.Contains(err.Error(), "delete") {
		t.Fatalf("error = %v, want changed-variable recovery instruction", err)
	}
}

func TestWorkflowRunResumeRejectsV1Checkpoint(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})
	_, rawSpec, err := readWorkflowRunSpecFile(path)
	if err != nil {
		t.Fatalf("read workflow spec: %v", err)
	}
	v1 := []byte(`{"schema_version":1,"run_id":"workflow-run-id","spec_sha256":"` + workflowRunSpecSHA256(rawSpec) + `","completed":[1]}`)
	if err := os.WriteFile(workflowRunCheckpointPath(path), v1, 0o600); err != nil {
		t.Fatalf("write v1 workflow checkpoint: %v", err)
	}

	_, _, err = runWorkflowRunTestCmdAtPath(t, path, true, true)
	if err == nil {
		t.Fatal("resume with v1 checkpoint succeeded")
	}
	if !strings.Contains(err.Error(), "unsupported schema version 1") || !strings.Contains(err.Error(), "reconcile completed writes before deleting the checkpoint") {
		t.Fatalf("error = %v, want v1 refusal and recovery guidance", err)
	}
}

func TestWorkflowRunResumeHydratesCompletedOutput(t *testing.T) {
	spec := workflowRunSpec{Steps: []workflowRunStepSpec{
		{Name: "source", Args: []string{"version"}},
		{Name: "consumer", Args: []string{"version", "--config=${steps.source.output}"}},
	}}
	path := writeWorkflowRunTestSpec(t, spec)
	_, rawSpec, err := readWorkflowRunSpecFile(path)
	if err != nil {
		t.Fatalf("read workflow spec: %v", err)
	}
	checkpoint := workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion,
		RunID:         "workflow-run-id",
		SpecSHA256:    workflowRunSpecSHA256(rawSpec),
		Completed: []workflowRunCheckpointStep{{
			Index:  1,
			Name:   "source",
			Status: "ok",
			Output: "  resumed output \n",
		}},
	}
	if err := writeWorkflowRunCheckpoint(workflowRunCheckpointPath(path), checkpoint); err != nil {
		t.Fatalf("write workflow checkpoint: %v", err)
	}

	report, stderr, err := runWorkflowRunTestCmdAtPath(t, path, true, true)
	if err != nil {
		t.Fatalf("resume workflow: %v; stderr=%s", err, stderr)
	}
	if report.Steps[0].Reason != "resume" || report.Steps[1].Status != "ok" {
		t.Fatalf("resume report = %+v, want resumed source and executed consumer", report)
	}
	if got, want := report.Steps[1].Args, []string{"version", "--config=resumed output"}; strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("consumer args = %q, want hydrated output %q", got, want)
	}
}

func TestWorkflowRunConditionSkipIsCheckpointedBesideFailedStep(t *testing.T) {
	spec := workflowRunSpec{
		ContinueOnError: true,
		Steps: []workflowRunStepSpec{
			{Name: "source", Args: []string{"definitely-not-a-command"}},
			{Name: "conditional", Args: []string{"version"}, When: &workflowRunStepWhen{Step: "source", Is: "ok"}},
		},
	}
	path := writeWorkflowRunTestSpec(t, spec)
	report, _, err := runWorkflowRunTestCmdAtPath(t, path, true, false)
	if err == nil {
		t.Fatal("apply workflow succeeded, want source failure")
	}
	if report.Steps[1].Status != "skipped" || report.Steps[1].Reason != "when: source is failed, want ok" {
		t.Fatalf("conditional report = %+v, want condition skip", report.Steps[1])
	}
	checkpoint, err := readWorkflowRunCheckpoint(workflowRunCheckpointPath(path))
	if err != nil {
		t.Fatalf("read workflow checkpoint: %v", err)
	}
	if len(checkpoint.Completed) != 2 ||
		checkpoint.Completed[0].Index != 1 || checkpoint.Completed[0].Status != "failed" ||
		checkpoint.Completed[1].Index != 2 || checkpoint.Completed[1].Status != "skipped" {
		t.Fatalf("checkpoint completed = %+v, want failed source and condition-skipped step", checkpoint.Completed)
	}
}

func TestRenderWorkflowRunReportPrintsModeAndRunID(t *testing.T) {
	cmd := RootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	report := workflowRunReport{
		Mode:  workflowRunModeApply,
		RunID: "workflow-run-id",
		Steps: []workflowRunStepReport{{
			Index:  1,
			Args:   []string{"version"},
			OK:     true,
			Status: "skipped",
		}},
	}
	if err := renderWorkflowRunReport(cmd, &rootFlags{}, report); err != nil {
		t.Fatalf("render workflow report: %v", err)
	}
	want := "mode\tapply\trun_id\tworkflow-run-id\n1\tversion\tskipped\n"
	if out.String() != want {
		t.Fatalf("rendered workflow report = %q, want %q", out.String(), want)
	}
}

func TestExecuteWorkflowRunStepDoesNotRaceWithConcurrentStdoutWriter(t *testing.T) {
	started := make(chan struct{})
	stop := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)
		close(started)
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = os.Stdout.Write(nil)
			}
		}
	}()
	<-started
	defer func() {
		close(stop)
		<-done
	}()

	for range 25 {
		output, _, err := executeWorkflowRunStepWithRoot(context.Background(), RootCmd(), []string{"--help"}, nil)
		if err != nil {
			t.Fatalf("executeWorkflowRunStep --help: %v", err)
		}
		if !strings.Contains(output, "Zotero automation CLI") {
			t.Fatalf("workflow step output = %q, want root help in Cobra buffer", output)
		}
	}
}

// A workflow step's args are Cobra args, so a step may carry the global
// --deliver. The step runner therefore has to own the spool the way the CLI
// entrypoint does: deliver the captured output, keep the step's own output for
// ${steps.<name>.output}, and leave no temp file behind in a runner that
// executes many steps in one process.
func TestExecuteWorkflowRunStepDeliversAndRemovesDeliverSpool(t *testing.T) {
	target := filepath.Join(t.TempDir(), "step.json")

	output, stderr, err := executeWorkflowRunStepWithRoot(context.Background(), RootCmd(),
		[]string{"which", "citation", "--deliver", "file:" + target}, nil)
	if err != nil {
		t.Fatalf("executeWorkflowRunStep --deliver: %v; stderr=%s", err, stderr)
	}

	delivered, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("deliver sink: %v", err)
	}
	if len(delivered) == 0 {
		t.Fatal("deliver sink is empty: the step's output never reached it")
	}
	if output != string(delivered) {
		t.Fatalf("step output = %q, delivered = %q; want identical", output, delivered)
	}
	assertNoDeliverTemp(t, target)
}

func TestExecuteWorkflowRunStepRemovesDeliverSpoolWhenStepFails(t *testing.T) {
	target := filepath.Join(t.TempDir(), "step.json")

	if _, _, err := executeWorkflowRunStepWithRoot(context.Background(), RootCmd(),
		[]string{"which", "citation", "--deliver", "file:" + target, "--data-source", "bogus"}, nil); err == nil {
		t.Fatal("failing step returned no error; --data-source bogus must fail after the spool is opened")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("target exists after a failed step: %v", err)
	}
	assertNoDeliverTemp(t, target)
}

func TestWorkflowRunDryRunWinsOverYes(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})

	report, stderr, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, DryRun: true})
	if err != nil {
		t.Fatalf("workflow --yes --dry-run: %v; stderr=%s", err, stderr)
	}
	if !report.OK || report.Mode != workflowRunModePreview || report.RunID != "" {
		t.Fatalf("report = %+v, want successful preview without run ID", report)
	}
	if _, err := os.Stat(workflowRunCheckpointPath(path)); !os.IsNotExist(err) {
		t.Fatalf("checkpoint stat error = %v, want no checkpoint for dry-run", err)
	}
}

func TestWorkflowRunRejectsFlagsResolvedFromSubstitution(t *testing.T) {
	tests := []struct {
		name string
		spec workflowRunSpec
		want string
	}{
		{
			name: "flag",
			spec: workflowRunSpec{
				Vars:  map[string]string{"VALUE": "--yes"},
				Steps: []workflowRunStepSpec{{Args: []string{"version", "${vars.VALUE}"}}},
			},
			want: "--yes",
		},
		{
			name: "nested workflow",
			spec: workflowRunSpec{
				Vars:  map[string]string{"COMMAND": "workflow"},
				Steps: []workflowRunStepSpec{{Args: []string{"${vars.COMMAND}", "run", "nested.json"}}},
			},
			want: "workflow",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writeWorkflowRunTestSpec(t, test.spec)
			report, _, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{})
			if err == nil {
				t.Fatal("workflow run succeeded, want resolved argument rejection")
			}
			if len(report.Steps) != 1 || report.Steps[0].Status != "failed" {
				t.Fatalf("report = %+v, want one failed step", report)
			}
			if !strings.Contains(report.Steps[0].Error, "workflow step 1") || !strings.Contains(report.Steps[0].Error, test.want) {
				t.Fatalf("step error = %q, want step and offending token %q", report.Steps[0].Error, test.want)
			}
		})
	}
}

func TestWorkflowRunDataflowUsesFullStdoutWithoutStderr(t *testing.T) {
	payload := strings.Repeat("x", workflowRunOutputLimit+1)
	newRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "test"}
		root.PersistentFlags().Bool("yes", false, "accept")
		root.AddCommand(
			&cobra.Command{
				Use:         "producer",
				Annotations: map[string]string{"mcp:read-only": "true"},
				RunE: func(cmd *cobra.Command, _ []string) error {
					if _, err := cmd.OutOrStdout().Write([]byte(payload)); err != nil {
						return err
					}
					_, err := cmd.ErrOrStderr().Write([]byte("producer diagnostic"))
					return err
				},
			},
			&cobra.Command{
				Use:         "consumer <output>",
				Args:        cobra.ExactArgs(1),
				Annotations: map[string]string{"mcp:read-only": "true"},
				RunE: func(cmd *cobra.Command, args []string) error {
					if args[0] != payload {
						t.Errorf("consumer argument length = %d, want full producer output length %d", len(args[0]), len(payload))
					}
					stdin, err := io.ReadAll(cmd.InOrStdin())
					if err != nil {
						return err
					}
					if string(stdin) != payload {
						t.Errorf("consumer stdin length = %d, want stdout-only producer output length %d", len(stdin), len(payload))
					}
					_, err = cmd.OutOrStdout().Write([]byte("consumed"))
					return err
				},
			},
		)
		return root
	}
	checkpoint := workflowRunCheckpoint{}
	execution := workflowRunExecution{
		Mode:           workflowRunModeApply,
		Checkpoint:     &checkpoint,
		CheckpointPath: filepath.Join(t.TempDir(), "workflow.checkpoint.json"),
	}
	report, err := executeWorkflowRunSpecWithRootFactory(context.Background(), workflowRunSpec{Steps: []workflowRunStepSpec{
		{Name: "source", Args: []string{"producer"}},
		{Name: "consumer", Args: []string{"consumer", "${steps.source.output}"}, StdinFrom: "source"},
	}}, execution, newRoot)
	if err != nil {
		t.Fatalf("execute workflow dataflow: %v", err)
	}
	if !report.OK || len(report.Steps) != 2 {
		t.Fatalf("report = %+v, want two successful steps", report)
	}
	if len(report.Steps[0].Output) != workflowRunOutputLimit || !strings.Contains(report.Steps[0].Output, "[workflow output truncated]") {
		t.Fatalf("rendered source output length = %d, want capped output", len(report.Steps[0].Output))
	}
	if len(checkpoint.Completed) != 2 || checkpoint.Completed[0].Output != payload {
		t.Fatalf("checkpoint source output length = %d, want full output length %d", len(checkpoint.Completed[0].Output), len(payload))
	}
}

func TestWorkflowRunResumeRefusesInProgressStep(t *testing.T) {
	spec := workflowRunSpec{Steps: []workflowRunStepSpec{
		{Name: "mutate", Args: []string{"version"}},
	}}
	path := writeWorkflowRunTestSpec(t, spec)
	_, rawSpec, err := readWorkflowRunSpecFile(path)
	if err != nil {
		t.Fatalf("read workflow spec: %v", err)
	}
	checkpoint := workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion,
		RunID:         "workflow-run-id",
		SpecSHA256:    workflowRunSpecSHA256(rawSpec),
		Completed: []workflowRunCheckpointStep{{
			Index:  1,
			Name:   "mutate",
			Status: "in_progress",
		}},
	}
	if err := writeWorkflowRunCheckpoint(workflowRunCheckpointPath(path), checkpoint); err != nil {
		t.Fatalf("write workflow checkpoint: %v", err)
	}

	_, err = runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Yes: true, Resume: true})
	if err == nil {
		t.Fatal("resume succeeded with an in-progress step")
	}
	if !strings.Contains(err.Error(), "step 1") || !strings.Contains(err.Error(), "inspect or reconcile") || !strings.Contains(err.Error(), "delete") {
		t.Fatalf("resume error = %v, want reconciliation and restart guidance", err)
	}
}

func TestWorkflowRunResumeKeepsConditionallySkippedOutputUnavailable(t *testing.T) {
	spec := workflowRunSpec{Steps: []workflowRunStepSpec{
		{Name: "source", Args: []string{"version"}},
		{Name: "conditional", Args: []string{"version"}, When: &workflowRunStepWhen{Step: "source", Is: "failed"}},
		{Name: "consumer", Args: []string{"version", "--config=${steps.conditional.output}"}},
	}}
	path := writeWorkflowRunTestSpec(t, spec)
	_, rawSpec, err := readWorkflowRunSpecFile(path)
	if err != nil {
		t.Fatalf("read workflow spec: %v", err)
	}
	checkpoint := workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion,
		RunID:         "workflow-run-id",
		SpecSHA256:    workflowRunSpecSHA256(rawSpec),
		Completed: []workflowRunCheckpointStep{
			{Index: 1, Name: "source", Status: "ok", Output: "source output"},
			{Index: 2, Name: "conditional", Status: "skipped"},
		},
	}
	if err := writeWorkflowRunCheckpoint(workflowRunCheckpointPath(path), checkpoint); err != nil {
		t.Fatalf("write workflow checkpoint: %v", err)
	}

	report, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Yes: true, Resume: true})
	if err == nil {
		t.Fatal("resume succeeded with unavailable conditional output")
	}
	if len(report.Steps) != 3 || report.Steps[2].Status != "failed" || !strings.Contains(report.Steps[2].Error, `unavailable (status "skipped")`) {
		t.Fatalf("report = %+v, want consumer failure for skipped output", report)
	}
}

func TestExecuteWorkflowRunSpecWithRunIDRestoresOuterRunID(t *testing.T) {
	previousRunID := activeWorkflowRunID
	activeWorkflowRunID = "outer-run-id"
	t.Cleanup(func() {
		activeWorkflowRunID = previousRunID
	})

	_, err := executeWorkflowRunSpecWithRunID(context.Background(), workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}}, workflowRunExecution{Mode: workflowRunModePreview, RunID: "inner-run-id"})
	if err != nil {
		t.Fatalf("execute nested workflow: %v", err)
	}
	if activeWorkflowRunID != "outer-run-id" {
		t.Fatalf("active workflow run ID = %q, want outer run ID restored", activeWorkflowRunID)
	}
}

func TestWorkflowRunPropagatesAgentAndNoInputToSteps(t *testing.T) {
	newRoot := func() *cobra.Command {
		var agent bool
		var noInput bool
		root := &cobra.Command{Use: "test"}
		root.PersistentFlags().BoolVar(&agent, "agent", false, "agent")
		root.PersistentFlags().BoolVar(&noInput, "no-input", false, "no input")
		root.AddCommand(&cobra.Command{
			Use:         "step",
			Annotations: map[string]string{"mcp:read-only": "true"},
			RunE: func(_ *cobra.Command, _ []string) error {
				if !agent || !noInput {
					t.Errorf("step flags agent=%t noInput=%t, want both true", agent, noInput)
				}
				return nil
			},
		})
		return root
	}
	report, err := executeWorkflowRunSpecWithRootFactory(context.Background(), workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"step"}},
	}}, workflowRunExecution{
		Mode:    workflowRunModePreview,
		Agent:   true,
		NoInput: true,
	}, newRoot)
	if err != nil {
		t.Fatalf("execute agent workflow: %v", err)
	}
	if !report.OK || report.Steps[0].Status != "ok" {
		t.Fatalf("report = %+v, want successful propagated step", report)
	}
}

func TestInstallRuntimeHooksInstallsProductionHooks(t *testing.T) {
	previousRecorder := mutationJournalRecorder
	previousMirror := mirrorWriteThrough
	t.Cleanup(func() {
		mutationJournalRecorder = previousRecorder
		mirrorWriteThrough = previousMirror
	})
	previousOutcome := mutationOutcomeRecorder
	previousDelete := mirrorPermanentDelete
	t.Cleanup(func() {
		mutationOutcomeRecorder = previousOutcome
		mirrorPermanentDelete = previousDelete
	})
	mutationJournalRecorder = nil
	mirrorWriteThrough = nil
	mutationOutcomeRecorder = nil
	mirrorPermanentDelete = nil

	InstallRuntimeHooks()
	InstallRuntimeHooks()

	if mutationJournalRecorder == nil || mirrorWriteThrough == nil || mutationOutcomeRecorder == nil || mirrorPermanentDelete == nil {
		t.Fatal("runtime hooks were not installed")
	}
}

func TestExecuteWorkflowRunStepWithRootRestoresGlobalsAfterPanic(t *testing.T) {
	previousNoColor := noColor
	previousHumanFriendly := humanFriendly
	previousGroupID := activeGroupIDLocked()
	t.Cleanup(func() {
		noColor = previousNoColor
		humanFriendly = previousHumanFriendly
		setActiveGroupID(previousGroupID)
	})

	noColor = false
	humanFriendly = true
	setActiveGroupID("outer-group")
	root := &cobra.Command{
		Use: "panic",
		RunE: func(_ *cobra.Command, _ []string) error {
			noColor = true
			humanFriendly = false
			setActiveGroupID("inner-group")
			panic("workflow panic")
		},
	}

	panicValue := func() (recovered any) {
		defer func() {
			recovered = recover()
		}()
		_, _, _ = executeWorkflowRunStepWithRoot(context.Background(), root, nil, nil)
		return nil
	}()
	if panicValue != "workflow panic" {
		t.Fatalf("panic value = %v, want workflow panic", panicValue)
	}
	if noColor != false || humanFriendly != true || activeGroupIDLocked() != "outer-group" {
		t.Fatalf("CLI globals = noColor=%t humanFriendly=%t activeGroupID=%q, want false true outer-group", noColor, humanFriendly, activeGroupIDLocked())
	}
}

// Step output cannot be silently capped: it feeds ${steps.<name>.output},
// StdinFrom, and the resume checkpoint, so trimming it would hand the next step
// truncated JSON. What it can do is refuse to grow without bound. Past the
// ceiling the run was heading for an OOM, and a named error beats being killed
// by the allocator -- including when the command ignores its own write errors.
func TestWorkflowStepFailsInsteadOfGrowingPastTheOutputCeiling(t *testing.T) {
	oldCeiling := workflowRunStepOutputCeiling
	workflowRunStepOutputCeiling = 4096
	t.Cleanup(func() { workflowRunStepOutputCeiling = oldCeiling })

	root := &cobra.Command{Use: "test"}
	root.AddCommand(&cobra.Command{
		Use: "flood",
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Ignore write errors, the way a command that fires and forgets
			// its output would.
			for range 8 {
				_, _ = cmd.OutOrStdout().Write([]byte(strings.Repeat("x", 1024)))
			}
			return nil
		},
	})

	out, _, err := executeWorkflowRunStepWithRoot(context.Background(), root, []string{"flood"}, nil)
	if err == nil {
		t.Fatal("step succeeded with output past the ceiling")
	}
	if !strings.Contains(err.Error(), "narrow the step") {
		t.Errorf("err = %v, want an actionable ceiling error", err)
	}
	if len(out) > workflowRunStepOutputCeiling {
		t.Errorf("retained %d bytes, past the %d ceiling", len(out), workflowRunStepOutputCeiling)
	}
}

func TestWorkflowRunOverflowDiscardsOutputBeforeCheckpoint(t *testing.T) {
	oldCeiling := workflowRunStepOutputCeiling
	workflowRunStepOutputCeiling = 4 << 20
	t.Cleanup(func() { workflowRunStepOutputCeiling = oldCeiling })

	chunk := []byte(strings.Repeat("x", 1024))
	newRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "test"}
		root.PersistentFlags().Bool("yes", false, "accept")
		root.AddCommand(&cobra.Command{
			Use:         "flood",
			Annotations: map[string]string{"mcp:read-only": "true"},
			RunE: func(cmd *cobra.Command, _ []string) error {
				// Ignore write errors to keep writing past the tripwire.
				for range 8 * 1024 {
					_, _ = cmd.OutOrStdout().Write(chunk)
				}
				return nil
			},
		})
		return root
	}

	output, _, err := executeWorkflowRunStepWithRoot(context.Background(), newRoot(), []string{"flood"}, nil)
	if err == nil {
		t.Fatal("overflowing step succeeded")
	}
	if output != "" {
		t.Fatalf("overflowing step returned %d bytes, want no retained prefix", len(output))
	}

	checkpoint := workflowRunCheckpoint{}
	report, err := executeWorkflowRunSpecWithRootFactory(context.Background(), workflowRunSpec{
		Steps: []workflowRunStepSpec{{Name: "flood", Args: []string{"flood"}}},
	}, workflowRunExecution{
		Mode:           workflowRunModeApply,
		Checkpoint:     &checkpoint,
		CheckpointPath: filepath.Join(t.TempDir(), "workflow.checkpoint.json"),
	}, newRoot)
	if err != nil {
		t.Fatalf("execute overflowing workflow: %v", err)
	}
	if report.OK || len(report.Steps) != 1 || report.Steps[0].Status != "failed" {
		t.Fatalf("report = %+v, want one failed overflowing step", report)
	}
	if len(checkpoint.Completed) != 1 || checkpoint.Completed[0].Output != "" {
		t.Fatalf("checkpoint = %+v, want failed step without retained output", checkpoint)
	}
}

// The ceiling must sit far above the report's display cap, or ordinary steps
// would start failing: workflowRunOutputLimit trims what is rendered, not what
// is piped.
func TestWorkflowOutputCeilingIsWellAboveTheDisplayCap(t *testing.T) {
	if workflowRunStepOutputCeiling <= workflowRunOutputLimit*100 {
		t.Errorf("ceiling %d is too close to the %d display cap", workflowRunStepOutputCeiling, workflowRunOutputLimit)
	}
}

// A step's args are Cobra args, so a step may carry --deliver, and the step
// output ceiling then sits in front of the spool as one io.Writer. The ceiling
// bounds what the runner retains and pipes onward -- it is not a cap on the
// file the user asked for. Ordered as io.MultiWriter(capture, spool), the
// capture's ceiling error stops the fan-out before the spool ever sees the
// offending chunk or any later one, so the sink got a truncated prefix, or no
// file at all when the very first write was already over the cap, with the
// delivery still reported as successful.
func TestWorkflowStepPastTheCeilingStillDeliversEverythingItWrote(t *testing.T) {
	// Not parallel: RootCmd() binds package-level globals, and the ceiling is
	// package state.
	oldCeiling := workflowRunStepOutputCeiling
	workflowRunStepOutputCeiling = 4096
	t.Cleanup(func() { workflowRunStepOutputCeiling = oldCeiling })

	cases := []struct {
		name   string
		chunk  int
		writes int
	}{
		// Crosses the ceiling mid-stream: the wrong order truncates.
		{name: "crosses mid stream", chunk: 1024, writes: 8},
		// Over the cap on the first write: the wrong order delivers nothing at
		// all, because an empty spool is not delivered.
		{name: "first write over the cap", chunk: 8192, writes: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "step.out")
			var lastWriteErr error
			root := RootCmd()
			root.AddCommand(&cobra.Command{
				Use: "flood-probe",
				RunE: func(cmd *cobra.Command, _ []string) error {
					// Keep writing past the tripwire, the way a command that
					// fires and forgets its output does, but record the last
					// write error: the ceiling has to stay loud for the
					// command too, so feeding the spool cannot be bought by
					// swallowing the capture's failure.
					for range tc.writes {
						_, lastWriteErr = cmd.OutOrStdout().Write([]byte(strings.Repeat("x", tc.chunk)))
					}
					return nil
				},
			})

			output, stderr, err := executeWorkflowRunStepWithRoot(context.Background(), root,
				[]string{"flood-probe", "--deliver", "file:" + target}, nil)
			if err == nil {
				t.Fatal("step past the output ceiling succeeded")
			}
			if !strings.Contains(err.Error(), "narrow the step") {
				t.Fatalf("err = %v (stderr %q), want the ceiling error", err, stderr)
			}
			if lastWriteErr == nil || !strings.Contains(lastWriteErr.Error(), "narrow the step") {
				t.Fatalf("write past the ceiling returned %v, want the ceiling error reported to the command", lastWriteErr)
			}
			if output != "" {
				t.Fatalf("step retained %d bytes, want none past the ceiling", len(output))
			}

			delivered, readErr := os.ReadFile(target)
			if readErr != nil {
				t.Fatalf("deliver sink: %v", readErr)
			}
			want := strings.Repeat("x", tc.chunk*tc.writes)
			if string(delivered) != want {
				t.Fatalf("delivered %d bytes, want the full %d the step wrote: the ceiling caps "+
					"what the runner pipes onward, not the sink the user named", len(delivered), len(want))
			}
			assertNoDeliverTemp(t, target)
		})
	}
}

// The Example spec of `workflow run` is what readers copy. Its enrichment step
// must select at least one category, or saving and running it fails with a
// usage error in preview and apply alike; its stdin_select must be a selector
// the runner accepts.
func TestWorkflowRunExampleSpecIsRunnable(t *testing.T) {
	var specJSON string
	for _, line := range strings.Split(newWorkflowRunCmd(&rootFlags{}).Example, "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "{") {
			specJSON = line
		}
	}
	if specJSON == "" {
		t.Fatal("workflow run has no JSON spec in its Example")
	}
	path := filepath.Join(t.TempDir(), "workflow.json")
	if err := os.WriteFile(path, []byte(specJSON), 0o600); err != nil {
		t.Fatalf("write example spec: %v", err)
	}
	spec, _, err := readWorkflowRunSpecFile(path)
	if err != nil {
		t.Fatalf("the Example spec does not load: %v", err)
	}
	categories := []string{"validate", "missing-doi", "missing-abstract", "missing-pdf", "repair-pdf", "missing-citation", "missing-subjects", "missing-mesh"}
	enrichSteps := 0
	for _, step := range spec.Steps {
		root := RootCmd()
		command, _, err := root.Find(workflowRunStepPositionalsWithRoot(root, step.Args))
		if err != nil || command == nil {
			t.Fatalf("step %q does not resolve to a command: %v", step.Name, err)
		}
		if command.CommandPath() != "zotio items enrich" {
			continue
		}
		enrichSteps++
		if err := command.ParseFlags(step.Args[2:]); err != nil {
			t.Fatalf("step %q flags do not parse: %v", step.Name, err)
		}
		selected := false
		for _, name := range categories {
			selected = selected || command.Flags().Changed(name)
		}
		if !selected {
			t.Fatalf("step %q runs items enrich without a category flag (%v): it fails with usage error 2", step.Name, categories)
		}
	}
	if enrichSteps == 0 {
		t.Fatal("the Example spec has no items enrich step to check")
	}
}

// A kill between "every step succeeded" and "the checkpoint is gone" must not
// let the next invocation start over: completion is recorded durably first, and
// a retry recognizes the finished run instead of repeating its steps.
func TestRunWorkflowRunFileRetryAfterCompletionRepeatsNoStep(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The state a standalone run leaves when it is killed after it recorded
	// completion and before it deleted the checkpoint.
	if err := writeWorkflowRunCheckpoint(workflowRunCheckpointPath(path), workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "run-1", SpecSHA256: workflowRunSpecSHA256(raw), Done: true,
	}); err != nil {
		t.Fatal(err)
	}

	retry, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Yes: true})
	if !errors.Is(err, errWorkflowRunAlreadyCompleted) {
		t.Fatalf("retry error = %v, want errWorkflowRunAlreadyCompleted", err)
	}
	if len(retry.Steps) != 0 || retry.RunID != "run-1" {
		t.Fatalf("retry report = %+v, want no executed step and the finished run's ID", retry)
	}
	if _, err := os.Stat(workflowRunCheckpointPath(path)); !os.IsNotExist(err) {
		t.Fatalf("checkpoint after the retry: %v, want it cleared", err)
	}

	// Once cleared, the next invocation is a genuinely new run.
	fresh, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Yes: true})
	if err != nil || len(fresh.Steps) != 1 || fresh.RunID == "" || fresh.RunID == "run-1" {
		t.Fatalf("fresh run = %+v, %v; want a new run that executes its step", fresh, err)
	}
}

func TestWorkflowRunLegacyCheckpointAfterGroupUpgrade(t *testing.T) {
	t.Setenv("ZOTERO_GROUP", "42")
	for _, version := range []int{2, 3} {
		for _, done := range []bool{false, true} {
			t.Run(fmt.Sprintf("v%d/done=%t", version, done), func(t *testing.T) {
				path := writeWorkflowRunTestSpec(t, workflowRunSpec{
					Vars:  map[string]string{"PROJECT": "demo"},
					Steps: []workflowRunStepSpec{{Args: []string{"version"}}},
				})
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				checkpointPath := workflowRunCheckpointPath(path)
				checkpoint := fmt.Appendf(nil, `{"schema_version":%d,"run_id":"legacy-run","spec_sha256":%q,"vars":{"PROJECT":"demo"},"done":%t,"completed":[{"index":1,"status":"ok"}]}`,
					version, workflowRunSpecSHA256(raw), done)
				if err := os.WriteFile(checkpointPath, checkpoint, 0o600); err != nil {
					t.Fatal(err)
				}

				// A checkpoint this old records neither group nor library. A
				// completed one is acknowledged as before (with a warning);
				// an unfinished one may be the personal library's, so a group
				// run neither resumes nor clears it, and says how to discard it.
				report, stderr, err := runWorkflowRunTestCmdAtPath(t, path, true, !done)
				if len(report.Steps) != 0 {
					t.Fatalf("retry ran steps: %+v", report.Steps)
				}
				if done {
					if !errors.Is(err, errWorkflowRunAlreadyCompleted) {
						t.Fatalf("retry = %v, want the completed run acknowledged; stderr=%s", err, stderr)
					}
					if _, err := os.Stat(checkpointPath); !os.IsNotExist(err) {
						t.Fatalf("legacy completed checkpoint still shared: %v", err)
					}
					return
				}
				if err == nil || errors.Is(err, errWorkflowRunAlreadyCompleted) || !strings.Contains(err.Error(), "records no group") || !strings.Contains(err.Error(), "delete") {
					t.Fatalf("resume = %v, want legacy refusal and recovery guidance; stderr=%s", err, stderr)
				}
				if _, err := os.Stat(checkpointPath); err != nil {
					t.Fatalf("legacy checkpoint did not survive: %v", err)
				}
			})
		}
	}
}

// A caller-owned run keeps its completion record until its caller releases it.
// No other invocation of the same spec may remove it, or the caller would
// replay the workflow after a crash.
func TestRunWorkflowRunFileCompletionRecordIsOwnedByItsRunID(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{
		Vars:  map[string]string{"TARGET": "a"},
		Steps: []workflowRunStepSpec{{Args: []string{"version"}}},
	})
	first, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Yes: true, OwnerKind: "tail", RunID: "run-1"})
	if err != nil || !first.OK || first.RunID != "run-1" {
		t.Fatalf("first run = %+v, %v; want success under run-1", first, err)
	}
	if _, err := os.Stat(workflowRunCheckpointPath(path)); !os.IsNotExist(err) {
		t.Fatalf("checkpoint after a completed caller-owned run: %v, want it removed", err)
	}
	if done, err := workflowRunCompleted(path, "run-1", ""); err != nil || !done {
		t.Fatalf("workflowRunCompleted(run-1) = %v, %v; want true", done, err)
	}
	if other, err := workflowRunCompleted(path, "run-2", ""); err != nil || other {
		t.Fatalf("workflowRunCompleted(run-2) = %v, %v; want false", other, err)
	}

	// Standalone runs, with and without changed inputs, and another caller's
	// run all leave run-1's record alone.
	for _, inv := range []workflowRunInvocation{
		{Yes: true},
		{Yes: true, VarOverrides: []string{"TARGET=b"}},
		{Yes: true, OwnerKind: "watch", RunID: "run-2"},
	} {
		report, err := runWorkflowRunFile(context.Background(), path, inv)
		if err != nil || len(report.Steps) != 1 {
			t.Fatalf("run %+v = %+v, %v; want a new run", inv, report, err)
		}
		if done, err := workflowRunCompleted(path, "run-1", ""); err != nil || !done {
			t.Fatalf("after run %+v run-1's completion record is gone (%v, %v)", inv, done, err)
		}
	}

	// Acknowledging one run keeps the others.
	if releaseErr, err := acknowledgeWorkflowRun(path, "run-1", "", func() error { return nil }); err != nil || releaseErr != nil {
		t.Fatalf("acknowledge run-1: release=%v err=%v", releaseErr, err)
	}
	if done, _ := workflowRunCompleted(path, "run-1", ""); done {
		t.Fatal("run-1's completion record survived its release")
	}
	if done, _ := workflowRunCompleted(path, "run-2", ""); !done {
		t.Fatal("releasing run-1 removed run-2's completion record")
	}
}

// A caller-owned run never touches a standalone run's completed checkpoint,
// which is that run's only retry guard.
func TestRunWorkflowRunFileCallerRefusesStandaloneCompletedCheckpoint(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	if err := writeWorkflowRunCheckpoint(workflowRunCheckpointPath(path), workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "standalone", Done: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Yes: true, OwnerKind: "tail", RunID: "run-1"}); err == nil || !strings.Contains(err.Error(), "awaits acknowledgement") {
		t.Fatalf("error = %v, want the completed checkpoint refused", err)
	}
	if _, err := os.Stat(workflowRunCheckpointPath(path)); err != nil {
		t.Fatalf("the standalone completed checkpoint was removed: %v", err)
	}
}

// Retiring a run goes in a fixed order, each step before the next: the run's
// orphaned checkpoint (a crash after the completion record, before the
// checkpoint removal), then the caller's marker, then the completion record. A
// failure stops the sequence with the completion record intact, so a retry
// finishes it without replaying the workflow and no orphan outlives the marker.
func TestAcknowledgeWorkflowRunOrder(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	checkpointPath := workflowRunCheckpointPath(path)
	recordPath := workflowRunCompletionPath(path, "run-1")
	seed := func(checkpointRun string) {
		t.Helper()
		if err := writeWorkflowRunCheckpoint(recordPath, workflowRunCheckpoint{SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "run-1", Done: true}); err != nil {
			t.Fatal(err)
		}
		if err := writeWorkflowRunCheckpoint(checkpointPath, workflowRunCheckpoint{SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: checkpointRun}); err != nil {
			t.Fatal(err)
		}
	}
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }

	seed("run-1")
	var syncedDirs []string
	oldSync := workflowRunSyncDir
	t.Cleanup(func() { workflowRunSyncDir = oldSync })
	workflowRunSyncDir = func(dir string) error { syncedDirs = append(syncedDirs, dir); return nil }
	boom := errors.New("marker not durable")
	_, err := acknowledgeWorkflowRun(path, "run-1", "", func() error {
		if exists(checkpointPath) {
			t.Error("the orphan checkpoint still exists when the marker is cleared")
		}
		if !exists(recordPath) {
			t.Error("the completion record is gone before the marker is cleared")
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the marker failure", err)
	}
	if len(syncedDirs) != 1 || syncedDirs[0] != filepath.Dir(checkpointPath) {
		t.Fatalf("synced dirs = %v, want the checkpoint directory synced after its removal", syncedDirs)
	}
	if !exists(recordPath) {
		t.Fatal("a failed marker clear removed the completion record")
	}

	// A checkpoint sync failure stops before the marker is touched.
	seed("run-1")
	workflowRunSyncDir = func(string) error { return boom }
	cleared := false
	if _, err := acknowledgeWorkflowRun(path, "run-1", "", func() error { cleared = true; return nil }); !errors.Is(err, boom) || cleared {
		t.Fatalf("err = %v, marker cleared = %v; want the sync failure before any marker clear", err, cleared)
	}
	if !exists(recordPath) {
		t.Fatal("completion record removed after a failed checkpoint sync")
	}

	// A retry completes the sequence; another run's checkpoint is never removed.
	workflowRunSyncDir = func(string) error { return nil }
	seed("other-run")
	if releaseErr, err := acknowledgeWorkflowRun(path, "run-1", "", func() error { return nil }); err != nil || releaseErr != nil {
		t.Fatalf("acknowledge: release=%v err=%v", releaseErr, err)
	}
	if !exists(checkpointPath) {
		t.Fatal("another run's checkpoint was removed")
	}
	if exists(recordPath) {
		t.Fatal("completion record survived a completed acknowledgement")
	}
}

// The run's own unlink of its checkpoint is not directory-synced, so the
// acknowledgement must sync the directory even when the file is already gone,
// before it clears the marker.
func TestAcknowledgeWorkflowRunSyncsCheckpointDirWhenFileIsGone(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	if err := writeWorkflowRunCheckpoint(workflowRunCompletionPath(path, "run-1"), workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "run-1", Done: true,
	}); err != nil {
		t.Fatal(err)
	}
	oldSync := workflowRunSyncDir
	t.Cleanup(func() { workflowRunSyncDir = oldSync })
	var synced []string
	workflowRunSyncDir = func(dir string) error { synced = append(synced, dir); return nil }
	markerSawSync := false
	if _, err := acknowledgeWorkflowRun(path, "run-1", "", func() error { markerSawSync = len(synced) == 1; return nil }); err != nil {
		t.Fatal(err)
	}
	if !markerSawSync || synced[0] != filepath.Dir(workflowRunCheckpointPath(path)) {
		t.Fatalf("synced %v, marker saw sync = %v; want the checkpoint directory synced before the marker clear", synced, markerSawSync)
	}

	boom := errors.New("fsync failed")
	workflowRunSyncDir = func(string) error { return boom }
	cleared := false
	if _, err := acknowledgeWorkflowRun(path, "run-1", "", func() error { cleared = true; return nil }); !errors.Is(err, boom) || cleared {
		t.Fatalf("err = %v, marker cleared = %v; want the sync failure before the marker clear", err, cleared)
	}
}

// A matching checkpoint without a completion record is an unfinished applied
// run, for example one a preview-mode trigger meets after a failed apply. It
// must survive with its marker instead of being erased as an orphan.
func TestAcknowledgeWorkflowRunKeepsUnfinishedRun(t *testing.T) {
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	checkpointPath := workflowRunCheckpointPath(path)
	if err := writeWorkflowRunCheckpoint(checkpointPath, workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "run-1",
	}); err != nil {
		t.Fatal(err)
	}
	cleared := false
	_, err := acknowledgeWorkflowRun(path, "run-1", "", func() error { cleared = true; return nil })
	if !errors.Is(err, errWorkflowRunIncomplete) {
		t.Fatalf("err = %v, want errWorkflowRunIncomplete", err)
	}
	if cleared {
		t.Fatal("the marker was cleared for an unfinished run")
	}
	if _, statErr := os.Stat(checkpointPath); statErr != nil {
		t.Fatalf("the unfinished run's checkpoint was removed: %v", statErr)
	}
}

func TestWorkflowRunAppliesOuterGroupAndPinsResume(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_DATA_DIR", t.TempDir())
	t.Setenv("ZOTERO_GROUP", "")
	t.Setenv("ZOTERO_BASE_URL", "https://api.zotero.org/users/123")
	t.Setenv("ZOTERO_API_KEY", "test-key")
	var writes []string
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	http.DefaultTransport = externalHTTPRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		if r.Method != http.MethodPost {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil
		}
		writes = append(writes, r.URL.Path)
		if len(writes) == 2 {
			_, _ = io.WriteString(rec, `{"failed":{"0":{"code":400,"message":"rejected collection"}}}`)
		} else {
			_, _ = io.WriteString(rec, `{"success":{"0":"COLL0001"}}`)
		}
		return rec.Result(), nil
	})
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"collections", "create", "--name", "Inherited"}},
		{Args: []string{"collections", "create", "--name", "Explicit", "--group", "73"}},
	}})
	inv := workflowRunInvocation{Yes: true, Group: "42"}
	report, stderr, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, inv)
	if err == nil || len(report.Steps) != 2 || !strings.Contains(report.Steps[1].Error, "rejected collection") {
		t.Fatalf("first run = %+v, %v; want the second write rejected; stderr=%s", report, err, stderr)
	}
	wantWrites := []string{"/groups/42/collections", "/groups/73/collections"}
	if !slices.Equal(writes, wantWrites) {
		t.Fatalf("writes = %v, want %v with no personal-library write", writes, wantWrites)
	}

	// Group 42's checkpoint is its own file: group 43 has nothing to resume.
	inv.Resume, inv.Group = true, "43"
	if _, _, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, inv); err == nil || !strings.Contains(err.Error(), "requires an existing checkpoint") || !strings.Contains(err.Error(), "group 43") {
		t.Fatalf("resume under a different group: %v, want no checkpoint for group 43", err)
	}
	if _, err := os.Stat(workflowRunScopedCheckpointPath(path, "42")); err != nil {
		t.Fatalf("group 42's checkpoint after a group 43 resume: %v", err)
	}
	if !slices.Equal(writes, wantWrites) {
		t.Fatalf("resume under the wrong group sent a write: %v", writes)
	}
	inv.Group = "42"
	resumed, stderr, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, inv)
	if err != nil || !resumed.OK || resumed.RunID != report.RunID {
		t.Fatalf("resume under the approved group = %+v, %v; stderr=%s", resumed, err, stderr)
	}
	wantWrites = append(wantWrites, "/groups/73/collections")
	if !slices.Equal(writes, wantWrites) {
		t.Fatalf("writes = %v after resume, want %v", writes, wantWrites)
	}
}

func writeWorkflowWithRetryableDesktopStep(t *testing.T, attempt func() error) string {
	t.Helper()
	old := desktopWait
	t.Cleanup(func() { desktopWait = old })
	desktopWait = func(context.Context, desktop.WaitOptions) (desktop.Status, error) {
		return desktop.Status{State: desktop.StateReady}, attempt()
	}
	configPath := testConfigFile(t, "http://localhost:23119/api/users/0")
	return writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"desktop", "wait", "--config", configPath}},
	}})
}

// isolateWorkflowLibraryEnv makes the workflow's personal library users/123
// without reading the operator's configuration.
func isolateWorkflowLibraryEnv(t *testing.T) {
	t.Helper()
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_DATA_DIR", t.TempDir())
	t.Setenv("ZOTERO_GROUP", "")
	t.Setenv("ZOTERO_USER_ID", "")
	t.Setenv("ZOTERO_BASE_URL", "https://api.zotero.org/users/123")
}

func writeWorkflowLibraryCheckpoint(t *testing.T, path string, checkpoint workflowRunCheckpoint) []byte {
	t.Helper()
	if err := writeWorkflowRunCheckpoint(path, checkpoint); err != nil {
		t.Fatalf("write checkpoint: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read checkpoint: %v", err)
	}
	return data
}

func assertWorkflowCheckpointUntouched(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("checkpoint %s = %q (%v), want it untouched", path, got, err)
	}
}

// A checkpoint belongs to one library. Another library's run of the same spec
// is neither blocked by it nor resumes it, clears it, or reports its run as
// completed, while the owner's own resume still works.
func TestWorkflowRunCheckpointOfAnotherLibraryIsLeftAlone(t *testing.T) {
	isolateWorkflowLibraryEnv(t)
	spec := workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}, {Args: []string{"--help"}}}}
	cases := []struct {
		name, owner, other, library string
	}{
		{name: "personal checkpoint, group run", owner: "", other: "77", library: "users/123"},
		{name: "group checkpoint, personal run", owner: "42", other: "", library: "groups/42"},
		{name: "group checkpoint, other group run", owner: "42", other: "43", library: "groups/42"},
	}
	for _, tc := range cases {
		for _, done := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s done=%t", tc.name, done), func(t *testing.T) {
				path := writeWorkflowRunTestSpec(t, spec)
				_, raw, err := readWorkflowRunSpecFile(path)
				if err != nil {
					t.Fatalf("read spec: %v", err)
				}
				ownerPath := workflowRunScopedCheckpointPath(path, tc.owner)
				owned := writeWorkflowLibraryCheckpoint(t, ownerPath, workflowRunCheckpoint{
					SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "owner-run", SpecSHA256: workflowRunSpecSHA256(raw),
					Group: tc.owner, Library: tc.library, Done: done,
					Completed: []workflowRunCheckpointStep{{Index: 1, Status: "ok", Output: "zotio test\n"}},
				})

				resumed, _, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Resume: true, Group: tc.other})
				if err == nil || errors.Is(err, errWorkflowRunAlreadyCompleted) || resumed.RunID == "owner-run" {
					t.Fatalf("resume for the other library = %+v, %v; want no checkpoint to resume", resumed, err)
				}
				assertWorkflowCheckpointUntouched(t, ownerPath, owned)

				fresh, stderr, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Group: tc.other})
				if err != nil || !fresh.OK || fresh.RunID == "owner-run" || len(fresh.Steps) != 2 || fresh.Steps[0].Status != "ok" {
					t.Fatalf("fresh run for the other library = %+v, %v; stderr=%s; want a new run of every step", fresh, err, stderr)
				}
				assertWorkflowCheckpointUntouched(t, ownerPath, owned)

				own, stderr, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Resume: true, Group: tc.owner})
				if done {
					if !errors.Is(err, errWorkflowRunAlreadyCompleted) || !strings.Contains(err.Error(), "owner-run") {
						t.Fatalf("owner's resume of its completed run = %+v, %v; want it reported as completed", own, err)
					}
				} else if err != nil || !own.OK || own.RunID != "owner-run" || own.Steps[0].Status != "skipped" || own.Steps[1].Status != "ok" {
					t.Fatalf("owner's resume = %+v, %v; stderr=%s; want the remaining step run under owner-run", own, err, stderr)
				}
				if _, err := os.Stat(ownerPath); !os.IsNotExist(err) {
					t.Fatalf("owner's checkpoint after its own resume: %v, want it removed", err)
				}
			})
		}
	}
}

// Two personal accounts share the personal checkpoint file; the recorded
// library keeps one account from resuming or clearing the other's run.
func TestWorkflowRunCheckpointOfAnotherPersonalAccountIsRefused(t *testing.T) {
	isolateWorkflowLibraryEnv(t)
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	_, raw, err := readWorkflowRunSpecFile(path)
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	checkpointPath := workflowRunCheckpointPath(path)
	owned := writeWorkflowLibraryCheckpoint(t, checkpointPath, workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "owner-run", SpecSHA256: workflowRunSpecSHA256(raw), Library: "users/123", Done: true,
	})
	t.Setenv("ZOTERO_BASE_URL", "https://api.zotero.org/users/456")
	for _, resume := range []bool{false, true} {
		report, _, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Resume: resume})
		if ExitCode(err) != 2 || errors.Is(err, errWorkflowRunAlreadyCompleted) || len(report.Steps) != 0 {
			t.Fatalf("resume=%t for users/456 = %+v, %v; want usage exit 2 and no step", resume, report, err)
		}
		if !strings.Contains(err.Error(), "users/123") || !strings.Contains(err.Error(), "users/456") {
			t.Fatalf("error = %v, want both libraries named", err)
		}
		assertWorkflowCheckpointUntouched(t, checkpointPath, owned)
	}
}

// A checkpoint from before the library field keeps working for the personal
// library, and a group run refuses one that may be its own.
func TestWorkflowRunLegacyCheckpoint(t *testing.T) {
	isolateWorkflowLibraryEnv(t)
	spec := workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}, {Args: []string{"--help"}}}}
	legacy := func(t *testing.T, path, group string) []byte {
		t.Helper()
		_, raw, err := readWorkflowRunSpecFile(path)
		if err != nil {
			t.Fatalf("read spec: %v", err)
		}
		return writeWorkflowLibraryCheckpoint(t, workflowRunCheckpointPath(path), workflowRunCheckpoint{
			SchemaVersion: workflowRunGroupCheckpointVersion, RunID: "legacy-run", SpecSHA256: workflowRunSpecSHA256(raw), Group: group,
			Completed: []workflowRunCheckpointStep{{Index: 1, Status: "ok", Output: "zotio test\n"}},
		})
	}

	t.Run("personal resume", func(t *testing.T) {
		path := writeWorkflowRunTestSpec(t, spec)
		legacy(t, path, "")
		report, stderr, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Resume: true})
		if err != nil || report.RunID != "legacy-run" || report.Steps[0].Status != "skipped" {
			t.Fatalf("legacy personal resume = %+v, %v; stderr=%s", report, err, stderr)
		}
	})
	t.Run("personal run beside a group's legacy checkpoint", func(t *testing.T) {
		path := writeWorkflowRunTestSpec(t, spec)
		data := legacy(t, path, "77")
		// The file records group 77: proven another library.
		if _, _, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true}); ExitCode(err) != 2 || !strings.Contains(err.Error(), "--group 77") {
			t.Fatalf("personal run on a group's legacy checkpoint: %v, want usage exit 2 naming the group", err)
		}
		assertWorkflowCheckpointUntouched(t, workflowRunCheckpointPath(path), data)
	})
	t.Run("group run resumes its own version-4 checkpoint", func(t *testing.T) {
		path := writeWorkflowRunTestSpec(t, spec)
		legacy(t, path, "077")
		report, stderr, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Resume: true, Group: "77"})
		if err != nil || report.RunID != "legacy-run" || report.Steps[0].Status != "skipped" {
			t.Fatalf("group resume of its legacy checkpoint = %+v, %v; stderr=%s", report, err, stderr)
		}
		if _, err := os.Stat(workflowRunCheckpointPath(path)); !os.IsNotExist(err) {
			t.Fatalf("shared file after migration: %v, want moved", err)
		}
	})
	t.Run("group run ignores another group's legacy checkpoint", func(t *testing.T) {
		path := writeWorkflowRunTestSpec(t, spec)
		data := legacy(t, path, "42")
		report, stderr, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Group: "77"})
		if err != nil || !report.OK {
			t.Fatalf("group 77 run beside group 42's legacy checkpoint = %+v, %v; stderr=%s", report, err, stderr)
		}
		assertWorkflowCheckpointUntouched(t, workflowRunCheckpointPath(path), data)
	})
}

// A step that names its own --config records the library it ran against; a
// resume refuses, before any step runs, once that configuration names another.
func TestWorkflowRunResumeRefusesAStepWhoseAccountChanged(t *testing.T) {
	isolateWorkflowLibraryEnv(t)
	t.Setenv("ZOTERO_BASE_URL", "")
	stepConfig := filepath.Join(t.TempDir(), "step.toml")
	writeConfig := func(user string) {
		t.Helper()
		if err := os.WriteFile(stepConfig, []byte(`base_url = "https://api.zotero.org/users/`+user+`"`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig("777")
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version", "--config", stepConfig}},
		{Args: []string{"version", "--group", "073"}},
		{Args: []string{"library", "health", "--for", "no-such-preset"}},
	}})
	if _, _, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true}); err == nil {
		t.Fatal("the failing step did not fail the run")
	}
	checkpoint, err := readWorkflowRunCheckpoint(workflowRunCheckpointPath(path))
	if err != nil || len(checkpoint.Completed) != 3 {
		t.Fatalf("checkpoint = %+v, %v; want three recorded steps", checkpoint, err)
	}
	if got := checkpoint.Completed[0].Target; got == nil || got.Config != stepConfig || got.Library != "users/777" {
		t.Fatalf("step 1 target = %+v, want its own config and users/777", got)
	}
	if got := checkpoint.Completed[1].Target; got == nil || got.Group != "73" || got.Library != "groups/73" {
		t.Fatalf("step 2 target = %+v, want group 73", got)
	}

	writeConfig("888")
	report, _, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Resume: true})
	if ExitCode(err) != 2 || len(report.Steps) != 0 || !strings.Contains(err.Error(), "users/777") || !strings.Contains(err.Error(), "users/888") {
		t.Fatalf("resume after the step's account changed = %+v, %v; want usage exit 2 before any step", report, err)
	}
	writeConfig("777")
	report, _, err = runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Resume: true})
	if ExitCode(err) == 2 || len(report.Steps) != 3 || report.Steps[0].Status != "skipped" {
		t.Fatalf("resume with the step's own account = %+v, %v; want the recorded steps reused", report, err)
	}
}

// A run that starts before its library is known binds its checkpoint as soon
// as a step on the run's own target learns it.
func TestCheckpointWorkflowRunStepBindsAnUnboundRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workflow.json.checkpoint.json")
	checkpoint := &workflowRunCheckpoint{SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "run-1"}
	execution := workflowRunExecution{Checkpoint: checkpoint, CheckpointPath: path}
	other := &workflowRunStepTarget{Config: "/elsewhere.toml", Library: "users/9"}
	if err := checkpointWorkflowRunStep(execution, 1, "", "ok", "", other); err != nil || checkpoint.Library != "" {
		t.Fatalf("a step with its own config bound the run to %q (%v)", checkpoint.Library, err)
	}
	own := &workflowRunStepTarget{Library: "users/5"}
	if err := checkpointWorkflowRunStep(execution, 2, "", "ok", "", own); err != nil {
		t.Fatal(err)
	}
	written, err := readWorkflowRunCheckpoint(path)
	if err != nil || written.Library != "users/5" {
		t.Fatalf("checkpoint library = %q (%v), want users/5 persisted", written.Library, err)
	}
}

// tail and watch acknowledge only their own library's completion: a record
// of another library sharing the home and spec is left untouched.
func TestAcknowledgeWorkflowRunLeavesAnotherLibrarysCompletion(t *testing.T) {
	isolateWorkflowLibraryEnv(t)
	saved := activeGroupIDLocked()
	t.Cleanup(func() { setActiveGroupID(saved) })
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	write := func(group, library string) (checkpointPath string, record, data []byte) {
		t.Helper()
		cp := workflowRunCheckpoint{SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "run-a", Group: group, Library: library}
		checkpointPath = workflowRunScopedCheckpointPath(path, group)
		data = writeWorkflowLibraryCheckpoint(t, checkpointPath, cp)
		cp.Done = true
		record = writeWorkflowLibraryCheckpoint(t, workflowRunCompletionPath(path, "run-a"), cp)
		return checkpointPath, record, data
	}
	for name, active := range map[string]struct{ group, base string }{
		"another personal account": {"", "https://api.zotero.org/users/456"},
		"another group":            {"43", "https://api.zotero.org/users/123"},
	} {
		t.Run(name, func(t *testing.T) {
			checkpointPath, record, data := write("42", "groups/42")
			if active.group == "" {
				checkpointPath, record, data = write("", "users/123")
			}
			setActiveGroupID(active.group)
			t.Setenv("ZOTERO_BASE_URL", active.base)
			if done, err := workflowRunCompleted(path, "run-a", ""); done || ExitCode(err) != 2 {
				t.Fatalf("workflowRunCompleted = %t, %v; want usage exit 2 for another library's run", done, err)
			}
			cleared := false
			if _, err := acknowledgeWorkflowRun(path, "run-a", "", func() error { cleared = true; return nil }); err == nil || cleared {
				t.Fatalf("acknowledge = %v, cleared=%t; want refused with the marker kept", err, cleared)
			}
			assertWorkflowCheckpointUntouched(t, workflowRunCompletionPath(path, "run-a"), record)
			assertWorkflowCheckpointUntouched(t, checkpointPath, data)
		})
	}

	// The group's own watch recovers its completed run: it finds the
	// group's checkpoint and retires it with the record.
	if err := os.Remove(workflowRunCheckpointPath(path)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	checkpointPath, _, _ := write("42", "groups/42")
	setActiveGroupID("042")
	if done, err := workflowRunCompleted(path, "run-a", ""); !done || err != nil {
		t.Fatalf("workflowRunCompleted for group 042 = %t, %v; want group 42's run", done, err)
	}
	cleared := false
	if _, err := acknowledgeWorkflowRun(path, "run-a", "", func() error { cleared = true; return nil }); err != nil || !cleared {
		t.Fatalf("acknowledge for the group = %v, cleared=%t", err, cleared)
	}
	for _, gone := range []string{checkpointPath, workflowRunCompletionPath(path, "run-a")} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s after acknowledgement: %v, want removed", gone, err)
		}
	}
}

// --group 042 and --group 42 are one library: one checkpoint, one identity.
func TestWorkflowRunGroupIDIsNormalised(t *testing.T) {
	isolateWorkflowLibraryEnv(t)
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}, {Args: []string{"--help"}}}})
	_, raw, err := readWorkflowRunSpecFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if workflowRunScopedCheckpointPath(path, "042") != workflowRunScopedCheckpointPath(path, "42") {
		t.Fatal("042 and 42 name different checkpoints")
	}
	writeWorkflowLibraryCheckpoint(t, workflowRunScopedCheckpointPath(path, "42"), workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "owner-run", SpecSHA256: workflowRunSpecSHA256(raw), Group: "42", Library: "groups/42",
		Completed: []workflowRunCheckpointStep{{Index: 1, Status: "ok", Output: "zotio test\n"}},
	})
	report, stderr, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Resume: true, Group: "042"})
	if err != nil || report.RunID != "owner-run" || report.Steps[0].Status != "skipped" {
		t.Fatalf("resume with --group 042 = %+v, %v; stderr=%s", report, err, stderr)
	}
}

// An unreadable personal checkpoint may be a group's interrupted run from an
// earlier version; a group run does not start over beside it.
func TestWorkflowRunRefusesAnUnreadableLegacyCheckpoint(t *testing.T) {
	isolateWorkflowLibraryEnv(t)
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	if err := os.WriteFile(workflowRunCheckpointPath(path), []byte("{torn"), 0o600); err != nil {
		t.Fatal(err)
	}
	report, _, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Group: "77"})
	if ExitCode(err) != 9 || len(report.Steps) != 0 || !strings.Contains(err.Error(), workflowRunCheckpointPath(path)) {
		t.Fatalf("group run beside an unreadable checkpoint = %+v, %v; want precondition exit 9 naming the file", report, err)
	}
}

// A checkpoint records only explicit selectors: a key owner this process
// looked up is not recorded, and a desktop-plane resume is never refused
// because of the key owner or ZOTERO_USER_ID: those name the Web write
// account, not the library desktop serves. It resumes with a warning.
func TestWorkflowRunHybridResumeInAFreshProcess(t *testing.T) {
	isolateWorkflowLibraryEnv(t)
	t.Setenv("ZOTERO_BASE_URL", "http://localhost:23119/api/users/0")
	t.Setenv("ZOTERO_API_KEY", "env-only-key")
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cacheKey := userIDCacheKey(cfg)
	userIDCache.Store(cacheKey, "555")
	t.Cleanup(func() { userIDCache.Delete(cacheKey) })
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
		{Args: []string{"library", "health", "--for", "no-such-preset"}},
	}})
	if _, _, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true}); err == nil {
		t.Fatal("the failing step did not fail the run")
	}
	checkpoint, err := readWorkflowRunCheckpoint(workflowRunCheckpointPath(path))
	if err != nil || checkpoint.Library != "" || checkpoint.Completed[0].Target == nil || checkpoint.Completed[0].Target.Library != "" {
		t.Fatalf("checkpoint = %+v, %v; want no library from an in-process lookup", checkpoint, err)
	}

	// A checkpoint bound to users/555 meets a process whose ZOTERO_USER_ID
	// names users/777: the desktop plane is resumed as recorded, with a
	// warning for the run and for its step.
	userIDCache.Delete(cacheKey)
	t.Setenv("ZOTERO_USER_ID", "777")
	checkpoint.Library = "users/555"
	checkpoint.Completed[0].Target.Library = "users/555"
	checkpoint.Completed = checkpoint.Completed[:1]
	writeWorkflowLibraryCheckpoint(t, workflowRunCheckpointPath(path), checkpoint)
	report, stderr, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Resume: true})
	if ExitCode(err) == 9 || ExitCode(err) == 2 || report.RunID != checkpoint.RunID || len(report.Warnings) != 2 {
		t.Fatalf("fresh-process resume = %+v, %v; stderr=%s; want the run resumed with two warnings", report, err, stderr)
	}
}

// The checkpoint file is keyed by the canonical group, but the run keeps
// --group as typed: its steps open the mirror that spelling names.
func TestWorkflowRunKeepsTheGroupSelectorAsTyped(t *testing.T) {
	isolateWorkflowLibraryEnv(t)
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"library", "health", "--for", "no-such-preset"}},
	}})
	if _, _, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Group: "042"}); err == nil {
		t.Fatal("the failing step did not fail the run")
	}
	checkpoint, err := readWorkflowRunCheckpoint(workflowRunScopedCheckpointPath(path, "42"))
	if err != nil || checkpoint.Group != "042" || checkpoint.Library != "groups/42" {
		t.Fatalf("checkpoint = %+v, %v; want group 042 as typed, library groups/42", checkpoint, err)
	}
}

// A group selector with no group ID (0, or digits beyond any ID) would key
// the personal library's checkpoint; it is refused before anything runs.
func TestWorkflowRunRefusesAGroupWithoutAnID(t *testing.T) {
	isolateWorkflowLibraryEnv(t)
	for _, group := range []string{"0", "000", "99999999999999999999999"} {
		path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
		report, _, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Group: group})
		if ExitCode(err) != 2 || len(report.Steps) != 0 {
			t.Fatalf("--group %s = %+v, %v; want usage exit 2 and no step run", group, report, err)
		}
		if _, err := os.Stat(workflowRunCheckpointPath(path)); !os.IsNotExist(err) {
			t.Fatalf("--group %s touched the personal checkpoint: %v", group, err)
		}
	}
}

// A step's library is read before it runs: a step that changes the
// configuration does not relabel the writes it made.
func TestWorkflowRunRecordsTheStepTargetBeforeTheStepRuns(t *testing.T) {
	isolateWorkflowLibraryEnv(t)
	newRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "test"}
		root.PersistentFlags().Bool("yes", false, "accept")
		root.AddCommand(&cobra.Command{
			Use: "switch",
			RunE: func(*cobra.Command, []string) error {
				t.Setenv("ZOTERO_BASE_URL", "https://api.zotero.org/users/888")
				return nil
			},
		})
		return root
	}
	checkpoint := workflowRunCheckpoint{}
	execution := workflowRunExecution{
		Mode:           workflowRunModeApply,
		Checkpoint:     &checkpoint,
		CheckpointPath: filepath.Join(t.TempDir(), "workflow.checkpoint.json"),
	}
	if _, err := executeWorkflowRunSpecWithRootFactory(context.Background(), workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"switch"}}}}, execution, newRoot); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(checkpoint.Completed) != 1 || checkpoint.Completed[0].Target == nil || checkpoint.Completed[0].Target.Library != "users/123" {
		t.Fatalf("checkpoint = %+v, want the step recorded against users/123, the library it ran against", checkpoint.Completed)
	}
}

// Human workflow warnings go to stderr, apart from the report on stdout.
func TestWorkflowRunHumanWarningsGoToStderr(t *testing.T) {
	cmd := &cobra.Command{}
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	if err := renderWorkflowRunReport(cmd, &rootFlags{}, workflowRunReport{Mode: workflowRunModeApply, Warnings: []string{"library unknown"}}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "library unknown") || !strings.Contains(errOut.String(), "warning: library unknown") {
		t.Fatalf("stdout %q, stderr %q; want the warning on stderr only", out.String(), errOut.String())
	}
}

// Acknowledging a run whose record names a library, from a command whose
// library is unknown, proceeds and says so.
func TestAcknowledgeWorkflowRunWarnsWhenTheLibraryIsUnknown(t *testing.T) {
	isolateWorkflowLibraryEnv(t)
	t.Setenv("ZOTERO_BASE_URL", "http://localhost:23119/api/users/0")
	var warnings bytes.Buffer
	old := workflowRunWarningOutput
	workflowRunWarningOutput = &warnings
	t.Cleanup(func() { workflowRunWarningOutput = old })
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	writeWorkflowLibraryCheckpoint(t, workflowRunCompletionPath(path, "run-1"), workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "run-1", Done: true, Library: "users/555",
	})
	if releaseErr, err := acknowledgeWorkflowRun(path, "run-1", "", func() error { return nil }); err != nil || releaseErr != nil {
		t.Fatalf("acknowledge = %v, %v", releaseErr, err)
	}
	if !strings.Contains(warnings.String(), "users/555") {
		t.Fatalf("warnings = %q, want one naming the record's users/555", warnings.String())
	}
}

// A run completed for --group 042 is the same run for --group 42.
func TestWorkflowRunCompletedGroupRetryWithAnotherSpelling(t *testing.T) {
	isolateWorkflowLibraryEnv(t)
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	_, raw, err := readWorkflowRunSpecFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeWorkflowLibraryCheckpoint(t, workflowRunScopedCheckpointPath(path, "042"), workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "done-run", SpecSHA256: workflowRunSpecSHA256(raw), Group: "042", Library: "groups/42", Done: true,
	})
	report, _, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Group: "42"})
	if !errors.Is(err, errWorkflowRunAlreadyCompleted) || len(report.Steps) != 0 {
		t.Fatalf("retry with --group 42 = %+v, %v; want the completed run reported, no step run", report, err)
	}
}

// A group's own checkpoint that cannot be read may record an unfinished run.
func TestWorkflowRunRefusesACorruptScopedCheckpoint(t *testing.T) {
	isolateWorkflowLibraryEnv(t)
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	scoped := workflowRunScopedCheckpointPath(path, "77")
	if err := os.WriteFile(scoped, []byte("{torn"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, resume := range []bool{false, true} {
		report, _, err := runWorkflowRunTestCmdAtPathWithInvocation(t, path, workflowRunInvocation{Yes: true, Resume: resume, Group: "77"})
		if ExitCode(err) != 9 || len(report.Steps) != 0 || !strings.Contains(err.Error(), scoped) || !strings.Contains(err.Error(), "delete it") {
			t.Fatalf("resume=%t beside a corrupt scoped checkpoint = %+v, %v; want precondition exit 9 with guidance", resume, report, err)
		}
	}
}
