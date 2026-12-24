// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"testing"
)

// --agent fills in defaults; it does not replace what the same profile stores.
// An explicit --agent does.
func TestProfileValuesSurviveAgentFromTheSameProfile(t *testing.T) {
	isolateAuthHome(t)
	t.Setenv("ZOTERO_PROFILE", "")
	t.Setenv("ZOTERO_GROUP", "")
	if err := saveProfileStore(&profileStore{Profiles: map[string]Profile{
		"p": {Name: "p", Values: map[string]string{"agent": "true", "compact": "false"}},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args    []string
		compact bool
	}{
		{[]string{"--profile", "p", "version"}, false},
		{[]string{"--profile", "p", "--agent", "version"}, true},
	} {
		var flags rootFlags
		root := newRootCmd(&flags)
		root.SetOut(&bytes.Buffer{})
		root.SetArgs(tc.args)
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		if flags.compact != tc.compact || !flags.asJSON {
			t.Errorf("%v: compact = %v json = %v, want compact %v and json", tc.args, flags.compact, flags.asJSON, tc.compact)
		}
	}
}
