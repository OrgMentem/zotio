// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"io"
	"path/filepath"
	"testing"
)

// Another client creates the collection after the preview listed none. A cached
// listing would make apply create a duplicate.
func TestItemsAddToCollectionApplyDoesNotUseCachedListing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv := newCollectionFilingTestServer(t)
	t.Setenv("ZOTERO_BASE_URL", srv.server.URL+"/users/0")
	// One config path for both runs: it is part of the response cache key.
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	run := func(flags *rootFlags) {
		t.Helper()
		cmd := newItemsAddToCollectionCmd(flags)
		cmd.SetOut(io.Discard)
		cmd.SetArgs([]string{"ITEMAB23", "--collection-name", "Inbox"})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
	}
	// The client never caches an empty list, so another collection must exist.
	srv.collectionKey, srv.collectionName = "CLCTAB23", "Other"
	run(&rootFlags{asJSON: true, maxChanges: -1})
	srv.collectionKey, srv.collectionName = "CLCTAB24", "Inbox"
	run(&rootFlags{asJSON: true, yes: true, maxChanges: -1})
	if srv.collectionCreates != 0 || !stringSliceContains(srv.itemCollections, "CLCTAB24") {
		t.Fatalf("creates=%d item collections=%v, want the existing collection reused", srv.collectionCreates, srv.itemCollections)
	}
}
