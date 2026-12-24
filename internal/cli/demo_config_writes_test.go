// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"strings"
	"testing"

	"zotio/internal/cliutil"
)

// The demo config has no file, but the credentials path still names the real
// store: no command may write or clear the user's key in demo mode.
func TestDemoModeNeverChangesTheRealCredential(t *testing.T) {
	for name, tc := range map[string]struct {
		args  []string
		stdin string
	}{
		"set-token":         {[]string{"auth", "set-token", "--stdin"}, "DEMO-KEY\n"},
		"set-token dry run": {[]string{"auth", "set-token", "--stdin", "--dry-run"}, "DEMO-KEY\n"},
		"logout":            {[]string{"auth", "logout", "--yes"}, ""},
		"logout preview":    {[]string{"auth", "logout"}, ""},
		"init":              {[]string{"init"}, "DEMO-KEY\n"},
	} {
		t.Run(name, func(t *testing.T) {
			isolateAuthHome(t)
			if err := cliutil.SaveCredentials(&cliutil.Credentials{ZoteroApiKey: "REAL-KEY"}); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ZOTIO_DEMO", "1")
			root := RootCmd()
			root.SilenceErrors, root.SilenceUsage = true, true
			root.SetArgs(tc.args)
			root.SetIn(strings.NewReader(tc.stdin))
			root.SetOut(&bytes.Buffer{})
			root.SetErr(&bytes.Buffer{})
			err := root.Execute()
			if err == nil || ExitCode(err) != 10 || !strings.Contains(err.Error(), "ZOTIO_DEMO") {
				t.Errorf("error = %v (exit %d), want a demo-mode refusal at exit 10", err, ExitCode(err))
			}
			creds, found, err := cliutil.LoadCredentials()
			if err != nil || !found || creds.ZoteroApiKey != "REAL-KEY" {
				t.Fatalf("stored credentials = %+v, %v; want the real key untouched", creds, err)
			}
		})
	}
}
