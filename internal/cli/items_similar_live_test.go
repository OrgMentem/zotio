// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"testing"
)

// similar reads the mirror only, so --data-source live must not be ignored.
func TestItemsSimilarRefusesLiveDataSource(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cmd := newItemsSimilarCmd(&rootFlags{dataSource: "live"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"ABCD2345"})
	if err := cmd.Execute(); ExitCode(err) != 2 {
		t.Fatalf("items similar --data-source live error = %v, want a usage error (exit 2)", err)
	}
}
