// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// workflowUnpassedFlagArgs maps every refused flag to a valid use of it.
var workflowUnpassedFlagArgs = map[string]string{
	"data-source":        "--data-source=local",
	"via":                "--via=connector",
	"connector-target":   "--connector-target=C78",
	"timeout":            "--timeout=5s",
	"rate-limit":         "--rate-limit=100",
	"no-cache":           "--no-cache",
	"continue-on-error":  "--continue-on-error",
	"max-failures":       "--max-failures=2",
	"ignore-missing":     "--ignore-missing",
	"allow-zotero-cloud": "--allow-zotero-cloud",
}

func runWorkflowFlagsCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := RootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := ExecuteRootInProcess(context.Background(), cmd)
	return out.String(), err
}

func workflowFlagsTestSpec(t *testing.T) string {
	t.Helper()
	lib := &woLibrary{version: 1, items: map[string]woObject{
		"ABCD2345": woItem("ABCD2345", 1, "Example", false),
	}}
	woServe(t, lib)
	return writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Name: "version", Args: []string{"version"}},
	}})
}

func TestWorkflowRefusesFlagsItsStepsDoNotGet(t *testing.T) {
	if len(workflowUnpassedFlagArgs) != len(workflowRunUnpassedFlags) {
		t.Fatalf("cases cover %d flags, want %d", len(workflowUnpassedFlagArgs), len(workflowRunUnpassedFlags))
	}
	specPath := workflowFlagsTestSpec(t)
	commands := map[string][]string{
		"workflow run":     {"workflow", "run", specPath},
		"watch --workflow": {"watch", "items", "--once", "--workflow", specPath},
		"tail --workflow":  {"tail", "items", "--follow=false", "--workflow", specPath},
	}
	for what, base := range commands {
		for _, name := range workflowRunUnpassedFlags {
			t.Run(what+"/"+name, func(t *testing.T) {
				out, err := runWorkflowFlagsCLI(t, append(append([]string{}, base...), workflowUnpassedFlagArgs[name])...)
				if what != "workflow run" && (name == "timeout" || name == "rate-limit") {
					if err != nil {
						t.Fatalf("--%s sets the command's own requests, got error %v output=%s", name, err, out)
					}
					return
				}
				if ExitCode(err) != 2 || !strings.Contains(err.Error(), what+" does not pass --"+name+" to its steps; put it in the args") {
					t.Fatalf("error=%v output=%s", err, out)
				}
				if strings.Contains(err.Error(), `"continue_on_error" in the spec`) != (name == "continue-on-error") {
					t.Fatalf("spec-field hint on the wrong flag: %v", err)
				}
			})
		}
	}
}

func TestWorkflowAcceptsFlagsThatTakeEffect(t *testing.T) {
	specPath := workflowFlagsTestSpec(t)
	stepSpec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Name: "step-flags", Args: []string{"version", "--data-source", "local", "--timeout", "5s"}},
	}})
	for name, args := range map[string][]string{
		"passed to the steps":           {"workflow", "run", specPath, "--group", "123", "--max-changes", "3", "--agent", "--no-input"},
		"documented no-op":              {"workflow", "run", specPath, "--idempotent"},
		"set in the step":               {"workflow", "run", stepSpec},
		"watch without a workflow":      {"watch", "items", "--once", "--data-source", "live", "--no-cache"},
		"watch health scope reads it":   {"watch", "items", "--once", "--workflow", specPath, "--health", "--health-scope", "collection:ABCD2345", "--data-source", "live"},
		"tail without a workflow":       {"tail", "items", "--follow=false", "--data-source", "live", "--no-cache"},
		"tail cap for the workflow run": {"tail", "items", "--follow=false", "--workflow", specPath, "--max-changes", "3"},
	} {
		t.Run(name, func(t *testing.T) {
			if out, err := runWorkflowFlagsCLI(t, args...); err != nil {
				t.Fatalf("error=%v output=%s", err, out)
			}
		})
	}
}

// A profile value is a default for many commands, so it is not refused.
func TestWorkflowRunAcceptsProfileValueItsStepsDoNotGet(t *testing.T) {
	specPath := workflowFlagsTestSpec(t)
	if out, err := runWorkflowFlagsCLI(t, "profile", "save", "slow", "--timeout", "90s"); err != nil {
		t.Fatalf("profile save error=%v output=%s", err, out)
	}
	if out, err := runWorkflowFlagsCLI(t, "workflow", "run", specPath, "--profile", "slow"); err != nil {
		t.Fatalf("error=%v output=%s", err, out)
	}
}
