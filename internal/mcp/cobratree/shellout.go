// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cobratree

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"

	"zotio/internal/cli"
	"zotio/internal/mcp/bound"
)

// mirroredCommandSlot serializes in-process mirrored command execution. It is
// a one-deep channel rather than a sync.Mutex because acquisition must honor
// context cancellation, and the only way to wait on a mutex is to block a
// goroutine. The mutex version parked one goroutine per waiter plus a second
// one per cancelled waiter to absorb the eventual lock hand-off, so a burst of
// MCP callers that time out while a long import held the lock leaked two
// goroutines each until the holder finished.
var mirroredCommandSlot = make(chan struct{}, 1)

// acquireMirroredSlot takes the mirrored-command slot, honoring context
// cancellation. Cancellation is O(1) and spawns nothing: the caller simply
// stops selecting on the send.
func acquireMirroredSlot(ctx context.Context) error {
	if ctx == nil {
		mirroredCommandSlot <- struct{}{}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case mirroredCommandSlot <- struct{}{}:
		// A select with two ready cases picks at random, so re-check: a caller
		// cancelled while waiting must not proceed to run the command.
		if err := ctx.Err(); err != nil {
			releaseMirroredSlot()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func releaseMirroredSlot() {
	<-mirroredCommandSlot
}

const maxMirroredErrorBytes = 4096

// StateGuard snapshots process-global CLI state before mirrored command
// execution and returns a function that restores it. The MCP package sets it
// to avoid an import cycle with the CLI package.
var StateGuard func() (restore func())

// inProcessHandler runs a mirrored Cobra command in-process via the shared
// runMirroredInProcess core, so the MCP server works without a companion zotio
// binary on PATH.
func inProcessHandler(rootFactory func() *cobra.Command, commandPath []string) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
		return runMirroredInProcess(ctx, rootFactory, commandPath, req.GetArguments()), nil
	}
}

// runMirroredInProcess builds a fresh command tree (cobra.Command state is
// single-use) and runs the mirrored command in-process. Inject --agent (when
// the root defines it) so mirror tools always return
// structured, non-interactive output regardless of which flags the MCP schema
// exposes. This is the out-of-band mechanism that lets the schema drop
// --agent/--json and the other global formatting/confirmation flags. Shared by
// the command mirror (inProcessHandler) and the orchestration facade (command_run).
func runMirroredInProcess(ctx context.Context, rootFactory func() *cobra.Command, commandPath []string, args map[string]any) (result *mcplib.CallToolResult) {
	var positionals []string
	if rawArgs, exists := args["args"]; exists && rawArgs != nil {
		text, ok := rawArgs.(string)
		if !ok {
			return mcplib.NewToolResultError(mirrorArgsTypeError(rawArgs).Error())
		}
		var err error
		if positionals, err = splitShellArgs(text); err != nil {
			return mcplib.NewToolResultError(err.Error())
		}
	}
	return runMirroredWithPositionals(ctx, rootFactory, commandPath, args, positionals)
}

// runMirroredWithPositionals preserves internally generated positional arguments
// as argv elements instead of interpreting filesystem paths as shell input.
func runMirroredWithPositionals(ctx context.Context, rootFactory func() *cobra.Command, commandPath []string, args map[string]any, positionals []string) (result *mcplib.CallToolResult) {
	// CLI package state (notably the group-selected local DB/API prefix) is still
	// process-global. Serialize the
	// in-process mirror so concurrent HTTP MCP requests cannot cross-contaminate
	// library scope while commands run.
	if err := acquireMirroredSlot(ctx); err != nil {
		return mcplib.NewToolResultError(err.Error())
	}
	defer releaseMirroredSlot()
	if StateGuard != nil {
		restore := StateGuard()
		defer restore()
	}

	var buf boundedCapture
	defer func() {
		if panicValue := recover(); panicValue != nil {
			result = mcplib.NewToolResultError(mirroredErrorText(&buf, fmt.Sprintf("panic: %v", panicValue)))
		}
	}()

	root := rootFactory()
	if root == nil {
		return mcplib.NewToolResultError("failed to build command tree")
	}
	finalArgs := append([]string{}, commandPath...)
	if root.PersistentFlags().Lookup("agent") != nil || root.Flags().Lookup("agent") != nil {
		finalArgs = append(finalArgs, "--agent")
	}
	finalArgs = append(finalArgs, cliArgsFromMCP(args)...)
	finalArgs = append(finalArgs, positionals...)
	root.SetOut(&buf)
	root.SetErr(&buf)
	// Bind input as well as output. Cobra's InOrStdin falls back to os.Stdin,
	// which under a stdio MCP server IS the JSON-RPC transport: a mirrored
	// --stdin command would block on an uncancellable read of the protocol
	// stream, hold the command slot forever, and swallow bytes meant for the
	// decoder. An empty reader makes such a command fail fast on its own
	// input validation instead.
	root.SetIn(strings.NewReader(""))
	root.SetArgs(finalArgs)
	// cli.ExecuteRootInProcess, not root.ExecuteContext: mirrored args are
	// arbitrary and may include the global --deliver, whose spool is opened
	// during flag handling and closed only by that wrapper. A bare Cobra tree
	// (the tests' echo root) allocates nothing, so the wrapper is a plain
	// execution for it.
	if err := cli.ExecuteRootInProcess(ctx, root); err != nil {
		return mcplib.NewToolResultError(mirroredErrorText(&buf, err.Error()))
	}
	// The capture retains only the transport cap, while the formatter reserves
	// enough room for opaque-data framing. JSON is classified before a
	// truncation preview can make opaque data look structured.
	return mcplib.NewToolResultText(bound.LibraryTextCapture(buf.String(), buf.Total(), bound.MaxBytes))
}

// mirrorArgsTypeError reports a non-string positional-args value. The mirror
// schema declares args as a string, and Cobra positionals are strings, so a
// numeric, boolean, array, or object value is a malformed call, not a value
// to coerce: coercing only some shapes (numbers) while guessing at others
// (arrays, objects) would accept different malformed calls differently. The
// workflow_submit surface already refuses non-string args the same way, so
// the mirror, the facade, and workflow stay identical per ADR-0001.
func mirrorArgsTypeError(v any) error {
	return fmt.Errorf("MCP command mirror args must be a string of positional arguments, got %T", v)
}

// mirroredErrorText keeps a failing command's library output inside the same
// bounded, nonce-delimited transport boundary as its successful output, while
// leaving the command failure outside the data block.
func mirroredErrorText(buf *boundedCapture, detail string) string {
	suffix := "\n" + bound.NeutralizeControls(detail)
	if len(suffix) > maxMirroredErrorBytes {
		end := maxMirroredErrorBytes - len("...")
		for end > 0 && !utf8.RuneStart(suffix[end]) {
			end--
		}
		suffix = suffix[:end] + "..."
	}
	return bound.LibraryTextCapture(buf.String(), buf.Total(), bound.MaxBytes-len(suffix)) + suffix
}

// cliArgsFromMCP renders MCP flag values as argv. Every flag becomes ONE
// "--name=value" token, so a value can never be split off and reparsed as a
// separate flag: pflag does not consume the following token for a bool flag,
// and a "--name value" pair would let a value like "--deliver=..." escape the
// allowlist. An explicit empty string stays "--name=" so it reaches Cobra's own
// validation instead of silently meaning "omitted". A nil value is absent.
func cliArgsFromMCP(args map[string]any) []string {
	keys := make([]string, 0, len(args))
	for k := range args {
		if k != "args" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	var out []string
	for _, k := range keys {
		v := args[k]
		switch tv := v.(type) {
		case bool:
			if tv {
				out = append(out, "--"+k)
			} else {
				out = append(out, "--"+k+"=false")
			}
		case float64:
			out = append(out, "--"+k+"="+strconv.FormatFloat(tv, 'f', -1, 64))
		case string:
			out = append(out, "--"+k+"="+tv)
		case []any:
			for _, item := range tv {
				out = append(out, "--"+k+"="+fmt.Sprintf("%v", item))
			}
		default:
			if v != nil {
				out = append(out, "--"+k+"="+fmt.Sprintf("%v", v))
			}
		}
	}
	return out
}

// splitShellArgs whitespace-splits with shell-safe double- and single-quoted
// token preservation and backslash escapes. An unclosed quote is refused, as a
// shell refuses it: dropping it would turn "Alzheimer's" into the name of a
// different tag and act on that one.
func splitShellArgs(s string) ([]string, error) {
	var tokens []string
	var cur []rune
	inSingleQuote := false
	inDoubleQuote := false
	escaped := false
	hasToken := false

	for _, r := range s {
		switch {
		case escaped:
			// As in a shell, a backslash in double quotes is literal unless it
			// escapes one of these: "C:\papers\a.pdf" keeps its separators.
			if inDoubleQuote && !strings.ContainsRune("\"\\$`\n", r) {
				cur = append(cur, '\\')
			}
			cur = append(cur, r)
			hasToken = true
			escaped = false
		case r == '\\' && !inSingleQuote:
			escaped = true
			hasToken = true
		case r == '\'' && !inDoubleQuote:
			inSingleQuote = !inSingleQuote
			hasToken = true
		case r == '"' && !inSingleQuote:
			inDoubleQuote = !inDoubleQuote
			hasToken = true
		case (r == ' ' || r == '\t' || r == '\n' || r == '\r') && !inSingleQuote && !inDoubleQuote:
			if hasToken {
				tokens = append(tokens, string(cur))
				cur = cur[:0]
				hasToken = false
			}
		default:
			cur = append(cur, r)
			hasToken = true
		}
	}
	if inSingleQuote || inDoubleQuote {
		return nil, fmt.Errorf("args has an unclosed quote: %q; args follows shell quoting, so put a value that contains an apostrophe in double quotes", s)
	}
	if escaped {
		cur = append(cur, '\\')
	}
	if hasToken {
		tokens = append(tokens, string(cur))
	}
	return tokens, nil
}
