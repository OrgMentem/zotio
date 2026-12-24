// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Package-wide isolation from the developer's real zotio data directory.

package cli

import (
	"fmt"
	"os"
	"testing"

	"zotio/internal/testenv"
)

// TestMain points this package's tests at a throwaway HOME, clears the
// environment that selects a real store, library or Zotero profile, and refuses
// a running Zotero desktop (see testenv.Isolate).
//
// Several tests install the production mutation hooks or execute commands whose
// applied writes are journaled. Any test that forgot `t.Setenv("HOME", ...)`
// appended its fixture run to the developer's real journal, where `journal
// list` shows it and `journal undo` offers to reverse it. Others ran doctor
// against the default base URL and so read a live Zotero. Per-test
// `t.Setenv("HOME", ...)` calls still work and still scope to their own test.
func TestMain(m *testing.M) {
	home, err := testenv.Isolate(true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolating tests: %v\n", err)
		os.Exit(1)
	}

	// Every external provider base points at a closed port for the whole
	// package. A test that forgets to stub one now fails immediately and
	// locally instead of reaching the real service over the network.
	//
	// This became load-bearing when DOI resolution gained a DataCite fallback
	// on a CrossRef 404 (see import_datacite.go): a test that stubs CrossRef to
	// answer 404 and does not stub DataCite would silently call
	// api.datacite.org for real. The same hazard already existed for every
	// other provider, one unstubbed base at a time. Same reasoning as the HOME
	// isolation above - make it structurally impossible rather than remembered.
	//
	// Port 1 refuses instantly, so an escape surfaces as a fast, obvious
	// connection error rather than a timeout. withBase() still overrides these
	// per test and still restores them afterwards.
	const closedPort = "http://127.0.0.1:1"
	for _, base := range []*string{
		&enrichCrossRefBase,
		&enrichDataCiteBase,
		&enrichUnpaywallBase,
		&enrichOpenAlexBase,
		&enrichSemanticScholarBase,
		&enrichOpenCitationsBase,
		&collectionGapsOpenCitationsBase,
		&importPubMedBase,
		&importArxivBase,
		&importOpenLibraryBase,
	} {
		*base = closedPort
	}

	code := m.Run()
	// os.Exit skips defers, so clean up explicitly.
	_ = os.RemoveAll(home)
	os.Exit(code)
}
