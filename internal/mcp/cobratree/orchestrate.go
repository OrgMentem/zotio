// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cobratree

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"zotio/internal/cli"
)

// Command-orchestration facade: search+run over the Cobra tree, an alternative
// to RegisterAll selected by ZOTIO_MCP_SURFACE.
func RegisterOrchestration(s *server.MCPServer, rootFactory func() *cobra.Command) {
	s.AddTool(mcplib.NewTool("command_search",
		mcplib.WithDescription("Search and inspect mirrorable Cobra commands exposed through the command orchestration facade."),
		mcplib.WithString("query", mcplib.Description("Case-insensitive text to match against command names and summaries.")),
		mcplib.WithString("name", mcplib.Description("Exact space-separated command path to inspect, such as \"items enrich\".")),
		mcplib.WithReadOnlyHintAnnotation(true),
		mcplib.WithDestructiveHintAnnotation(false),
	), commandSearchHandler(rootFactory))

	s.AddTool(mcplib.NewTool("command_run",
		mcplib.WithDescription("Run one mirrorable Cobra command by its space-separated command path."),
		mcplib.WithString("name", mcplib.Required(), mcplib.Description("Exact space-separated command path to run, such as \"items enrich\".")),
		mcplib.WithObject("flags", mcplib.Description("Safe flags to pass by name: command-local flags plus, for mutating commands, the write-safety gate flags (yes, dry-run, allow-destructive, allow-zotero-cloud, max-changes, continue-on-error, max-failures); read-only commands that write local files expose dry-run only. \"yes\": Apply writes (otherwise preview only) — pass {\"yes\": true} to apply a write. Inspect available flags via command_search."), mcplib.AdditionalProperties(true)),
		mcplib.WithString("args", mcplib.Description("Additional positional arguments only; raw flags rejected. Shell quoting applies: double-quote a value with spaces or an apostrophe.")),
		mcplib.WithDestructiveHintAnnotation(true),
	), commandRunHandler(rootFactory))
}

func commandSearchHandler(rootFactory func() *cobra.Command) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		args := req.GetArguments()
		if err := RefuseUnknownArguments("command_search", args, "name", "query"); err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		for _, key := range []string{"name", "query"} {
			if _, ok := args[key].(string); !ok && args[key] != nil {
				return mcplib.NewToolResultError("command_search " + key + " must be a string"), nil
			}
		}
		if name, ok := args["name"].(string); ok && name != "" {
			root, err := orchestrationRoot(ctx, rootFactory)
			if err != nil {
				return mcplib.NewToolResultError(err.Error()), nil
			}
			cmd, _, ok := findMirrorableCommand(root, name)
			if !ok {
				return mcplib.NewToolResultError("mirrorable command not found: " + name), nil
			}
			operation, requires, destructive := orchestrationCapability(cmd, name)
			out := orchestrationCommandDetail{
				Name:        name,
				Description: descriptionFor(cmd),
				TakesArgs:   commandTakesArgs(cmd),
				Operation:   operation,
				Requires:    requires,
				Destructive: destructive,
				WritesFiles: writesFiles(cmd),
				Flags:       []orchestrationFlagDetail{},
			}
			visitSafeMirrorFlags(cmd, func(flag *pflag.Flag) {
				out.Flags = append(out.Flags, orchestrationFlagDetail{
					Name:        flag.Name,
					Type:        flag.Value.Type(),
					Required:    isRequired(flag),
					Description: flagDescription(flag),
				})
			})
			buf, err := json.Marshal(out)
			if err != nil {
				return mcplib.NewToolResultError(err.Error()), nil
			}
			return mcplib.NewToolResultText(string(buf)), nil
		}

		query, _ := args["query"].(string)
		needle := strings.ToLower(query)
		commands, err := listMirrorableCommandsWithContext(ctx, rootFactory)
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		out := make([]orchestrationCommandSummary, 0, len(commands))
		for _, command := range commands {
			if needle != "" && !strings.Contains(strings.ToLower(command.Name+" "+command.Summary), needle) {
				continue
			}
			out = append(out, command)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		buf, err := json.Marshal(out)
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		return mcplib.NewToolResultText(string(buf)), nil
	}
}

// RefuseUnknownArguments rejects argument names that a tool does not read.
// Ignoring one would run something else than asked: a misplaced dry-run applies
// the change, and a misplaced scope widens it to the library.
func RefuseUnknownArguments(tool string, args map[string]any, known ...string) error {
	for _, name := range slices.Sorted(maps.Keys(args)) {
		if args[name] != nil && !slices.Contains(known, name) {
			if len(known) == 0 {
				return fmt.Errorf("%s does not take arguments; got %q", tool, name)
			}
			return fmt.Errorf("%s does not take %q; it takes %s", tool, name, strings.Join(known, ", "))
		}
	}
	return nil
}

func commandRunHandler(rootFactory func() *cobra.Command) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		args := req.GetArguments()
		name, _ := args["name"].(string)
		if name == "" {
			return mcplib.NewToolResultError("command_run requires name"), nil
		}
		if err := RefuseUnknownArguments("command_run", args, "name", "flags", "args"); err != nil {
			return mcplib.NewToolResultError(err.Error() + "; command flags go inside flags"), nil
		}
		root, err := orchestrationRoot(ctx, rootFactory)
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		cmd, path, ok := findMirrorableCommand(root, name)
		if !ok {
			return mcplib.NewToolResultError("mirrorable command not found: " + name), nil
		}

		execArgs := map[string]any{}
		if rawFlags, ok := args["flags"]; ok && rawFlags != nil {
			flags, ok := rawFlags.(map[string]any)
			if !ok {
				return mcplib.NewToolResultError("command_run flags must be an object"), nil
			}
			if flags["args"] != nil {
				return mcplib.NewToolResultError("command_run does not take flags.args; pass args beside flags"), nil
			}
			maps.Copy(execArgs, flags)
		}
		// Pass args through untouched (including non-string values) so the shared
		// validateMirrorArguments guard refuses malformed positionals with a
		// clear error instead of dropping them silently here.
		if rawArgs, exists := args["args"]; exists && rawArgs != nil {
			execArgs["args"] = rawArgs
		}

		allowed := safeFlagNames(cmd)
		if err := validateMirrorArguments(execArgs, allowed); err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		positionalPath, err := positionalPathForArgs(path, execArgs)
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		if err := positionalBindingError(root, path, positionalPath); err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		return runMirroredInProcess(ctx, rootFactory, path, execArgs), nil
	}
}

type orchestrationCommandSummary struct {
	Name        string   `json:"name"`
	Summary     string   `json:"summary"`
	Operation   string   `json:"operation"`
	Requires    []string `json:"requires,omitempty"`
	Destructive bool     `json:"destructive"`
	// WritesFiles reports WritesFilesAnnotation: the command may create,
	// replace, or delete local files even when its operation is "read".
	WritesFiles bool `json:"writesFiles,omitempty"`
}

type orchestrationCommandDetail struct {
	Name        string                    `json:"name"`
	Description string                    `json:"description"`
	TakesArgs   bool                      `json:"takesArgs"`
	Operation   string                    `json:"operation"`
	Requires    []string                  `json:"requires,omitempty"`
	Destructive bool                      `json:"destructive"`
	WritesFiles bool                      `json:"writesFiles,omitempty"`
	Flags       []orchestrationFlagDetail `json:"flags"`
}

type orchestrationFlagDetail struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Required    bool   `json:"required"`
	Description string `json:"description"`
}

func listMirrorableCommandsWithContext(ctx context.Context, rootFactory func() *cobra.Command) ([]orchestrationCommandSummary, error) {
	root, err := orchestrationRoot(ctx, rootFactory)
	if err != nil {
		return nil, err
	}
	if root == nil {
		return nil, nil
	}
	var out []orchestrationCommandSummary
	walk(root, nil, func(cmd *cobra.Command, path []string) {
		if !isMirrorableCommand(cmd) {
			return
		}
		joined := strings.Join(path, " ")
		operation, requires, destructive := orchestrationCapability(cmd, joined)
		out = append(out, orchestrationCommandSummary{
			Name:        joined,
			Summary:     firstLine(descriptionFor(cmd)),
			Operation:   operation,
			Requires:    requires,
			Destructive: destructive,
			WritesFiles: writesFiles(cmd),
		})
	})
	return out, nil
}

// orchestrationCapability returns the registry-canonical classification for
// the command: operation, declared preconditions, and destructiveness. It
// delegates to cli.CommandCapability — the same merge of the mcp:read-only
// annotation default and the registry override table that
// buildCapabilityRegistry emits — so the facade cannot drift from the
// registry it describes.
func orchestrationCapability(cmd *cobra.Command, path string) (operation string, requires []string, destructive bool) {
	annotation := ""
	if cmd != nil {
		annotation = cmd.Annotations["mcp:read-only"]
	}
	return cli.CommandCapability(path, annotation)
}

func findMirrorableCommand(root *cobra.Command, name string) (*cobra.Command, []string, bool) {
	if root == nil {
		return nil, nil, false
	}
	var found *cobra.Command
	var foundPath []string
	walk(root, nil, func(cmd *cobra.Command, path []string) {
		if found != nil || !isMirrorableCommand(cmd) || strings.Join(path, " ") != name {
			return
		}
		found = cmd
		foundPath = append([]string{}, path...)
	})
	return found, foundPath, found != nil
}

func orchestrationRoot(ctx context.Context, rootFactory func() *cobra.Command) (*cobra.Command, error) {
	if rootFactory == nil {
		return nil, nil
	}
	if err := acquireMirroredSlot(ctx); err != nil {
		return nil, err
	}
	defer releaseMirroredSlot()
	defer cli.SnapshotGlobals()()
	return rootFactory(), nil
}

func isMirrorableCommand(cmd *cobra.Command) bool {
	if cmd == nil || !cmd.Runnable() {
		return false
	}
	switch classify(cmd) {
	case commandHidden, commandFramework:
		return false
	default:
		return true
	}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	line = strings.TrimSpace(line)
	if utf8.RuneCountInString(line) <= 120 {
		return line
	}
	runes := []rune(line)
	return string(runes[:120])
}
