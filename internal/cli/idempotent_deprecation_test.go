// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

const idempotentNotice = "warning: --idempotent is deprecated and has no effect"

func runIdempotentTestCmd(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	root := RootCmd()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(args)
	err := root.Execute()
	return stdout.String(), stderr.String(), err
}

// stdout and stderr are separate writers, as in Execute: Cobra's own
// deprecation notice would land on stdout there and break the JSON document.
func TestIdempotentFlagWarnsOnStderrAndChangesNothing(t *testing.T) {
	b := newBatchTagServer(t, []string{"ITEMAAA2"})
	t.Setenv("ZOTERO_BASE_URL", b.server.URL+"/users/0")
	base := []string{"items", "tags", "add", "--tag", "sweep", "ITEMAAA2", "--dry-run", "--json"}

	plain, plainErr, err := runIdempotentTestCmd(t, base...)
	if err != nil {
		t.Fatalf("without the flag: %v", err)
	}
	if strings.Contains(plainErr, "--idempotent") {
		t.Errorf("notice printed without the flag: %q", plainErr)
	}

	stdout, stderr, err := runIdempotentTestCmd(t, append(base, "--idempotent")...)
	if err != nil {
		t.Fatalf("the deprecated flag must still be accepted: %v", err)
	}
	if n := strings.Count(stderr, idempotentNotice); n != 1 {
		t.Errorf("notice printed %d times, want 1; stderr = %q", n, stderr)
	}
	if !json.Valid([]byte(stdout)) || stdout != plain {
		t.Errorf("stdout changed under --idempotent:\n%s\nwant:\n%s", stdout, plain)
	}

	_, stderr, err = runIdempotentTestCmd(t, append(base, "--idempotent", "--quiet")...)
	if err != nil {
		t.Fatalf("with --quiet: %v", err)
	}
	if strings.Contains(stderr, "--idempotent") {
		t.Errorf("--quiet still printed the notice: %q", stderr)
	}
}

func TestIdempotentFlagIsHiddenFromHelpAndAgentContext(t *testing.T) {
	stdout, _, err := runIdempotentTestCmd(t, "items", "create", "--help")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "--ignore-missing") || strings.Contains(stdout, "--idempotent") {
		t.Errorf("help must list the global flags without --idempotent:\n%s", stdout)
	}
	for _, f := range buildAgentContext(RootCmd()).GlobalFlags {
		if f.Name == "idempotent" {
			t.Error("agent-context still lists --idempotent")
		}
	}
}

// A profile saved with the flag by an earlier version must keep working.
func TestIdempotentInSavedProfileStillApplies(t *testing.T) {
	flags := &rootFlags{}
	root := newRootCmd(flags)
	cmd, _, err := root.Find([]string{"items", "create"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.ParseFlags(nil); err != nil {
		t.Fatal(err)
	}
	if err := ApplyProfileToFlags(cmd, &Profile{Values: map[string]string{"idempotent": "true", "compact": "true"}}); err != nil {
		t.Fatalf("profile with idempotent: %v", err)
	}
	if !flags.compact {
		t.Error("the profile's other values were not applied")
	}
}
