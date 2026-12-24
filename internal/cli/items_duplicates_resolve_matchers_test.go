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

func TestDuplicateResolveMatcherFlags(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		wantOps int
		usage   bool
	}{
		{args: []string{"resolve"}, wantOps: 1},
		{args: []string{"resolve", "--title=false"}, wantOps: 1},
		{args: []string{"resolve", "--doi=false"}, usage: true},
		{args: []string{"resolve", "--doi=false", "--title=false"}, usage: true},
	} {
		t.Run(tc.args[len(tc.args)-1], func(t *testing.T) {
			srv := dupMergeFixture(t, dupMergeRecords())
			env, _, err := dupExecResolve(t, srv, &rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}, tc.args...)
			if tc.usage {
				if err == nil || ExitCode(err) != 2 || len(env.Plan.Operations) != 0 {
					t.Fatalf("err = %v, ops = %d; want a usage error and no plan", err, len(env.Plan.Operations))
				}
				return
			}
			if err != nil || len(env.Plan.Operations) != tc.wantOps {
				t.Fatalf("err = %v, ops = %d, want %d", err, len(env.Plan.Operations), tc.wantOps)
			}
		})
	}
}
