// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cobratree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"
)

// holdMirroredSlot takes the mirrored-command slot for the duration of the
// test, the way a long-running import holds it in production.
func holdMirroredSlot(t *testing.T) {
	t.Helper()
	if err := acquireMirroredSlot(context.Background()); err != nil {
		t.Fatalf("acquireMirroredSlot: %v", err)
	}
	t.Cleanup(releaseMirroredSlot)
}

func TestAcquireMirroredSlotRespectsCancelledContext(t *testing.T) {
	holdMirroredSlot(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	err := acquireMirroredSlot(ctx)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("acquireMirroredSlot with cancelled context should return error, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("acquireMirroredSlot error = %v, want context.Canceled", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("acquireMirroredSlot took %v, should return promptly when context already cancelled", elapsed)
	}
}

func TestRunMirroredInProcessRespectsCancelledContextWhileLocked(t *testing.T) {
	holdMirroredSlot(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	result := runMirroredInProcess(ctx, func() *cobra.Command { return nil }, nil, nil)
	elapsed := time.Since(start)

	if result == nil || !result.IsError {
		t.Fatalf("runMirroredInProcess with cancelled context should return error result")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("runMirroredInProcess took %v, should return promptly when context cancelled", elapsed)
	}
}

func TestOrchestrationRootRespectsCancellation(t *testing.T) {
	holdMirroredSlot(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	root, err := orchestrationRoot(ctx, func() *cobra.Command { return &cobra.Command{Use: "zotio"} })
	if err == nil {
		t.Fatalf("orchestrationRoot with cancelled context should return error")
	}
	if root != nil {
		t.Fatalf("orchestrationRoot should return nil root on cancel, got %v", root)
	}
}

// Signal when the handler enters the slot select, before cancelling its request.
type slotWaitContext struct {
	context.Context
	waiting chan struct{}
}

func (ctx slotWaitContext) Done() <-chan struct{} {
	close(ctx.waiting)
	return ctx.Context.Done()
}

func TestMCPPreflightCancelsWhileCommandSlotIsHeld(t *testing.T) {
	holdMirroredSlot(t)
	for _, tc := range []struct {
		name    string
		handler func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error)
		args    map[string]any
	}{
		{"mirror", safeInProcessHandler(workflowSubmitTestRoot, []string{"inspect"}, nil),
			map[string]any{"args": "POSITIONAL"}},
		{"workflow", workflowSubmitHandler(workflowSubmitTestRoot),
			map[string]any{"steps": []any{map[string]any{"command": "inspect", "args": "POSITIONAL"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			waiting := make(chan struct{})
			done := make(chan string, 1)
			go func() {
				res, err := tc.handler(slotWaitContext{ctx, waiting}, workflowSubmitRequest(tc.args))
				switch {
				case err != nil:
					done <- err.Error()
				case res != nil && res.IsError:
					done <- workflowSubmitResText(res)
				default:
					done <- ""
				}
			}()
			select {
			case <-waiting:
			case <-time.After(time.Second):
				t.Fatal("handler did not wait for the command slot with the request context")
			}
			cancel()
			select {
			case got := <-done:
				if got != context.Canceled.Error() {
					t.Fatalf("handler error = %q, want cancellation", got)
				}
			case <-time.After(time.Second):
				t.Fatal("cancelled handler did not return while the command slot was held")
			}
		})
	}
}

func TestCancelledContextDoesNotWaitForSlot(t *testing.T) {
	holdMirroredSlot(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- acquireMirroredSlot(ctx)
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("acquireMirroredSlot should return context error when waiting and context expires")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("acquireMirroredSlot did not return within timeout - still blocking on the slot")
	}
}

// TestCancelledAcquisitionsLeaveNoGoroutines pins the property the mutex
// version could not have: a caller that gives up while the slot is held must
// leave nothing behind. The mutex version parked a waiter goroutine per caller
// plus a hand-off goroutine per cancellation, all of which survived until the
// holder released — minutes, for a large import or sync.
func TestCancelledAcquisitionsLeaveNoGoroutines(t *testing.T) {
	holdMirroredSlot(t)

	const callers = 100
	baseline := runtime.NumGoroutine()

	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
			defer cancel()
			if err := acquireMirroredSlot(ctx); err == nil {
				t.Error("acquireMirroredSlot succeeded while the slot was held")
				releaseMirroredSlot()
			}
		}()
	}
	wg.Wait()

	// The slot is still held, so a leaked waiter would still be parked on it.
	// Poll briefly: the callers' own goroutines are torn down asynchronously.
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > baseline && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if leaked := runtime.NumGoroutine() - baseline; leaked > 0 {
		t.Fatalf("%d goroutine(s) still parked after %d cancelled acquisitions", leaked, callers)
	}
}

func TestCLIArgsFromMCPEmitsSingleTokensAndKeepsEmptyStrings(t *testing.T) {
	args := map[string]any{
		"limit": 5.0,
		"via":   "",
		"name":  "--deliver=x",
		"skip":  nil,
	}
	want := []string{"--limit=5", "--name=--deliver=x", "--via="}
	if got := cliArgsFromMCP(args); !reflect.DeepEqual(got, want) {
		t.Fatalf("cliArgsFromMCP() = %#v, want %#v", got, want)
	}
}

func TestCLIArgsFromMCPRepeatsArrayFlagsAndPreservesFalse(t *testing.T) {
	args := map[string]any{
		"enabled": false,
		"tag":     []any{"comma,value", "two words", ""},
	}

	want := []string{
		"--enabled=false",
		"--tag=comma,value",
		"--tag=two words",
		"--tag=",
	}
	if got := cliArgsFromMCP(args); !reflect.DeepEqual(got, want) {
		t.Fatalf("cliArgsFromMCP() = %#v, want %#v", got, want)
	}
}

func TestSplitShellArgsSupportsMixedQuotingAndEscapes(t *testing.T) {
	input := `plain "double quoted" 'single quoted' a\ b pre" two"post "mix\"quote" 'literal\slash' "" ''`
	want := []string{
		"plain",
		"double quoted",
		"single quoted",
		"a b",
		"pre twopost",
		`mix"quote`,
		`literal\slash`,
		"",
		"",
	}
	got, err := splitShellArgs(input)
	if err != nil {
		t.Fatalf("splitShellArgs(%q): %v", input, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("splitShellArgs(%q) = %#v, want %#v", input, got, want)
	}

	lines := "KEYAAAA2\r\nKEYAAAA3\n\"two\nlines\""
	got, err = splitShellArgs(lines)
	if want := []string{"KEYAAAA2", "KEYAAAA3", "two\nlines"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("splitShellArgs(%q) = %#v, %v, want %#v", lines, got, err, want)
	}
}

// An apostrophe opens a quote. Dropping an unclosed one would run the command
// on a different name ("Alzheimers"), so every surface refuses the call.
func TestMCPSurfacesRefuseUnclosedQuoteInArgs(t *testing.T) {
	var called bool
	rootFactory := func() *cobra.Command { return nonStringArgsEchoRoot(&called) }
	workflowStep := map[string]any{"command": "echo", "args": "Alzheimer's"}
	for name, call := range map[string]struct {
		handler server.ToolHandlerFunc
		args    map[string]any
	}{
		"mirror":          {safeInProcessHandler(rootFactory, []string{"echo"}, nil), map[string]any{"args": "Alzheimer's"}},
		"command_run":     {commandRunHandler(rootFactory), map[string]any{"name": "echo", "args": `say "hi`}},
		"workflow_submit": {workflowSubmitHandler(rootFactory), map[string]any{"steps": []any{workflowStep}}},
	} {
		t.Run(name, func(t *testing.T) {
			called = false
			res, err := call.handler(context.Background(), mcplib.CallToolRequest{Params: mcplib.CallToolParams{Arguments: call.args}})
			if err != nil {
				t.Fatalf("handler error: %v", err)
			}
			if !res.IsError || called {
				t.Fatalf("isError = %v, command ran = %v; want a refusal before the command runs", res.IsError, called)
			}
			if text := toolResultText(t, res); !strings.Contains(text, "unclosed quote") {
				t.Fatalf("error result = %q, want it to name the unclosed quote", text)
			}
		})
	}
}

// nonStringArgsEchoRoot records whether the command body ran, proving a
// refused call never reaches Cobra.
func nonStringArgsEchoRoot(called *bool) *cobra.Command {
	root := &cobra.Command{Use: "zotio", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(&cobra.Command{
		Use: "echo",
		RunE: func(cmd *cobra.Command, args []string) error {
			*called = true
			fmt.Fprint(cmd.OutOrStdout(), "echoed")
			return nil
		},
	})
	return root
}

// A numeric or boolean positional argument must be refused with a clear
// error, never dropped silently: the old core ran the command with no
// positionals and reported only the command's result.
func TestRunMirroredInProcessRefusesNonStringPositionalArgs(t *testing.T) {
	for name, value := range map[string]any{
		"numeric": float64(123),
		"boolean": true,
		"array":   []any{"KEY1"},
	} {
		t.Run(name, func(t *testing.T) {
			var called bool
			res := runMirroredInProcess(context.Background(), func() *cobra.Command {
				return nonStringArgsEchoRoot(&called)
			}, []string{"echo"}, map[string]any{"args": value})
			if res == nil || !res.IsError {
				t.Fatalf("runMirroredInProcess with %T args = %+v, want error tool result", value, res)
			}
			if called {
				t.Fatalf("refused call with %T args still executed the command", value)
			}
			if text := toolResultText(t, res); !strings.Contains(text, "must be a string") {
				t.Fatalf("error result = %q, want it to name the string contract", text)
			}
		})
	}
}

// A stdio MCP server hands os.Stdin to the JSON-RPC decoder. A mirrored command
// that reads its input must see an empty reader, not that stream: reading the
// transport would block until the client disconnects (the pipe's writer stays
// open here, like a live client), pin the mirrored-command slot, and eat
// protocol bytes.
func TestRunMirroredInProcessDoesNotReadProcessStdin(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	if _, err := pw.WriteString(`{"jsonrpc":"2.0","method":"ping"}` + "\n"); err != nil {
		t.Fatalf("write transport bytes: %v", err)
	}
	origStdin := os.Stdin
	os.Stdin = pr
	t.Cleanup(func() {
		os.Stdin = origStdin
		pw.Close()
		pr.Close()
	})

	rootFactory := func() *cobra.Command {
		root := &cobra.Command{Use: "zotio", SilenceUsage: true, SilenceErrors: true}
		root.AddCommand(&cobra.Command{
			Use: "slurp",
			RunE: func(cmd *cobra.Command, _ []string) error {
				data, err := io.ReadAll(cmd.InOrStdin())
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "read:%d", len(data))
				return nil
			},
		})
		return root
	}

	done := make(chan *mcplib.CallToolResult, 1)
	go func() {
		done <- runMirroredInProcess(context.Background(), rootFactory, []string{"slurp"}, nil)
	}()
	select {
	case res := <-done:
		if res == nil || res.IsError {
			t.Fatalf("result = %+v, want success", res)
		}
		if got := toolResultText(t, res); !strings.Contains(got, "read:0") {
			t.Fatalf("command read %q, want an empty input (read:0)", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("mirrored command blocked reading the process stdin")
	}

	// The slot must be free for the next call.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := acquireMirroredSlot(ctx); err != nil {
		t.Fatalf("mirrored-command slot still held after the call: %v", err)
	}
	releaseMirroredSlot()
}

func TestSplitShellArgsKeepsWindowsPathInDoubleQuotes(t *testing.T) {
	got, err := splitShellArgs(`import pdf "C:\papers\new one.pdf" "say \"hi\" \\ now"`)
	want := []string{"import", "pdf", `C:\papers\new one.pdf`, `say "hi" \ now`}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("splitShellArgs = %q, %v; want %q", got, err, want)
	}
}
