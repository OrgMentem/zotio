// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestTagSnapshotPublishesRowsIndexAndCheckpointAtomically(t *testing.T) {
	ctx := context.Background()
	s := queryTestStore(t)
	const plane = "https://example.invalid/users/123"
	initial := map[string]json.RawMessage{
		"4:gone:0": json.RawMessage(`{"tag":"gone"}`),
		"4:keep:0": json.RawMessage(`{"tag":"keep","version":9,"meta":{"numItems":1}}`),
	}
	if _, err := s.PublishTagSnapshotContext(ctx, plane, 9, initial, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`CREATE TRIGGER fail_tag_checkpoint BEFORE UPDATE OF library_version ON sync_state
		WHEN NEW.resource_type = 'tags' BEGIN SELECT RAISE(ABORT, 'test checkpoint refusal'); END`); err != nil {
		t.Fatal(err)
	}
	next := map[string]json.RawMessage{
		"4:keep:0": json.RawMessage(`{"tag":"keep","version":8,"meta":{"numItems":3}}`),
		"3:new:0":  json.RawMessage(`{"tag":"new"}`),
	}
	if _, err := s.PublishTagSnapshotContext(ctx, plane, 8, next, false); err == nil || !strings.Contains(err.Error(), "test checkpoint refusal") {
		t.Fatalf("publish with failing checkpoint: %v", err)
	}
	assertRow := func(id string, want json.RawMessage) {
		t.Helper()
		raw, err := s.Get("tags", id)
		if want == nil {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("tag %q = %s, %v; want absent", id, raw, err)
			}
		} else if err != nil || string(raw) != string(want) {
			t.Fatalf("tag %q = %s, %v; want %s", id, raw, err, want)
		}
		var n int
		if err := s.DB().QueryRow(`SELECT count(*) FROM resources_fts WHERE rowid = ?`, ftsRowID("tags", id)).Scan(&n); err != nil || (n == 1) != (want != nil) {
			t.Fatalf("tag %q index count = %d, %v", id, n, err)
		}
	}
	assertRow("4:gone:0", initial["4:gone:0"])
	assertRow("4:keep:0", initial["4:keep:0"])
	assertRow("3:new:0", nil)
	if version, unfinished, err := s.TagSnapshotCheckpointContext(ctx, plane); version != 9 || unfinished || err != nil {
		t.Fatalf("checkpoint after rollback = %d, %t, %v", version, unfinished, err)
	}

	if _, err := s.DB().Exec(`DROP TRIGGER fail_tag_checkpoint`); err != nil {
		t.Fatal(err)
	}
	if reaped, err := s.PublishTagSnapshotContext(ctx, plane, 8, next, false); reaped != 1 || err != nil {
		t.Fatalf("publish after restore = %d reaped, %v", reaped, err)
	}
	assertRow("4:gone:0", nil)
	assertRow("4:keep:0", next["4:keep:0"])
	assertRow("3:new:0", next["3:new:0"])
	if version, unfinished, err := s.TagSnapshotCheckpointContext(ctx, plane); version != 8 || unfinished || err != nil {
		t.Fatalf("checkpoint after restored snapshot = %d, %t, %v", version, unfinished, err)
	}
}
