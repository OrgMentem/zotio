// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestSyncChangeMarks(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "data.db")
	s, err := OpenWithContext(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	marks := func() map[string]string {
		t.Helper()
		m, err := s.SyncChangeMarksContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	run := func(changed ...string) {
		t.Helper()
		if err := s.BeginSyncChangesContext(ctx, []string{"items", "tags"}); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishSyncChangesContext(ctx, []string{"items", "tags"}, changed); err != nil {
			t.Fatal(err)
		}
	}

	run()
	if m := marks(); m == nil || len(m) != 0 {
		t.Fatalf("marks after an unchanged sync = %#v, want an empty map", m)
	}
	run("items")
	first := marks()
	if first["items"] == "" || first["tags"] != "" {
		t.Fatalf("marks = %v, want only items marked", first)
	}
	run()
	if m := marks(); m["items"] != first["items"] {
		t.Fatalf("an unchanged sync moved the items mark: %v -> %v", first, m)
	}
	run("items")
	if m := marks(); m["items"] == first["items"] {
		t.Fatal("a second change kept the items mark")
	}

	// A sync that never finishes reads as a change, now and after the next one.
	before := marks()
	if err := s.BeginSyncChangesContext(ctx, []string{"items"}); err != nil {
		t.Fatal(err)
	}
	if m := marks(); m["items"] == before["items"] {
		t.Fatal("a sync left in flight does not read as a change")
	}
	run()
	if m := marks(); m["items"] == before["items"] {
		t.Fatal("the next sync hid the one left in flight")
	}
}

// A mirror from before the table gains it on open, at the same schema version.
func TestSyncChangesTableAddedToExistingMirror(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "data.db")
	s, err := OpenWithContext(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExecWrite(ctx, `DROP TABLE sync_changes`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Reads still open a mirror without it.
	ro, err := OpenReadOnlyContext(ctx, path)
	if err != nil {
		t.Fatalf("read-only open without the table: %v", err)
	}
	_ = ro.Close()
	if s, err = OpenWithContext(ctx, path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.SyncChangeMarksContext(ctx); err != nil {
		t.Fatal(err)
	}
}
