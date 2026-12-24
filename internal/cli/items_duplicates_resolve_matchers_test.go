// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"slices"
	"testing"
)

func TestDuplicateResolvePreviewNamesRelationsItDoesNotCopy(t *testing.T) {
	items := dupMergeRecords()
	items[resolveSource]["relations"] = map[string]any{
		"owl:sameAs":    []any{"https://example.invalid/original", "https://example.invalid/only-dup"},
		"dc:hasVersion": "https://example.invalid/version",
	}
	srv := dupMergeFixture(t, items)

	env, err := dupMergeRun(t, srv, false)
	if err != nil || len(env.Plan.Operations) != 1 {
		t.Fatalf("preview = %+v, err = %v", env, err)
	}
	notes := dupMergeDecode[[]string](t, dupMergeChange(env.Plan.Operations[0].Changes, "notes").Add)
	want := []string{
		"Skip dc:hasVersion link that the merge does not copy: https://example.invalid/version",
		"Skip owl:sameAs link that the merge does not copy: https://example.invalid/only-dup",
	}
	if !slices.Equal(notes, want) {
		t.Fatalf("notes = %q, want %q", notes, want)
	}
}
