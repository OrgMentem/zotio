// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cobratree

import (
	"context"
	"fmt"
	"math"
	"strings"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"zotio/internal/cli"
)

// RegisterAll walks the user-facing Cobra commands and registers in-process
// MCP tools for each runnable command (hidden and framework commands excluded).
// Takes a factory that builds a fresh command tree, so each tool invocation can
// execute against its own single-use cobra.Command instead of shelling out to a
// companion binary.
func RegisterAll(s *server.MCPServer, rootFactory func() *cobra.Command) {
	if rootFactory == nil {
		return
	}
	root := rootFactory()
	if root == nil {
		return
	}
	walk(root, nil, func(cmd *cobra.Command, path []string) {
		switch classify(cmd) {
		case commandHidden, commandFramework:
			return
		}
		if !cmd.Runnable() {
			return
		}

		toolName := toolNameForPath(path)
		if toolName == "" {
			return
		}
		allowedFlags := safeFlagNames(cmd)
		options := []mcplib.ToolOption{mcplib.WithDescription(descriptionFor(cmd))}
		options = append(options, safeToolOptionsForFlags(cmd)...)
		if commandTakesArgs(cmd) {
			// Keep positional arguments for mirrored commands, but do not advertise this
			// as a raw flag escape hatch.
			options = append(options, mcplib.WithString("args", mcplib.Description("Additional positional arguments to append to the command. Raw CLI flags are rejected. Shell quoting applies: write \"Alzheimer's\" with the double quotes.")))
		}
		options = append(options, mirrorHintOptions(cmd, path)...)
		s.AddTool(mcplib.NewTool(toolName, options...), safeInProcessHandler(rootFactory, path, allowedFlags))
	})
}

// mirrorHintOptions returns the MCP behavior hints for one mirrored command,
// derived from the capability registry so a mirror tool and `agent-context`
// cannot disagree:
//
//   - readOnlyHint=true is reserved for commands that change nothing at all: a
//     read-only command that writes local files (WritesFilesAnnotation) is
//     advertised as a possibly destructive tool.
//   - destructiveHint=true marks registry-destructive commands (they remove
//     or overwrite data zotio cannot restore) and local file writers, which can
//     replace or delete an existing file. Additive writes advertise
//     destructiveHint=false.
//   - openWorldHint=false marks commands the registry says read only the
//     local mirror; every other command may reach Zotero or the network.
//
// "other" is `items open`, which hands a link to the desktop: neither
// read-only nor destructive.
func mirrorHintOptions(cmd *cobra.Command, path []string) []mcplib.ToolOption {
	joined := strings.Join(path, " ")
	operation, _, destructive := orchestrationCapability(cmd, joined)
	var opts []mcplib.ToolOption
	switch {
	case writesFiles(cmd), destructive:
		opts = append(opts, mcplib.WithReadOnlyHintAnnotation(false), mcplib.WithDestructiveHintAnnotation(true))
	case isMCPReadOnly(cmd):
		opts = append(opts, mcplib.WithReadOnlyHintAnnotation(true), mcplib.WithDestructiveHintAnnotation(false))
	case operation == "write" || operation == "sync" || operation == "other":
		opts = append(opts, mcplib.WithReadOnlyHintAnnotation(false), mcplib.WithDestructiveHintAnnotation(false))
	}
	if cli.CommandLocalOnly(joined) {
		opts = append(opts, mcplib.WithOpenWorldHintAnnotation(false))
	}
	return opts
}

func walk(cmd *cobra.Command, path []string, visit func(*cobra.Command, []string)) {
	for _, child := range cmd.Commands() {
		if child.Hidden || isMCPHidden(child) {
			continue
		}
		childPath := append(append([]string{}, path...), child.Name())
		visit(child, childPath)
		if kind := classify(child); kind != commandHidden && kind != commandFramework {
			walk(child, childPath, visit)
		}
	}
}

func descriptionFor(cmd *cobra.Command) string {
	if cmd.Long != "" {
		return cmd.Long
	}
	if cmd.Short != "" {
		return cmd.Short
	}
	return "Run `" + cmd.CommandPath() + "` through the companion CLI binary."
}

// Command-mirror tools run inside an MCP host, so global
// delivery/configuration escape hatches must not be exposed as tool parameters.
// Hosts should configure those out-of-band (the MCP layer injects --agent; see
// runMirroredInProcess) or invoke commands through the command_search/command_run
// facade instead of raw flags.
var unsafeMCPMirrorFlags = map[string]struct{}{
	"config":  {},
	"deliver": {},
	"group":   {},
	"profile": {},
}

// Mirror only command-local (non-inherited) flags. Root/global persistent
// flags (--agent, --json, output formatting,
// confirmation, ops knobs) were re-declared on every one of ~68 mirror tools,
// costing ~80% of the cobratree token surface for zero agent value (the MCP
// layer injects --agent out-of-band; see runMirroredInProcess). One shared
// enumerator drives BOTH schema exposure and the validation allowlist so they
// can never diverge, preserving the argument-safety guard.
//
// Dropping all inherited globals also dropped the write-safety gate flags. But
// --agent injection does NOT imply --yes (root.go:
// "does NOT auto-apply writes"), and the apply gate is `Yes && !DryRun`
// (mutation.ResolveMode), so stripping them made every cobra-only mutation
// workflow (items enrich, duplicates resolve, tags audit fix, …) preview-only
// over MCP — a regression vs. the pre-F-plain surface. This is the F-surgical
// design (Oracle's original pick): the write-safety gate flags stay reachable
// for MUTATING commands only (read-only commands never need them). On the
// default facade surface these add zero standing tokens (they appear only in
// on-demand command_search detail), and the single-enumerator invariant keeps
// validation==exposure intact.
var writeGatingMCPFlags = []string{
	"yes",
	"dry-run",
	"allow-destructive",
	// Same category as allow-destructive: an explicit mutation safety
	// override. The stored-upload refusal names it in its remediation, so an
	// agent that cannot pass it is told to do something the surface rejects.
	"allow-zotero-cloud",
	"max-changes",
	"continue-on-error",
	"max-failures",
}

const inheritedMirrorFlagsAnnotation = "mcp:inherited-flags"

func visitSafeMirrorFlags(cmd *cobra.Command, visit func(*pflag.Flag)) {
	seen := map[string]struct{}{}
	emit := func(flag *pflag.Flag) {
		if flag == nil || flag.Hidden || flag.Deprecated != "" {
			return
		}
		if _, unsafe := unsafeMCPMirrorFlags[flag.Name]; unsafe {
			return
		}
		if _, ok := seen[flag.Name]; ok {
			return
		}
		seen[flag.Name] = struct{}{}
		visit(flag)
	}
	cmd.NonInheritedFlags().VisitAll(emit)
	// Keep the write-safety gate flags reachable for mutating commands so applies
	// remain possible through the MCP surface. A read-only command that writes
	// local files (WritesFilesAnnotation) keeps only --dry-run: a preview is
	// the one gate that applies to a file writer, and an agent must be able to
	// ask for it.
	switch {
	case !isMCPReadOnly(cmd):
		for _, name := range writeGatingMCPFlags {
			if flag := cmd.InheritedFlags().Lookup(name); flag != nil {
				emit(flag)
			}
		}
	case writesFiles(cmd):
		emit(cmd.InheritedFlags().Lookup("dry-run"))
	}
	// A command can opt specific inherited selectors back in. Capability route
	// commands use this for --via and --connector-target. Compiled annotations
	// remain subject to the same hidden, deprecated, and unsafe checks as every
	// other mirrored flag.
	for _, name := range strings.Split(cmd.Annotations[inheritedMirrorFlagsAnnotation], ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		emit(cmd.InheritedFlags().Lookup(name))
	}
}

// safeFlagNames maps every flag the mirror exposes for cmd to its pflag type,
// so argument validation can check each value's JSON type against the flag.
func safeFlagNames(cmd *cobra.Command) map[string]string {
	names := map[string]string{}
	visitSafeMirrorFlags(cmd, func(flag *pflag.Flag) {
		names[flag.Name] = flag.Value.Type()
	})
	return names
}

func safeToolOptionsForFlags(cmd *cobra.Command) []mcplib.ToolOption {
	var opts []mcplib.ToolOption
	visitSafeMirrorFlags(cmd, func(flag *pflag.Flag) {
		opts = append(opts, toolOptionForFlag(flag))
	})
	return opts
}

// Validate MCP-supplied arguments before the generated in-process handler
// converts them back to Cobra CLI flags.
func safeInProcessHandler(rootFactory func() *cobra.Command, commandPath []string, allowedFlags map[string]string) server.ToolHandlerFunc {
	inner := inProcessHandler(rootFactory, commandPath)
	return func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		callArgs := req.GetArguments()
		if err := validateMirrorArguments(callArgs, allowedFlags); err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		positionalPath, err := positionalPathForArgs(commandPath, callArgs)
		if err != nil {
			return mcplib.NewToolResultError(err.Error()), nil
		}
		if len(positionalPath) > len(commandPath) {
			root, err := orchestrationRoot(ctx, rootFactory)
			if err != nil {
				return mcplib.NewToolResultError(err.Error()), nil
			}
			if err := positionalBindingError(root, commandPath, positionalPath); err != nil {
				return mcplib.NewToolResultError(err.Error()), nil
			}
		}
		return inner(ctx, req)
	}
}

// Reject hidden globals, unknown schema parameters, and raw flag tokens in
// positional args.
func validateMirrorArguments(args map[string]any, allowedFlags map[string]string) error {
	for name := range unsafeMCPMirrorFlags {
		if _, ok := args[name]; ok {
			return fmt.Errorf("MCP command mirror does not expose --%s; configure it on the MCP server instead", name)
		}
	}
	for name := range args {
		if name == "args" {
			continue
		}
		flagType, ok := allowedFlags[name]
		if !ok {
			return fmt.Errorf("MCP command mirror does not expose --%s for this command", name)
		}
		if err := validateMirrorFlagValue(name, flagType, args[name]); err != nil {
			return err
		}
	}
	if rawValue, exists := args["args"]; exists && rawValue != nil {
		raw, ok := rawValue.(string)
		if !ok {
			return mirrorArgsTypeError(rawValue)
		}
		tokens, err := splitShellArgs(raw)
		if err != nil {
			return err
		}
		for _, token := range tokens {
			if strings.HasPrefix(token, "-") {
				return fmt.Errorf("MCP command mirror args accepts positional arguments only; raw flag %q is not allowed", token)
			}
		}
	}
	return nil
}

// validateMirrorFlagValue refuses a flag value whose JSON type does not match
// the Cobra flag it targets. The generated schema already declares these
// types, but command_run and workflow_submit accept free-form flag objects, and
// a mismatched value is a malformed call, not something to coerce: a string
// aimed at a bool flag must never reach argv. A nil value means "absent".
func validateMirrorFlagValue(name, flagType string, value any) error {
	if value == nil {
		return nil
	}
	mismatch := func(want string) error {
		return fmt.Errorf("MCP command mirror flag --%s expects %s, got %T", name, want, value)
	}
	switch flagType {
	case "bool":
		if _, ok := value.(bool); !ok {
			return mismatch("a boolean")
		}
	case "int", "int8", "int16", "int32", "int64",
		"uint", "uint8", "uint16", "uint32", "uint64", "count":
		n, ok := value.(float64)
		if !ok {
			return mismatch("an integer")
		}
		if n != math.Trunc(n) || math.IsInf(n, 0) {
			return fmt.Errorf("MCP command mirror flag --%s expects an integer, got %v", name, n)
		}
	case "float32", "float64":
		if _, ok := value.(float64); !ok {
			return mismatch("a number")
		}
	case "stringSlice", "stringArray":
		switch tv := value.(type) {
		case string:
		case []any:
			// pflag drops an empty stringSlice element. Losing every name
			// would turn an explicit empty sync selection into the default set.
			if flagType == "stringSlice" && len(tv) == 0 {
				return fmt.Errorf("MCP command mirror flag --%s requires a non-empty array", name)
			}
			for _, item := range tv {
				if flagType == "stringSlice" && item == "" {
					return fmt.Errorf("MCP command mirror flag --%s does not accept empty array entries", name)
				}
				if _, ok := item.(string); !ok {
					return fmt.Errorf("MCP command mirror flag --%s expects an array of strings, got item %T", name, item)
				}
			}
		default:
			return mismatch("a string or an array of strings")
		}
	default:
		if _, ok := value.(string); !ok {
			return mismatch("a string")
		}
	}
	return nil
}
