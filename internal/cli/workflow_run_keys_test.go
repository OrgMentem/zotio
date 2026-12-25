// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zotio/internal/mutation"
)

func writeWorkflowRunRawSpec(t *testing.T, spec string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "workflow.json")
	if err := os.WriteFile(path, []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWorkflowRunRefusesUnknownKeys(t *testing.T) {
	for name, tc := range map[string]struct {
		spec string
		want []string
	}{
		"top level":        {`{"dry_run":true,"steps":[{"args":["version"]}]}`, []string{`top level has unknown key "dry_run"`, "continue_on_error"}},
		"misspelled steps": {`{"step":[{"args":["version"]}]}`, []string{`top level has unknown key "step"`}},
		"step": {`{"steps":[{"name":"a","args":["version"]},{"args":["version"],"if":{"step":"a","is":"failed"}}]}`,
			[]string{`step 2 has unknown key "if"`, "when"}},
		"when":            {`{"steps":[{"name":"a","args":["version"]},{"args":["version"],"when":{"step":"a","is":"ok","not":true}}]}`, []string{`step 2 when has unknown key "not"`}},
		"every key":       {`{"b":1,"a":1,"steps":[{"args":["version"],"c":1}]}`, []string{`top level has unknown key "a", "b"`, `step 1 has unknown key "c"`}},
		"annotation case": {`{"Description":"x","steps":[{"args":["version"]}]}`, []string{`"Description"`}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			path := writeWorkflowRunRawSpec(t, tc.spec)
			for _, yes := range []bool{false, true} {
				report, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Yes: yes})
				if err == nil || ExitCode(err) != 2 || len(report.Steps) != 0 {
					t.Fatalf("yes=%v: report = %+v, err = %v (exit %d), want exit 2 before any step", yes, report, err, ExitCode(err))
				}
				for _, want := range tc.want {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not contain %q", err, want)
					}
				}
			}
			if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
				t.Fatalf("refused run left files beside the spec: %v", entries)
			}
		})
	}
}

func TestWorkflowRunAcceptsKnownAndAnnotationKeys(t *testing.T) {
	for name, spec := range map[string]string{
		"annotations": `{"$schema":"https://example.invalid/s.json","$comment":["x"],"description":"x","steps":[
			{"name":"a","description":"x","$comment":"x","args":["version"]},
			{"args":["version"],"when":{"description":"x","step":"a","is":"ok"}}]}`,
		"every spec key": `{"vars":{"if":"x"},"continue_on_error":true,"steps":[
			{"name":"a","args":["version"]},
			{"name":"b","args":["version"],"stdin_from":"a","stdin_select":"x","when":null},
			{"name":"c","args":["version"],"stdin_trigger":"upsert_keys"}]}`,
		// encoding/json has always matched these.
		"other case": `{"Steps":[{"Name":"a","Args":["version"]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := readWorkflowRunSpec(writeWorkflowRunRawSpec(t, spec)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A checkpoint is bound to the file's bytes, so correcting the key would strand
// a run that a version without this check approved.
func TestWorkflowRunResumeWarnsAboutUnknownKeys(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const spec = `{"note":"x","steps":[{"name":"a","args":["version"]}]}`
	path := writeWorkflowRunRawSpec(t, spec)
	if err := writeWorkflowRunCheckpoint(workflowRunCheckpointPath(path), workflowRunCheckpoint{
		SchemaVersion: workflowRunCheckpointSchemaVersion,
		RunID:         mutation.NewRunID(time.Now()),
		SpecSHA256:    workflowRunSpecSHA256([]byte(spec)),
	}); err != nil {
		t.Fatal(err)
	}
	report, err := runWorkflowRunFile(context.Background(), path, workflowRunInvocation{Yes: true, Resume: true})
	if err != nil || !report.OK {
		t.Fatalf("resume = %+v, %v", report, err)
	}
	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], `unknown key "note"`) {
		t.Fatalf("warnings = %q, want the unknown key", report.Warnings)
	}
}

func TestTriggeredWorkflowRefusesUnknownKeysAtStart(t *testing.T) {
	path := writeWorkflowRunRawSpec(t, `{"steps":[{"args":["version"],"if":{}}]}`)
	for _, args := range [][]string{
		{"watch", "--once", "--workflow", path},
		{"tail", "items", "--follow=false", "--workflow", path},
	} {
		t.Run(args[0], func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			var flags rootFlags
			root := newRootCmd(&flags)
			root.SetArgs(args)
			root.SetOut(&bytes.Buffer{})
			root.SetErr(&bytes.Buffer{})
			err := root.Execute()
			if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), `unknown key "if"`) {
				t.Fatalf("err = %v (exit %d), want the unknown key at exit 2", err, ExitCode(err))
			}
		})
	}
}
