// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cobratree

import (
	"strings"

	"github.com/spf13/cobra"
)

const (
	HiddenAnnotation = "mcp:hidden"
	// ReadOnlyAnnotation, when set on a Cobra command to "true"/"1"/"yes",
	// causes the runtime walker to register the resulting MCP tool with
	// readOnlyHint=true, unless WritesFilesAnnotation is also set. Use for
	// novel CLI commands that don't mutate external state — read-only API
	// queries, local cache reads, etc.
	// Without it, hosts like Claude Desktop default to "could write or
	// delete" and demand permission per call.
	ReadOnlyAnnotation = "mcp:read-only"
	// WritesFilesAnnotation, when set to "true"/"1"/"yes", marks a command
	// that may create, replace, or delete local files: an output path the
	// user names, a baseline, or the demo sandbox. ReadOnlyAnnotation keeps
	// its in-repo meaning (the command does not change the library), but the
	// MCP spec's readOnlyHint means "does not modify its environment", so a
	// file writer is never advertised readOnlyHint=true and is advertised
	// destructiveHint=true because it can replace or delete an existing file.
	WritesFilesAnnotation = "mcp:writes-files"
)

type commandKind int

const (
	commandNovel commandKind = iota
	commandFramework
	commandHidden
)

// frameworkCommands are CLI commands, keyed by full command path (root name
// stripped, e.g. "search" but not "annotations search"), that the walker
// should skip when mirroring the Cobra tree. Matching the full path keeps a
// nested command that merely shares a leaf name with a framework command
// (`annotations search` vs. the top-level `search`) exposed. Two cases qualify:
//
//  1. A framework tool already covers the same capability (its schema is
//     strictly better than a shell-out). Examples: `sql`, `search`,
//     `context`/`about`/`agent-context`.
//  2. The command is non-functional via MCP (interactive setup, shell-only
//     ergonomics, trivial introspection, local-only feedback). Examples:
//     `auth`, `completion`, `doctor`, `version`, `feedback`, `profile`,
//     `which`, `help`.
//
// `api` is listed for neither reason: no such command exists in the tree now
// that ADR-0003 retired the typed endpoint tools. The entry stays as a guard so
// a raw endpoint passthrough, if one is ever added, is not mirrored: it would
// run arbitrary requests outside the per-command safe-flag allowlist and the
// write gates. Endpoint-shaped work goes through the CLI commands that wrap the
// endpoint, via command_search/command_run.
//
// Commands that DO have agent value — `sync` (populates the store that `sql`
// and `search` query), `stale`/`orphans`/`reconcile`/`load` (store
// diagnostics), `export`/`import` (data movement), safe `workflow`
// subcommands (compound operations), `analytics` (aggregations) — must NOT be
// in this list. The arbitrary-argument local-file `workflow run` command is
// separately annotated `mcp:hidden`.
// Excluding `sync` while exposing `sql` is a broken contract because the typed
// `sql` tool returns empty results until something populates the store. See
// dev/mcp-contracts.md "MCP Surface" and dev/adr/0001-mcp-command-surface.md for the principle.
//
// Adding a new generator-emitted command means deciding which of the two
// cases above applies. When in doubt, leave it out — the walker registers
// any user-facing command as a shell-out tool, and the cost of a slightly
// underused tool is much smaller than the cost of a broken contract like
// `sql` without `sync`.
var frameworkCommands = map[string]bool{
	"about":         true,
	"agent-context": true,
	"api":           true,
	"auth":          true,
	"completion":    true,
	"doctor":        true,
	"feedback":      true,
	"help":          true,
	"profile":       true,
	"search":        true,
	"sql":           true,
	"version":       true,
	"which":         true,
	// tail is a long-running streaming command that emits through
	// cmd.OutOrStdout() and never returns under --follow; it cannot run in-process
	// as a request/response MCP tool, so exclude it from the mirror.
	"tail": true,
	// watch runs periodic incremental sync cycles
	// and blocks (same shape as tail); it cannot serve as a request/response MCP
	// tool, so exclude it from the mirror.
	"watch": true,
}

func classify(cmd *cobra.Command) commandKind {
	if cmd == nil || cmd.Hidden || isMCPHidden(cmd) {
		return commandHidden
	}
	if frameworkCommands[relativeCommandPath(cmd)] {
		return commandFramework
	}
	return commandNovel
}

// relativeCommandPath returns the space-separated command path with the root
// command's name removed, the same key form the capability registry uses.
func relativeCommandPath(cmd *cobra.Command) string {
	path := cmd.CommandPath()
	if root := cmd.Root(); root != cmd {
		path = strings.TrimPrefix(path, root.Name()+" ")
	}
	return path
}

func isMCPHidden(cmd *cobra.Command) bool {
	return annotationIsTrue(cmd, HiddenAnnotation)
}

func isMCPReadOnly(cmd *cobra.Command) bool {
	return annotationIsTrue(cmd, ReadOnlyAnnotation)
}

func writesFiles(cmd *cobra.Command) bool {
	return annotationIsTrue(cmd, WritesFilesAnnotation)
}

func annotationIsTrue(cmd *cobra.Command, key string) bool {
	if cmd == nil || cmd.Annotations == nil {
		return false
	}
	v := strings.ToLower(strings.TrimSpace(cmd.Annotations[key]))
	return v == "true" || v == "1" || v == "yes"
}
