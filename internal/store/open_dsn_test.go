// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package store

import (
	"context"
	"encoding/json"
	"path/filepath"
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
