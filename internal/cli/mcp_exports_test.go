// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"strings"
	"testing"
)

func mustResolveMCPLibrary(t *testing.T) MCPLibrary {
	t.Helper()
	library, err := ResolveMCPLibrary()
	if err != nil {
		t.Fatalf("resolve MCP library: %v", err)
	}
	return library
}

func TestResolveMCPLibraryRefusesTheFanoutSentinel(t *testing.T) {
	t.Setenv("ZOTERO_PROFILE", "")
	t.Setenv("ZOTERO_GROUP", groupFanoutAll)
	_, err := ResolveMCPLibrary()
	if err == nil {
		t.Fatal("ResolveMCPLibrary() error = nil, want ZOTERO_GROUP=all refused: the MCP handlers cannot fan out")
	}
	// The refusal has to say what the value means and what to do instead;
	// "expected a numeric Zotero group ID" alone reads as "malformed" about a
	// value the CLI documents.
	for _, want := range []string{"all", "CLI only", "one library", "numeric group ID"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to mention %q", err.Error(), want)
		}
	}
}
