// Copyright 2026 OrgMentem and contributors. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExplicitConfigKeyWarning(t *testing.T) {
	const warning = "is ignored because"
	for _, tc := range []struct {
		name, inline, envKey string
		args                 []string
		viaEnv, step         bool
		want, hint           bool
	}{
		{name: "read command", inline: "FIXTURE-B", args: []string{"auth", "status", "--json"}, want: true, hint: true},
		{name: "config writer", inline: "FIXTURE-B", args: []string{"auth", "set-token", "--stdin", "--dry-run"}, want: true, hint: true},
		{name: "environment key", inline: "FIXTURE-B", envKey: "FIXTURE-C", args: []string{"auth", "status"}, want: true},
		{name: "same key", inline: "FIXTURE-A", args: []string{"auth", "status"}},
		{name: "quiet", inline: "FIXTURE-B", args: []string{"auth", "status", "--quiet"}},
		{name: "logout", inline: "FIXTURE-B", args: []string{"auth", "logout"}},
		{name: "version", inline: "FIXTURE-B", args: []string{"version"}},
		{name: "workflow step", inline: "FIXTURE-B", args: []string{"auth", "status"}, step: true},
		{name: "ZOTERO_CONFIG", inline: "FIXTURE-B", args: []string{"auth", "status"}, viaEnv: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := isolateAuthHome(t)
			t.Setenv("ZOTERO_API_KEY", tc.envKey)
			credentials := writeAuthTestCredentialsFile(t, "api_key = \"FIXTURE-A\"\n")
			path := filepath.Join(home, "explicit.toml")
			if err := os.WriteFile(path, []byte("api_key = \""+tc.inline+"\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			args := tc.args
			if tc.viaEnv {
				t.Setenv("ZOTERO_CONFIG", path)
			} else {
				args = append(args, "--config", path)
			}
			ctx := context.Background()
			if tc.step {
				ctx = context.WithValue(ctx, workflowStepKey{}, true)
			}
			root := RootCmd()
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			root.SetIn(strings.NewReader("FIXTURE-new\n"))
			root.SetArgs(args)
			if err := ExecuteRootInProcess(ctx, root); err != nil {
				t.Fatalf("%v: %v\n%s", args, err, stderr.String())
			}
			got := stderr.String()
			want := 0
			if tc.want {
				want = 1
			}
			if n := strings.Count(got, warning); n != want {
				t.Fatalf("stderr has %d warnings, want %d:\n%s", n, want, got)
			}
			if strings.Contains(got, "set ZOTERO_API_KEY") != tc.hint {
				t.Errorf("hint = %v, want %v:\n%s", !tc.hint, tc.hint, got)
			}
			if tc.want && (!strings.Contains(got, path) || !strings.Contains(got, credentials)) {
				t.Errorf("warning does not name both files:\n%s", got)
			}
			if strings.Contains(got, "FIXTURE-") {
				t.Errorf("warning shows a key:\n%s", got)
			}
			if strings.Contains(strings.Join(args, " "), "--json") && !json.Valid(stdout.Bytes()) {
				t.Errorf("stdout is not JSON:\n%s", stdout.String())
			}
		})
	}
}
