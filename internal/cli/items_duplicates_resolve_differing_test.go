// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"slices"
	"strings"
	"testing"
)

func TestDuplicateResolvePreviewNamesDifferingFieldValues(t *testing.T) {
	items := dupMergeRecords()
	kept, dup := items[resolveKept], items[resolveSource]
	kept["title"], dup["title"] = "Same article", "Same Article"
	kept["abstractNote"], dup["abstractNote"] = "Kept abstract", "Other\nabstract"
	kept["extra"] = "PMID: 1"
	dup["extra"] = "PMID: 1\nCitation Key: source-key\nRead again before the review"
	dup["shortTitle"] = " Same "                                // whitespace only
	dup["date"], dup["accessDate"] = "2024-05-01", "2025-01-01" // not written by a person
	srv := dupMergeFixture(t, items)

	env, err := dupMergeRun(t, srv, false)
	if err != nil || len(env.Plan.Operations) != 1 {
		t.Fatalf("preview = %+v, err = %v", env, err)
	}
	notes := dupMergeDecode[[]string](t, dupMergeChange(env.Plan.Operations[0].Changes, "notes").Add)
	want := []string{
		"The merge does not copy the duplicate's citation key.",
		"Keep title; the duplicate has: Same Article",
		"Keep abstractNote; the duplicate has: Other abstract",
		"Keep extra; the duplicate also has: Read again before the review",
	}
	if !slices.Equal(notes, want) {
		t.Fatalf("notes = %q, want %q", notes, want)
	}

	// The notes describe the merge; they do not change what it writes.
	if _, err := dupMergeRun(t, srv, true); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"title", "abstractNote", "extra", "notes"} {
		if value, wrote := srv.patchBodies[resolveKept][field]; wrote {
			t.Errorf("merge wrote %s = %v to the kept item", field, value)
		}
	}
}

func TestDuplicateResolveDifferingFieldNotes(t *testing.T) {
	shared := strings.Repeat("shared words ", 30)
	for name, tc := range map[string]struct {
		field, kept, dup string
		want             []string
	}{
		"equal":                 {"title", "A title", "A title", nil},
		"duplicate empty":       {"title", "A title", " ", nil},
		"filled by the merge":   {"abstractNote", "", "Only abstract", nil},
		"extra lines all kept":  {"extra", "b: 2\na: 1", "a: 1\r\n\nb: 2", nil},
		"extra only a cite key": {"extra", "a: 1", "Citation Key: x", nil},
		"extra kept cite key":   {"extra", "Citation Key: x", "My note", []string{"Keep extra; the duplicate also has: My note"}},
		"long, late difference": {"abstractNote", shared + "old end", shared + "new end",
			[]string{"Keep abstractNote; the duplicate has: ...words shared words new end"}},
		"long, cut short": {"abstractNote", shared + "end", strings.TrimSpace(shared),
			[]string{"Keep abstractNote; the duplicate has: " + shared[:117] + "..."}},
		"long extra": {"extra", "a", strings.Repeat("é", 200),
			[]string{"Keep extra; the duplicate also has: " + strings.Repeat("é", 117) + "..."}},
	} {
		t.Run(name, func(t *testing.T) {
			got := duplicateResolveDifferingFieldNotes(
				duplicateResolveItem{Data: map[string]any{tc.field: tc.kept}},
				duplicateResolveItem{Data: map[string]any{tc.field: tc.dup}})
			if !slices.Equal(got, tc.want) {
				t.Errorf("notes = %q, want %q", got, tc.want)
			}
		})
	}
}
