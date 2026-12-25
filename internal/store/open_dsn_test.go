// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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

// --db can name any file. Zotero's own database must stay untouched: opening it
// for writing would set WAL mode before the first query.
func TestOpenRefusesAnotherApplicationsDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "zotero.sqlite")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`CREATE TABLE itemTypes (itemTypeID INTEGER PRIMARY KEY, typeName TEXT);
		CREATE TABLE items (itemID INTEGER PRIMARY KEY, key TEXT); INSERT INTO items (key) VALUES ('ABCD2345')`); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := OpenWithContext(context.Background(), path); !errors.Is(err, ErrForeignDatabase) {
		if err == nil {
			s.Close()
		}
		t.Errorf("open = %v, want ErrForeignDatabase", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("the refused database changed")
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Errorf("files beside it = %v, %v; want none", entries, err)
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o644 {
		t.Errorf("mode changed: %v, %v", info, err)
	}

	// An empty file and a mirror under any name still open.
	mirror := filepath.Join(t.TempDir(), "mirror.sqlite")
	if err := os.WriteFile(mirror, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s, err := OpenWithContext(context.Background(), mirror)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
}
