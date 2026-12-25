// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestWatchRejectsTooShortInterval(t *testing.T) {
	cmd := newWatchCmd(&rootFlags{})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--interval", "1s", "--once"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("watch --interval 1s --once returned nil, want usage error")
	}
	var cliErr *cliError
	if !errors.As(err, &cliErr) || cliErr.code != 2 {
		t.Fatalf("watch --interval 1s --once error = %T %[1]v, want usageErr code 2", err)
	}
	if !strings.Contains(err.Error(), "10s") {
		t.Fatalf("watch --interval 1s --once error = %q, want 10s minimum", err.Error())
	}
}

func TestWatchSyncArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{name: "default resources", want: []string{}},
		{name: "one resource", args: []string{"items"}, want: []string{"--resources", "items"}},
		{name: "multiple resources", args: []string{"items", "collections"}, want: []string{"--resources", "items,collections"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := watchSyncArgs(tt.args)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("watchSyncArgs(%v) = %#v, want %#v", tt.args, got, tt.want)
			}
			if len(tt.args) == 0 && got == nil {
				t.Fatalf("watchSyncArgs(%v) returned nil, want a non-nil empty argv", tt.args)
			}
		})
	}
}

func runWatchOnceTest(t *testing.T, workflowPath string) (string, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `[]`)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("HOME", t.TempDir())

	cmd := newWatchCmd(&rootFlags{timeout: time.Second})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(&bytes.Buffer{})
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	args := []string{"--interval", "10s", "--once"}
	if workflowPath != "" {
		args = append(args, "--workflow", workflowPath)
	}
	cmd.SetArgs(args)

	err := cmd.Execute()
	return stderr.String(), err
}

func TestWatchOnceRunsSingleSyncCycle(t *testing.T) {
	if _, err := runWatchOnceTest(t, ""); err != nil {
		t.Fatalf("watch --interval 10s --once returned error: %v", err)
	}
}

func TestWatchOnceWorkflowPreview(t *testing.T) {
	specPath := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version", "--timeout", "77s"}},
	}})

	stderr, err := runWatchOnceTest(t, specPath)
	if err != nil {
		t.Fatalf("watch --once --workflow returned error: %v; stderr=%s", err, stderr)
	}
	if !strings.Contains(stderr, `workflow preview ok, nothing was applied (use --yes); steps: [{"index":1,"step":"version"`) || strings.Contains(stderr, "77s") {
		t.Fatalf("stderr = %q, want the steps without their arguments", stderr)
	}
}

func TestWatchOnceWorkflowMissingSpecFailsFast(t *testing.T) {
	specPath := filepath.Join(t.TempDir(), "missing-workflow.json")
	_, wantErr := readWorkflowRunSpec(specPath)
	if wantErr == nil {
		t.Fatal("read missing workflow spec returned nil error")
	}

	cmd := newWatchCmd(&rootFlags{})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--once", "--workflow", specPath})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("watch --once --workflow missing spec returned nil error")
	}
	if err.Error() != wantErr.Error() {
		t.Fatalf("watch missing spec error = %q, want %q", err, wantErr)
	}
}

func TestWatchOnceWorkflowFailureFailsCycle(t *testing.T) {
	specPath := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"definitely-not-a-command"}},
	}})

	stderr, err := runWatchOnceTest(t, specPath)
	if err == nil {
		t.Fatalf("watch --once failing workflow returned nil, want workflow error; stderr=%s", stderr)
	}
	if !strings.Contains(stderr, "workflow preview failed:") {
		t.Fatalf("stderr = %q, want workflow failure summary", stderr)
	}
}

func TestTriggeredWorkflowDryRunWinsOverYes(t *testing.T) {
	specPath := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"version"}},
	}})
	cmd := newWatchCmd(&rootFlags{})
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)

	if err := runTriggeredWorkflowE(context.Background(), cmd, "watch", specPath, workflowRunInvocation{Yes: true, DryRun: true}); err != nil {
		t.Fatalf("trigger preview: %v", err)
	}

	if !strings.Contains(stderr.String(), "workflow preview ok") {
		t.Fatalf("trigger stderr = %q, want preview success", stderr.String())
	}
	if _, err := os.Stat(workflowRunCheckpointPath(specPath)); !os.IsNotExist(err) {
		t.Fatalf("checkpoint stat error = %v, want no dry-run checkpoint", err)
	}
}
