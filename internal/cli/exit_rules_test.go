// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"testing"

	"zotio/internal/mutation"
)

func TestInterruptedErr(t *testing.T) {
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithTimeout(context.Background(), 0)
	defer cancelExpired()
	canceled := fmt.Errorf("GET /items: %w", context.Canceled)

	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want int
	}{
		{"upstream", stopped, apiErr(canceled), exitInterrupted},
		{"untyped", stopped, canceled, exitInterrupted},
		{"rendered", stopped, markRendered(canceled), exitInterrupted},
		{"partial write", stopped, degradedErr(canceled), 13},
		{"unrecorded write", stopped, preconditionErr(canceled), 9},
		{"earlier failure", stopped, apiErr(errors.New("HTTP 500")), 5},
		{"internal cancellation", context.Background(), apiErr(canceled), 5},
		{"timeout", expired, apiErr(canceled), 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := interruptedErr(tc.ctx, tc.err)
			if got := ExitCode(err); got != tc.want {
				t.Errorf("exit = %d, want %d", got, tc.want)
			}
			if err.Error() != tc.err.Error() {
				t.Errorf("message = %q, want %q", err, tc.err)
			}
		})
	}
	if err := interruptedErr(stopped, nil); err != nil {
		t.Errorf("a run that finished = %v, want nil", err)
	}
	if obj := errorJSONObject(interruptedErr(stopped, apiErr(canceled))); obj["kind"] != "interrupted" || obj["code"] != exitInterrupted {
		t.Errorf("JSON error = %v, want kind interrupted and code 130", obj)
	}
}

func TestFanoutStoppedByUserIsInterrupted(t *testing.T) {
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	libs := make([]fanoutLibrary, 3)
	cut := interruptedErr(stopped, apiErr(context.Canceled))
	if got := ExitCode(fanoutExitStatus(libs, []error{authErr(errors.New("no key")), cut})); got != exitInterrupted {
		t.Errorf("exit = %d, want %d", got, exitInterrupted)
	}
}

// The last write of a run can fail because the run was stopped. The error must
// name that, and a part that landed must still read as partial.
func TestStoppedLastWriteKeepsItsCause(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first string
		want  int
	}{
		{"nothing landed", "", exitInterrupted},
		{"part landed", "applied", 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			change := []mutation.Change{{Field: "title", Add: "x"}}
			var ops []mutation.Op
			if tc.first != "" {
				ops = append(ops, mutation.Op{ID: "a", Key: "ABCD2345", Kind: "item_update", Changes: change,
					Apply: func() (string, any, error) { return tc.first, nil, nil }})
			}
			ops = append(ops, mutation.Op{ID: "b", Key: "BCDE2345", Kind: "item_update", Changes: change,
				Apply: func() (string, any, error) { cancel(); return "failed", nil, ctx.Err() }})
			env, err := mutation.Run(mutation.Options{Yes: true, MaxChanges: 5, Context: ctx}, "items.update", ops)
			if !errors.Is(err, context.Canceled) || !errors.Is(err, mutation.ErrIncomplete) {
				t.Fatalf("err = %v, want an incomplete run that names the cancellation", err)
			}
			if got := ExitCode(interruptedErr(ctx, classifyMutationErr(env, err))); got != tc.want {
				t.Errorf("exit = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestMissingInputFileIsUsageError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	runDemoCmd(t)
	t.Setenv(demoEnvVar, "1")
	missing := filepath.Join(t.TempDir(), "missing")
	for _, args := range [][]string{
		{"items", "bibcheck", missing + ".tex"},
		{"items", "bibcheck", missing + ".md"},
		{"items", "bibcheck", missing + ".docx"},
		{"items", "bibcheck", missing + ".tex", "--follow-includes"},
		{"items", "delete", "--keys-from", missing},
		{"export", "snapshot", "verify", missing + ".json"},
		{"import", "apply", missing + ".json"},
		{"import", "file", missing + ".ris"},
		{"import", "items", "--input", missing + ".jsonl"},
		{"import", "resolve", missing + ".json"},
		{"import", "scan", missing},
		{"import", "snapshot", missing + ".json"},
		{"vault", "audit", "--vault", missing},
		{"vault", "pull", "--vault", missing},
		{"vault", "push", "--vault", missing},
		{"vault", "resolve", "ABCD2345", "--keep-vault", "--vault", missing},
		{"workflow", "run", missing + ".json"},
		{"tail", "items", "--follow=false", "--workflow", missing + ".json"},
		{"watch", "items", "--once", "--workflow", missing + ".json"},
	} {
		t.Run(args[0]+" "+args[1], func(t *testing.T) {
			if args[0] == "tail" || args[0] == "watch" {
				t.Setenv(demoEnvVar, "") // demo mode refuses these commands first
			}
			_, err := runRootCommandOffline(t, args...)
			if ExitCode(err) != 2 {
				t.Errorf("%v: exit = %d (%v), want 2", args, ExitCode(err), err)
			}
		})
	}
}

// Only absence is a usage error: a file that exists and cannot be read or
// parsed keeps the code it had.
func TestInputFileErrKeepsOtherFailures(t *testing.T) {
	if got := ExitCode(inputFileErr(fmt.Errorf("reading: %w", fs.ErrPermission))); got != 1 {
		t.Errorf("unreadable file: exit = %d, want 1", got)
	}
}

// TestMain points every provider at a closed port.
func TestUnreachableProviderIsUpstreamError(t *testing.T) {
	withBase(t, &enrichCrossRefBase, enrichCrossRefBase) // lets a request reach the closed port
	t.Setenv("HOME", t.TempDir())
	runDemoCmd(t)
	t.Setenv(demoEnvVar, "1")
	for _, args := range [][]string{
		{"import", "doi", "10.1234/abc"},
		{"import", "pmid", "31452104"},
		{"import", "arxiv", "2101.00001"},
		{"import", "isbn", "9780306406157"},
		{"import", "url", "https://doi.org/10.1234/abc"},
		{"import", "monitor", "--query", "x", "--since", "2020-01-01", "--output", filepath.Join(t.TempDir(), "m.json")},
	} {
		t.Run(args[1], func(t *testing.T) {
			_, err := runRootCommandOffline(t, args...)
			if ExitCode(err) != 5 {
				t.Errorf("%v: exit = %d (%v), want 5", args, ExitCode(err), err)
			}
		})
	}
	if got := ExitCode(providerErr(notFoundErr(errors.New("no record")))); got != 3 {
		t.Errorf("not found: exit = %d, want 3", got)
	}
}

func TestAgentContextListsInterruptedCode(t *testing.T) {
	rows := agentContextExitCodes()
	last := rows[len(rows)-1]
	if last.Code != exitInterrupted || last.Kind != "interrupted" {
		data, _ := json.Marshal(last)
		t.Errorf("last exit code row = %s, want 130 interrupted", data)
	}
}
