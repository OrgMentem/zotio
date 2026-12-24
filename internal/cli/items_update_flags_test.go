// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"io"
	"strings"
	"testing"
)

func TestItemsUpdateRefusesIgnoredFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"K1", "--stdin", "--title", "x", "--abstract-note", "a", "--tags", "[]", "--collections", "[]", "--extra", "e"}, []string{"--title", "--abstract-note", "--tags", "--collections", "--extra"}},
		{[]string{"K1", "--title", "x", "--tags", ""}, []string{"--tags", "[]"}},
		{[]string{"K1", "--title", "x", "--collections", ""}, []string{"--collections", "[]"}},
	} {
		g := newItemsUpdateArgGuardServer(t)
		cmd := newItemsUpdateCmd(&rootFlags{asJSON: true, yes: true, maxChanges: -1})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetIn(io.NopCloser(strings.NewReader(`{"title":"stdin"}`)))
		err := runItemsUpdateArgGuardCmd(t, g, cmd, tc.args...)
		if err == nil || ExitCode(err) != 2 || g.requests != 0 {
			t.Errorf("%q: err = %v, requests = %d; want a usage error before any request", tc.args, err, g.requests)
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%q: error %q does not name %q", tc.args, err, want)
			}
		}
	}
}
