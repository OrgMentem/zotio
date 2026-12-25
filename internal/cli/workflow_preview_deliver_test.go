// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
)

func countingWebhook(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	var posts atomic.Int64
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		posts.Add(1)
	}))
	t.Cleanup(hook.Close)
	old := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(old) })
	return hook.URL, &posts
}

// A preview is what the reviewer reads before approving, so no step may
// publish its output there. The applied run delivers.
func TestWorkflowPreviewWithholdsStepDelivery(t *testing.T) {
	hookURL, posts := countingWebhook(t)
	target := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(target, []byte("previous"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Name: "file", Args: []string{"which", "citation", "--deliver", "file:" + target}},
		{Name: "post", Args: []string{"which", "citation", "--deliver=webhook:" + hookURL}},
		{Name: "stdout", Args: []string{"which", "citation", "--deliver", "stdout"}},
		{Name: "plain", Args: []string{"which", "citation"}},
	}})

	report, stderr, err := runWorkflowRunTestCmdAtPath(t, path, false, false)
	if err != nil {
		t.Fatalf("preview: %v; stderr=%s", err, stderr)
	}
	for i, want := range []string{"--deliver file runs only on apply", "--deliver webhook runs only on apply", "", ""} {
		step := report.Steps[i]
		if step.Status != "ok" || step.Reason != want {
			t.Errorf("step %s: status %q reason %q, want ok with reason %q", step.Name, step.Status, step.Reason, want)
		}
		if step.Output == "" || step.Output != report.Steps[3].Output {
			t.Errorf("step %s: output %q, want the same output as without --deliver", step.Name, step.Output)
		}
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "previous" {
		t.Errorf("preview changed the target: %q, %v", got, err)
	}
	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil || len(entries) != 1 {
		t.Errorf("preview left files beside the target: %v, %v", entries, err)
	}
	if n := posts.Load(); n != 0 {
		t.Errorf("preview posted %d times", n)
	}

	report, stderr, err = runWorkflowRunTestCmdAtPath(t, path, true, false)
	if err != nil {
		t.Fatalf("apply: %v; stderr=%s", err, stderr)
	}
	for _, step := range report.Steps {
		if step.Reason != "" {
			t.Errorf("applied step %s has reason %q", step.Name, step.Reason)
		}
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != report.Steps[0].Output {
		t.Errorf("applied delivery = %q, %v; want the step output", got, err)
	}
	if n := posts.Load(); n != 1 {
		t.Errorf("apply posted %d times, want 1", n)
	}
}

// A step that writes runs with --dry-run in a preview; its delivery is
// withheld the same way, while a single --dry-run command still delivers.
func TestWorkflowPreviewWithholdsDeliveryOfDryRunStep(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	target := filepath.Join(t.TempDir(), "plan.json")
	args := []string{"feedback", "synthetic note", "--json", "--deliver", "file:" + target}

	report, stderr, err := runWorkflowRunTestCmd(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Name: "note", Args: args}}})
	if err != nil {
		t.Fatalf("preview: %v; stderr=%s", err, stderr)
	}
	if got := report.Steps[0].Reason; got != "--deliver file runs only on apply" {
		t.Errorf("reason = %q", got)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("preview delivered to %s: %v", target, err)
	}

	root := RootCmd()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs(append(args, "--dry-run"))
	if err := ExecuteRootInProcess(t.Context(), root); err != nil {
		t.Fatalf("single --dry-run command: %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("a single --dry-run command must still deliver: %v", err)
	}
}

// An invalid sink fails the preview as it would fail the applied run.
func TestWorkflowPreviewStillRejectsInvalidDeliverSink(t *testing.T) {
	report, _, err := runWorkflowRunTestCmd(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Args: []string{"which", "citation", "--deliver", "ftp:x"}},
	}})
	if err == nil || !strings.Contains(report.Steps[0].Error, "unknown --deliver scheme") {
		t.Fatalf("err = %v, step = %+v; want the sink refused", err, report.Steps[0])
	}
}

// tail moves its stored cursor past the events it delivered. When a preview
// withholds the delivery, the cursor stays, so the applied run delivers them.
func TestWorkflowPreviewTailStepKeepsUndeliveredEvents(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/deleted") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Last-Modified-Version", "7")
		if r.URL.Query().Get("since") == "7" {
			_, _ = io.WriteString(w, `[]`)
			return
		}
		_, _ = io.WriteString(w, `[{"key":"SYNTH001","version":7}]`)
	}))
	defer api.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", api.URL+"/users/0")
	hookURL, posts := countingWebhook(t)

	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Name: "feed", Args: []string{
		"tail", "items", "--follow=false", "--db", filepath.Join(t.TempDir(), "x.db"), "--deliver", "webhook:" + hookURL,
	}}}})
	for _, apply := range []bool{false, true} {
		report, stderr, err := runWorkflowRunTestCmdAtPath(t, path, apply, false)
		if err != nil {
			t.Fatalf("apply=%v: %v; stderr=%s; report=%+v", apply, err, stderr, report)
		}
		if !strings.Contains(report.Steps[0].Output, "SYNTH001") {
			t.Fatalf("apply=%v: output %q lacks the event", apply, report.Steps[0].Output)
		}
		want := int64(0)
		if apply {
			want = 1
		}
		if n := posts.Load(); n != want {
			t.Fatalf("apply=%v: %d posts, want %d", apply, n, want)
		}
	}
}

// The human report names the withheld delivery on a failed step too: a failed
// gate is when a delivered report matters.
func TestRenderWorkflowRunReportNamesWithheldDelivery(t *testing.T) {
	const reason = "--deliver webhook runs only on apply"
	for _, step := range []workflowRunStepReport{
		{Index: 1, Name: "gate", OK: true, Status: "ok", Reason: reason},
		{Index: 1, Name: "gate", Status: "failed", Error: "gate failed", Reason: reason},
	} {
		cmd := &cobra.Command{}
		var out bytes.Buffer
		cmd.SetOut(&out)
		if err := renderWorkflowRunReport(cmd, &rootFlags{}, workflowRunReport{Mode: workflowRunModePreview, Steps: []workflowRunStepReport{step}}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), reason) || !strings.Contains(out.String(), step.Error) {
			t.Errorf("report %q lacks the reason or the error", out.String())
		}
	}
}
