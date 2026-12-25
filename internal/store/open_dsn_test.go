// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// A transaction that reads before it writes must wait for another process's
// writer under busy_timeout, like a write-first statement does.
func TestReadFirstWritesWaitForAnotherWriter(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "data.db")
	s, err := OpenWithContext(ctx, path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	peer, err := OpenWithContext(ctx, path)
	if err != nil {
		t.Fatalf("open peer: %v", err)
	}
	defer peer.Close()
	if err := s.Upsert("items", "AAAA", json.RawMessage(`{"key":"AAAA","version":1}`)); err != nil {
		t.Fatalf("seed: %v", err)
	}

	for _, tc := range []struct {
		name  string
		write func() error
	}{
		{"reap", func() error { return s.ReapMirroredItem("AAAA") }},
		{"read cache", func() error {
			return s.UpsertReadCacheContext(ctx, "items", []json.RawMessage{json.RawMessage(`{"key":"BBBB","version":1}`)})
		}},
	} {
		holder, err := peer.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("%s: begin peer: %v", tc.name, err)
		}
		if _, err := holder.Exec(`CREATE TABLE IF NOT EXISTS holder_lock (id INTEGER)`); err != nil {
			t.Fatalf("%s: take write lock: %v", tc.name, err)
		}
		released := make(chan error, 1)
		go func() {
			time.Sleep(300 * time.Millisecond)
			released <- holder.Commit()
		}()
		if err := tc.write(); err != nil {
			t.Errorf("%s while a peer held the write lock: %v", tc.name, err)
		}
		if err := <-released; err != nil {
			t.Fatalf("%s: release peer: %v", tc.name, err)
		}
	}
}

// written_at is UTC text, so a marker's age must not depend on the local zone.
func TestPendingWriteAgeIgnoresTheLocalZone(t *testing.T) {
	local := time.Local
	t.Cleanup(func() { time.Local = local })

	for _, offset := range []int{10, -10} {
		time.Local = time.FixedZone("test", offset*3600)
		ctx := context.Background()
		s, err := OpenWithContext(ctx, filepath.Join(t.TempDir(), "data.db"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer s.Close()
		if err := s.RecordPendingWrite("items", "EDITED", []byte(`[{"field":"title","add":"x"}]`)); err != nil {
			t.Fatalf("record field marker: %v", err)
		}
		if err := s.ReapMirroredItem("PURGED"); err != nil {
			t.Fatalf("record deletion marker: %v", err)
		}

		past := time.Now().Add(-time.Hour)
		if got, err := s.UnconfirmedDeletions(ctx, "items", past); err != nil || len(got) != 0 {
			t.Errorf("UTC%+d: new deletion marker reported as old: %v, %v", offset, got, err)
		}
		if got, err := s.ExpirePendingWrites(ctx, "items", past, []string{"EDITED"}, nil); err != nil || len(got) != 0 {
			t.Errorf("UTC%+d: new field marker expired early: %v, %v", offset, got, err)
		}
		future := time.Now().Add(time.Hour)
		if got, err := s.UnconfirmedDeletions(ctx, "items", future); err != nil || !slices.Equal(got, []string{"PURGED"}) {
			t.Errorf("UTC%+d: aged deletion markers = %v, %v; want [PURGED]", offset, got, err)
		}
		if got, err := s.ExpirePendingWrites(ctx, "items", future, []string{"EDITED"}, nil); err != nil || !slices.Equal(got, []string{"EDITED"}) {
			t.Errorf("UTC%+d: expired field markers = %v, %v; want [EDITED]", offset, got, err)
		}
	}
}

// Zones without a name of their own print their offset twice, which the driver
// cannot read back: the mirror of a user in Nepal or Iran was unreadable after
// its first sync.
func TestSyncStateIsReadableInAZoneWithoutAName(t *testing.T) {
	saved := time.Local
	t.Cleanup(func() { time.Local = saved })
	for _, zone := range []*time.Location{
		time.FixedZone("+0545", 5*3600+45*60), time.FixedZone("-0930", -9*3600-30*60),
		time.FixedZone("+03", 3*3600), time.FixedZone("AWST", 8*3600), time.UTC,
	} {
		time.Local = zone
		s, err := OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SaveSyncState("items", "", 1); err != nil {
			t.Fatal(err)
		}
		_, synced, _, err := s.GetSyncState("items")
		if age := time.Since(synced); err != nil || age < 0 || age > time.Minute {
			t.Errorf("%s: last sync = %v, %v; want a moment ago", zone, synced, err)
		}
		s.Close()
	}
}
