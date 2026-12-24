// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
)

// Cobra answers a mistyped subcommand or a bare group with help and success;
// a workflow step must not report that as work done.
func TestWorkflowRunStepWithoutRunnableCommandFails(t *testing.T) {
	for _, args := range [][]string{{"library", "helth", "--json"}, {"library"}, {"--json"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: args}}})
			report, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Yes: true})
			if err == nil || report.OK || len(report.Steps) != 1 || report.Steps[0].Status != "failed" {
				t.Fatalf("report = %+v, err = %v; want the step to fail", report, err)
			}
		})
	}
}

// archive runs sync, which cannot preview. The refusal must come from the
// registry, before the installation lock, so a busy writer cannot turn it into
// a retryable precondition failure.
func TestWorkflowArchiveRefusesDryRunBeforeTheLock(t *testing.T) {
	isolateAuthHome(t)
	root := RootCmd()
	root.SilenceErrors, root.SilenceUsage = true, true
	root.SetArgs([]string{"workflow", "archive", "--dry-run"})
	err := root.Execute()
	if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "workflow archive cannot preview") {
		t.Fatalf("error = %v (exit %d), want the registry's refusal at exit 2", err, ExitCode(err))
	}
}

// tail and watch acknowledge a run against the library of their own --config,
// not of the default configuration.
func TestWorkflowRunAcknowledgementUsesTheCallersConfig(t *testing.T) {
	home := isolateAuthHome(t)
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })
	configFor := func(name, group string) string {
		path := filepath.Join(home, name)
		if err := os.WriteFile(path, []byte("base_url = \"https://example.invalid/groups/"+group+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	own, other := configFor("own.toml", "2"), configFor("other.toml", "1")
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	if _, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Yes: true, Config: own, OwnerKind: "watch", RunID: "run-1"}); err != nil {
		t.Fatal(err)
	}
	if done, err := workflowRunCompleted(path, "run-1", other); done || ExitCode(err) != 2 {
		t.Fatalf("another library's config: done = %v, err = %v; want a refusal at exit 2", done, err)
	}
	if done, err := workflowRunCompleted(path, "run-1", own); !done || err != nil {
		t.Fatalf("own config: done = %v, err = %v", done, err)
	}
	if _, err := acknowledgeWorkflowRun(path, "run-1", own, func() error { return nil }); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
}

func TestWorkflowRunMaxChangesCapsEveryStep(t *testing.T) {
	limit := func(n int) *int { return &n }
	for name, tc := range map[string]struct {
		run  *int
		step []string
		want int
	}{
		"unset":               {nil, nil, -1},
		"run cap applies":     {limit(1), nil, 1},
		"step cannot raise":   {limit(1), []string{"--max-changes", "9"}, 1},
		"step can lower":      {limit(5), []string{"--max-changes", "2"}, 2},
		"zero refuses writes": {limit(0), nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			got := -2
			newRoot := func() *cobra.Command {
				flags := &rootFlags{}
				root := newRootCmd(flags)
				root.AddCommand(&cobra.Command{Use: "probe", RunE: func(*cobra.Command, []string) error {
					got = flags.maxChanges
					return nil
				}})
				return root
			}
			spec := workflowRunSpec{Steps: []workflowRunStepSpec{{Args: append([]string{"probe"}, tc.step...)}}}
			t.Setenv("HOME", t.TempDir())
			report, err := executeWorkflowRunSpecWithRootFactory(context.Background(), spec, workflowRunExecution{Mode: workflowRunModeApply, MaxChanges: tc.run}, newRoot)
			if err != nil || !report.OK {
				t.Fatalf("report = %+v, err = %v", report, err)
			}
			if got != tc.want {
				t.Fatalf("step --max-changes = %d, want %d", got, tc.want)
			}
		})
	}
}

// Steps must use the configuration the run was given, or they read and write
// the default account instead of the one the operator named.
func TestWorkflowRunStepsInheritConfig(t *testing.T) {
	home := isolateAuthHome(t)
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"auth", "status", "--json"}}}})
	cfgPath := filepath.Join(home, "other.toml")
	if err := os.WriteFile(cfgPath, []byte("base_url = \"https://example.invalid/groups/77\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Config: cfgPath})
	if len(report.Steps) != 1 || !strings.Contains(report.Steps[0].Output, cfgPath) {
		t.Fatalf("report = %+v, err = %v; want the step to load %s", report, err, cfgPath)
	}
}

func TestWorkflowRunResumeRequiresTheApprovedConfig(t *testing.T) {
	home := isolateAuthHome(t)
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"library", "helth"}}}})
	cfgPath := filepath.Join(home, "other.toml")
	if err := os.WriteFile(cfgPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Yes: true, Config: cfgPath}); err == nil {
		t.Fatal("first run succeeded, want a failed step that keeps the checkpoint")
	}
	_, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Yes: true, Resume: true})
	if err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "--config") {
		t.Fatalf("resume without --config: %v (exit %d), want a refusal at exit 9", err, ExitCode(err))
	}
}

// A skip decided by a "when" condition is decided again when the step it
// depends on runs again; every other skip and completion stays.
func TestWorkflowRunResumeDecidesStaleWhenSkipsAgain(t *testing.T) {
	ready := false
	runs := map[string]int{}
	newRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "zotio", SilenceErrors: true, SilenceUsage: true}
		root.PersistentFlags().Bool("yes", false, "")
		for _, name := range []string{"a", "b", "c", "d"} {
			root.AddCommand(&cobra.Command{Use: name, RunE: func(*cobra.Command, []string) error {
				runs[name]++
				if name == "a" && !ready {
					return errors.New("transient")
				}
				return nil
			}})
		}
		return root
	}
	spec := workflowRunSpec{ContinueOnError: true, Steps: []workflowRunStepSpec{
		{Name: "a", Args: []string{"a"}},
		{Name: "b", Args: []string{"b"}, When: &workflowRunStepWhen{Step: "a", Is: "ok"}},
		{Name: "c", Args: []string{"c"}, When: &workflowRunStepWhen{Step: "b", Is: "ok"}},
		{Name: "d", Args: []string{"d"}},
	}}
	checkpoint := workflowRunCheckpoint{}
	execution := workflowRunExecution{
		Mode:           workflowRunModeApply,
		Checkpoint:     &checkpoint,
		CheckpointPath: filepath.Join(t.TempDir(), "workflow.checkpoint.json"),
	}
	if report, _ := executeWorkflowRunSpecWithRootFactory(context.Background(), spec, execution, newRoot); report.OK {
		t.Fatalf("first run = %+v, want a failure", report)
	}
	ready = true
	execution.Completed = append([]workflowRunCheckpointStep(nil), checkpoint.Completed...)
	report, err := executeWorkflowRunSpecWithRootFactory(context.Background(), spec, execution, newRoot)
	if err != nil || !report.OK {
		t.Fatalf("resume = %+v, %v", report, err)
	}
	if runs["a"] != 2 || runs["b"] != 1 || runs["c"] != 1 || runs["d"] != 1 {
		t.Fatalf("runs = %v, want a twice and b, c, d once", runs)
	}
}

// A connector save whose outcome is unknown has no write token, so running the
// step again could create the item twice.
func TestWorkflowRunUnknownConnectorCreateBlocksResume(t *testing.T) {
	runs := 0
	newRoot := func() *cobra.Command {
		flags := &rootFlags{maxChanges: -1}
		root := &cobra.Command{Use: "zotio", SilenceErrors: true, SilenceUsage: true}
		root.PersistentFlags().BoolVar(&flags.yes, "yes", false, "")
		root.AddCommand(&cobra.Command{Use: "create", RunE: func(cmd *cobra.Command, _ []string) error {
			op := mutation.Op{ID: "x", Kind: "item_create", Changes: []mutation.Change{{Field: "item", Add: "a"}}}
			op.Apply = func() (string, any, error) {
				runs++
				return singleItemCreateApplyResult(itemCreateResult{Via: "connector", Session: "s", ConnectorError: "timeout"}, errors.New("timeout"), "a")
			}
			env, runErr := runMutation(cmd.Context(), flags, "items.create", []mutation.Op{op})
			return renderMutationResult(cmd, flags, env, runErr, nil)
		}})
		return root
	}
	spec := workflowRunSpec{Steps: []workflowRunStepSpec{{Name: "make", Args: []string{"create"}}}}
	checkpoint := workflowRunCheckpoint{}
	execution := workflowRunExecution{
		Mode:           workflowRunModeApply,
		Checkpoint:     &checkpoint,
		CheckpointPath: filepath.Join(t.TempDir(), "workflow.checkpoint.json"),
	}
	_, err := executeWorkflowRunSpecWithRootFactory(context.Background(), spec, execution, newRoot)
	if err == nil || !strings.Contains(err.Error(), "unknown outcome") {
		t.Fatalf("first run error = %v, want a refusal that names the unknown outcome", err)
	}
	execution.Completed = checkpoint.Completed
	if _, err := executeWorkflowRunSpecWithRootFactory(context.Background(), spec, execution, newRoot); err == nil {
		t.Fatal("resume succeeded, want a refusal")
	}
	if runs != 1 {
		t.Fatalf("create ran %d times, want 1", runs)
	}
}
