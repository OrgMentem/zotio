// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cobratree

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"
)

type workflowSubmitSpec struct {
	Steps           []workflowSubmitStep `json:"steps"`
	Vars            map[string]string    `json:"vars,omitempty"`
	ContinueOnError bool                 `json:"continue_on_error"`
}

type workflowSubmitStep struct {
	Name        string                  `json:"name,omitempty"`
	Args        []string                `json:"args"`
	StdinFrom   string                  `json:"stdin_from,omitempty"`
	StdinSelect string                  `json:"stdin_select,omitempty"`
	When        *workflowSubmitStepWhen `json:"when,omitempty"`
}

type workflowSubmitStepWhen struct {
	Step string `json:"step"`
	Is   string `json:"is"`
}

// RegisterWorkflowSubmit adds the validated inline workflow surface shared by
// both MCP command surfaces. Local workflow files remain hidden because their
// nested argv has no equivalent per-command safety guard.
func RegisterWorkflowSubmit(s *server.MCPServer, rootFactory func() *cobra.Command) {
	s.AddTool(mcplib.NewTool("workflow_submit",
		mcplib.WithDescription("Submit an inline multi-step workflow executed by zotio's workflow runner — previews unless yes; each mutation has its own run_id and shares a workflow_run_id; steps apply in order without rollback; steps validated per-command exactly like command_run."),
		mcplib.WithBoolean("yes", mcplib.Description("Apply the full workflow once instead of previewing it.")),
		mcplib.WithBoolean("allow-destructive", mcplib.Description("Allow destructive workflow steps; required together with yes even when a step declares allow-destructive.")),
		mcplib.WithBoolean("continue_on_error", mcplib.Description("Continue executing later steps after a step fails.")),
		mcplib.WithObject("vars", mcplib.Description("Workflow variable values."), mcplib.AdditionalProperties(map[string]any{"type": "string"})),
		mcplib.WithArray("steps", mcplib.Required(), mcplib.Description("Validated workflow steps."), mcplib.Items(map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command":      map[string]any{"type": "string", "description": "Mirrorable command path, such as items enrich."},
				"flags":        map[string]any{"type": "object", "description": "Safe command flags by name.", "additionalProperties": true},
				"args":         map[string]any{"type": "string", "description": "Positional arguments only. Shell quoting applies: double-quote a value with spaces or an apostrophe."},
				"name":         map[string]any{"type": "string", "description": "Optional step name."},
				"stdin_from":   map[string]any{"type": "string", "description": "Name of an earlier step whose output becomes stdin."},
				"stdin_select": map[string]any{"type": "string", "description": "JSON selector over the stdin_from step's output, such as findings[kind=missing_doi].item_key; each selected value becomes one stdin line. Missing, malformed, or incompatible selections fail the step; no values skip it."},
				"when": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"step": map[string]any{"type": "string"},
						"is":   map[string]any{"type": "string"},
					},
					"required":             []string{"step", "is"},
					"additionalProperties": false,
				},
			},
			"required":             []string{"command"},
			"additionalProperties": false,
		})),
		mcplib.WithDestructiveHintAnnotation(true),
	), workflowSubmitHandler(rootFactory))
}

func workflowSubmitHandler(rootFactory func() *cobra.Command) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		args := req.GetArguments()
		if err := RefuseUnknownArguments("workflow_submit", args, "yes", "allow-destructive", "continue_on_error", "vars", "steps"); err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		yes, err := workflowSubmitBool(args, "yes")
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		allowDestructive, err := workflowSubmitBool(args, "allow-destructive")
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		continueOnError, err := workflowSubmitBool(args, "continue_on_error")
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		vars, err := workflowSubmitVars(args["vars"])
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		steps, err := workflowSubmitSteps(ctx, rootFactory, args["steps"])
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}

		spec := workflowSubmitSpec{
			Steps:           steps,
			Vars:            vars,
			ContinueOnError: continueOnError,
		}
		file, err := os.CreateTemp("", "zotio-workflow-*.json")
		if err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("create workflow spec: %v", err)), nil
		}
		specPath := file.Name()
		defer func() {
			// The spec and the runner's files beside it: a group run names its
			// checkpoint after the group. They hold step output, and nothing can
			// resume them once the spec is gone.
			// Named files first: a directory that cannot be listed still loses them.
			_ = os.Remove(specPath)
			_ = os.Remove(specPath + ".checkpoint.json")
			dir, prefix := filepath.Split(specPath)
			entries, _ := os.ReadDir(dir)
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), prefix) {
					_ = os.Remove(filepath.Join(dir, entry.Name()))
				}
			}
		}()
		if err := json.NewEncoder(file).Encode(spec); err != nil {
			_ = file.Close()
			return mcplib.NewToolResultError(fmt.Sprintf("write workflow spec: %v", err)), nil
		}
		if err := file.Close(); err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("close workflow spec: %v", err)), nil
		}

		execArgs := map[string]any{
			"agent":    true,
			"no-input": true,
		}
		if yes {
			execArgs["yes"] = true
		}
		if allowDestructive {
			execArgs["allow-destructive"] = true
		}
		return runMirroredWithPositionals(ctx, rootFactory, []string{"workflow", "run"}, execArgs, []string{specPath}), nil
	}
}

func workflowSubmitSteps(ctx context.Context, rootFactory func() *cobra.Command, raw any) ([]workflowSubmitStep, error) {
	rawSteps, ok := raw.([]any)
	if !ok || len(rawSteps) == 0 {
		return nil, fmt.Errorf("workflow_submit requires a non-empty steps array")
	}
	root, err := orchestrationRoot(ctx, rootFactory)
	if err != nil {
		return nil, err
	}
	steps := make([]workflowSubmitStep, 0, len(rawSteps))
	for index, rawStep := range rawSteps {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stepArgs, ok := rawStep.(map[string]any)
		if !ok {
			return nil, workflowSubmitStepError(index, "must be an object")
		}
		if err := RefuseUnknownArguments("a step", stepArgs, "command", "flags", "args", "name", "stdin_from", "stdin_select", "when"); err != nil {
			return nil, workflowSubmitStepError(index, err.Error())
		}
		command, ok := stepArgs["command"].(string)
		if !ok || command == "" {
			return nil, workflowSubmitStepError(index, "requires command")
		}
		cmd, path, ok := findMirrorableCommand(root, command)
		if !ok {
			return nil, workflowSubmitStepError(index, "mirrorable command not found: "+command)
		}

		execArgs := map[string]any{}
		if rawFlags, ok := stepArgs["flags"]; ok && rawFlags != nil {
			flags, ok := rawFlags.(map[string]any)
			if !ok {
				return nil, workflowSubmitStepError(index, "flags must be an object")
			}
			if flags["args"] != nil {
				return nil, workflowSubmitStepError(index, "a step does not take flags.args; pass args beside flags")
			}
			for key, value := range flags {
				execArgs[key] = value
			}
		}
		if rawArgs, exists := stepArgs["args"]; exists && rawArgs != nil {
			positionalArgs, ok := rawArgs.(string)
			if !ok {
				return nil, workflowSubmitStepError(index, "args must be a string")
			}
			if positionalArgs != "" {
				execArgs["args"] = positionalArgs
			}
		}

		allowed := safeFlagNames(cmd)
		if err := validateMirrorArguments(execArgs, allowed); err != nil {
			return nil, workflowSubmitStepError(index, err.Error())
		}

		name, err := workflowSubmitOptionalString(stepArgs, "name")
		if err != nil {
			return nil, workflowSubmitStepError(index, err.Error())
		}
		stdinFrom, err := workflowSubmitOptionalString(stepArgs, "stdin_from")
		if err != nil {
			return nil, workflowSubmitStepError(index, err.Error())
		}
		stdinSelect, err := workflowSubmitOptionalString(stepArgs, "stdin_select")
		if err != nil {
			return nil, workflowSubmitStepError(index, err.Error())
		}
		when, err := workflowSubmitWhen(stepArgs["when"])
		if err != nil {
			return nil, workflowSubmitStepError(index, err.Error())
		}

		positionalPath := append([]string{}, path...)
		argv := append([]string{}, path...)
		argv = append(argv, cliArgsFromMCP(execArgs)...)
		if positionalArgs, _ := execArgs["args"].(string); positionalArgs != "" {
			positionals, err := splitShellArgs(positionalArgs)
			if err != nil {
				return nil, workflowSubmitStepError(index, err.Error())
			}
			positionalPath = append(positionalPath, positionals...)
			argv = append(argv, positionals...)
		}
		if err := positionalBindingError(root, path, positionalPath); err != nil {
			return nil, workflowSubmitStepError(index, err.Error())
		}

		steps = append(steps, workflowSubmitStep{
			Name:        name,
			Args:        argv,
			StdinFrom:   stdinFrom,
			StdinSelect: stdinSelect,
			When:        when,
		})
	}
	return steps, nil
}

// positionalBindingError prevents positionals from selecting a different
// command than the one whose flags were validated.
func positionalBindingError(root *cobra.Command, expectedPath, positionalPath []string) error {
	if len(positionalPath) <= len(expectedPath) {
		return nil
	}
	expectedName := strings.Join(expectedPath, " ")
	selected := strings.Join(positionalPath, " ")
	if root != nil {
		if resolved, _, err := root.Find(positionalPath); err == nil && resolved != nil {
			expected, _, ok := findMirrorableCommand(root, expectedName)
			if ok && resolved == expected {
				return nil
			}
			selected = strings.TrimPrefix(resolved.CommandPath(), root.Name()+" ")
		}
	}
	return fmt.Errorf("positional args select command %q, not %q: positional args resolve to a different or hidden command", selected, expectedName)
}

// positionalPathForArgs appends the split positional args to the validated
// command path. Non-string values are left for validateMirrorArguments to
// refuse; nil and blank stay on the validated path so the binding check is a
// no-op for calls without positionals.
func positionalPathForArgs(commandPath []string, args map[string]any) ([]string, error) {
	base := append([]string{}, commandPath...)
	raw, exists := args["args"]
	if !exists || raw == nil {
		return base, nil
	}
	text, ok := raw.(string)
	if !ok {
		return base, nil
	}
	positionals, err := splitShellArgs(text)
	if err != nil {
		return nil, err
	}
	return append(base, positionals...), nil
}

func workflowSubmitVars(raw any) (map[string]string, error) {
	if raw == nil {
		return nil, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("workflow_submit vars must be an object of string values")
	}
	vars := make(map[string]string, len(values))
	for name, rawValue := range values {
		value, ok := rawValue.(string)
		if !ok {
			return nil, fmt.Errorf("workflow_submit vars.%s must be a string", name)
		}
		vars[name] = value
	}
	return vars, nil
}

func workflowSubmitBool(args map[string]any, name string) (bool, error) {
	raw, exists := args[name]
	if !exists || raw == nil {
		return false, nil
	}
	value, ok := raw.(bool)
	if !ok {
		return false, fmt.Errorf("workflow_submit %s must be a boolean", name)
	}
	return value, nil
}

func workflowSubmitOptionalString(args map[string]any, name string) (string, error) {
	raw, exists := args[name]
	if !exists || raw == nil {
		return "", nil
	}
	value, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", name)
	}
	return value, nil
}

func workflowSubmitWhen(raw any) (*workflowSubmitStepWhen, error) {
	if raw == nil {
		return nil, nil
	}
	values, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("when must be an object")
	}
	if err := RefuseUnknownArguments("when", values, "step", "is"); err != nil {
		return nil, err
	}
	step, ok := values["step"].(string)
	if !ok {
		return nil, fmt.Errorf("when.step must be a string")
	}
	is, ok := values["is"].(string)
	if !ok {
		return nil, fmt.Errorf("when.is must be a string")
	}
	return &workflowSubmitStepWhen{Step: step, Is: is}, nil
}

func workflowSubmitStepError(index int, message string) error {
	return fmt.Errorf("workflow_submit step %d: %s", index+1, message)
}
