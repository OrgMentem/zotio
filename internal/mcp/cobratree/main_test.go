// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cobratree

import (
	"fmt"
	"os"
	"testing"

	"zotio/internal/testenv"
)

// TestMain keeps this package's tests off the developer's real HOME, a running
// Zotero desktop, and the network.
func TestMain(m *testing.M) {
	home, err := testenv.Isolate(false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolating tests: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	// os.Exit skips defers, so clean up explicitly.
	_ = os.RemoveAll(home)
	os.Exit(code)
}
