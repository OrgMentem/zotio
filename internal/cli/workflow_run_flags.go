// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// workflowRunUnpassedFlags are the global flags that change what a step does
// but that the workflow runner does not pass to its steps (see
// workflowRunInvocation for what it does pass).
var workflowRunUnpassedFlags = []string{
	"data-source", "via", "connector-target", "timeout", "rate-limit",
	"no-cache", "continue-on-error", "max-failures", "ignore-missing",
	"allow-zotero-cloud",
}

// rejectFlagsWorkflowStepsIgnore refuses an explicitly passed global flag that
// a workflow invocation would silently ignore. Like
// rejectWriteFlagsOnReadCommand, it rejects only a flag typed on the command
// line, not a value a profile applied.
func rejectFlagsWorkflowStepsIgnore(cmd *cobra.Command) error {
	root := cmd.Root()
	path := strings.TrimPrefix(cmd.CommandPath(), root.Name()+" ")
	what := path
	switch path {
	case "workflow run":
	case "watch", "tail":
		if !cmd.Flags().Changed("workflow") {
			return nil
		}
		what += " --workflow"
	default:
		return nil
	}
	for _, name := range workflowRunUnpassedFlags {
		fl := cmd.Flags().Lookup(name)
		if fl == nil || !fl.Changed || fl != root.PersistentFlags().Lookup(name) {
			continue
		}
		if path != "workflow run" && workflowTriggerUsesFlag(cmd, name) {
			continue
		}
		hint := ""
		if name == "continue-on-error" {
			hint = `; to run later steps after a failed step, set "continue_on_error" in the spec`
		}
		return usageErr(fmt.Errorf("%s does not pass --%s to its steps; put it in the args of each step that needs it%s", what, name, hint))
	}
	return nil
}

// workflowTriggerUsesFlag reports whether watch or tail reads the flag for its
// own requests, so that it has an effect although no step receives it.
func workflowTriggerUsesFlag(cmd *cobra.Command, name string) bool {
	switch name {
	case "timeout", "rate-limit":
		return true // Sync, health, and poll requests.
	case "data-source":
		// Only a saved-search --health-scope reads it: live turns off the
		// evaluation against the local mirror.
		return cmd.Flags().Changed("health-scope")
	}
	return false
}
