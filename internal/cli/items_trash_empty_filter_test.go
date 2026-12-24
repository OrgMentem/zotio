// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import "testing"

// An unset shell variable must not widen the selection to the whole trash.
func TestItemsTrashEmptyRefusesEmptyFilterValues(t *testing.T) {
	for _, flag := range []string{"--older-than", "--keys-from"} {
		t.Run(flag, func(t *testing.T) {
			p := newMultiPlane(t, trashEmptyFixture())
			_, err := runKeyed(t, newItemsTrashEmptyCmd(&rootFlags{asJSON: true, yes: true, allowDestructive: true, maxChanges: -1}), "", flag, "")
			if err == nil || ExitCode(err) != 2 {
				t.Fatalf("err = %v (exit %d), want usage error", err, ExitCode(err))
			}
			if p.reads != 0 || p.writeCount() != 0 {
				t.Fatalf("reads = %d, writes = %d, want no request", p.reads, p.writeCount())
			}
		})
	}
}
