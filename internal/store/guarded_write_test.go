// Copyright 2026 OrgMentem and contributors. Licensed under MIT. See LICENSE.

package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

const guardedSyncInsert = `INSERT INTO sync_state (resource_type, last_cursor, total_count) VALUES (?, ?, ?)
 ON CONFLICT(resource_type) DO UPDATE SET last_cursor = excluded.last_cursor`

// TestStoreGuardedDBSerializesWrites proves GuardedDB.ExecContext joins the
// store's single-writer lock: while writeMu is held, a guarded write waits
// and fails with the caller's deadline instead of bypassing serialization.
func TestStoreGuardedDBSerializesWrites(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "data.db")
	s, err := OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	s.writeMu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := s.DB().ExecContext(ctx, guardedSyncInsert, "guarded", "cursor-1", 2)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ExecContext err = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ExecContext did not return while write lock held")
	}
	cursor, _, _, _, err := s.GetSyncResumeState("guarded")
	if err != nil {
		t.Fatalf("read sync state: %v", err)
	}
	if cursor != "" {
		t.Fatalf("cursor = %q while blocked, want empty", cursor)
	}
	s.writeMu.Unlock()

	if _, err := s.DB().ExecContext(context.Background(), guardedSyncInsert, "guarded", "cursor-1", 2); err != nil {
		t.Fatalf("retry ExecContext: %v", err)
	}
	cursor, _, _, _, err = s.GetSyncResumeState("guarded")
	if err != nil {
		t.Fatalf("read sync state after retry: %v", err)
	}
	if cursor != "cursor-1" {
		t.Fatalf("cursor = %q, want %q", cursor, "cursor-1")
	}
}

// TestStoreUpsertBatchContextCancelledLeavesStoreConsistent blocks the writer
// lock, cancels mid-wait, and asserts the batch returns the context error
// with nothing half-written.
func TestStoreUpsertBatchContextCancelledLeavesStoreConsistent(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "data.db")
	s, err := OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	releaseHolder, err := s.acquireWrite(context.Background())
	if err != nil {
		t.Fatalf("hold write lock: %v", err)
	}
	defer releaseHolder()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, err := s.UpsertBatchContext(ctx, "cancelled",
			[]json.RawMessage{json.RawMessage(`{"id": "C1"}`)})
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("UpsertBatchContext err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("UpsertBatchContext did not return after cancellation")
	}

	var count int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM resources WHERE resource_type = 'cancelled'`).Scan(&count); err != nil {
		t.Fatalf("count resources: %v", err)
	}
	if count != 0 {
		t.Fatalf("cancelled batch left %d rows, want 0", count)
	}
}

func TestPendingMarkerWritesCancelWithoutRetiringMarker(t *testing.T) {
	s, err := OpenWithContext(t.Context(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const resource, key = "items", "MARKER01"
	if err := s.RecordPendingWrite(resource, key, []byte(`[{"field":"title","to":"new"}]`)); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"expire", func(ctx context.Context) error {
			_, err := s.ExpirePendingWrites(ctx, resource, time.Now().Add(time.Hour), []string{key}, nil)
			return err
		}},
		{"clear", func(ctx context.Context) error {
			return s.ClearPendingWrite(ctx, resource, key)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s.writeMu.Lock()
			defer s.writeMu.Unlock()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started, done := make(chan struct{}), make(chan error, 1)
			go func() {
				close(started)
				done <- tt.run(ctx)
			}()
			<-started
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("pending marker write returned %v, want context.Canceled", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("canceled marker write did not return while the writer lock was held")
			}
			pending, err := s.PendingWrites(resource)
			if err != nil || len(pending[key].Changes) == 0 || pending[key].Deleted {
				t.Fatalf("pending markers after canceled write = %v, %v; want field marker for %s", pending, err, key)
			}
		})
	}
}

// TestStoreSaveSyncStateContextCancelledFailsFast asserts a pre-cancelled
// context never reaches SQLite and leaves the checkpoint untouched.
func TestStoreSaveSyncStateContextCancelledFailsFast(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "data.db")
	s, err := OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.SaveSyncStateContext(ctx, "cancelled", "cursor-x", 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("SaveSyncStateContext err = %v, want context.Canceled", err)
	}
	cursor, _, _, _, err := s.GetSyncResumeState("cancelled")
	if err != nil {
		t.Fatalf("read sync state: %v", err)
	}
	if cursor != "" {
		t.Fatalf("cursor = %q after cancelled save, want empty", cursor)
	}
}

// TestSearchContextsHonorCancelledContext pins the CLI fix: both FTS search
// paths take the request context, so a Ctrl+C during a large local read
// aborts instead of running to completion. A pre-cancelled context must
// fail fast with the context error rather than returning rows.
func TestSearchContextsHonorCancelledContext(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "data.db")
	s, err := OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	if _, _, err := s.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"CANCEL1","version":1,"data":{"key":"CANCEL1","itemType":"journalArticle","title":"cancelneedle paper"}}`),
	}); err != nil {
		t.Fatalf("seed item: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.SearchContext(ctx, "cancelneedle", 25); err == nil {
		t.Errorf("SearchContext with cancelled context returned nil error")
	}
	if _, err := s.SearchByTypeContext(ctx, "cancelneedle", "items", 25); err == nil {
		t.Errorf("SearchByTypeContext with cancelled context returned nil error")
	}
}

// TestGuardedDBReadMethodsRefuseWrites pins the ADR-0005 read contract: the
// four GuardedDB read methods only accept read statements, so a
// DELETE/UPDATE/INSERT (including INSERT ... RETURNING, which SQLite
// executes through a Query call) cannot bypass the single-writer lock. The
// comment- and case-smuggled forms prove the gate strips the same leading
// noise SQLite itself ignores before parsing.
func TestGuardedDBReadMethodsRefuseWrites(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "data.db")
	s, err := OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	if _, err := s.DB().Exec(`INSERT INTO resources (id, resource_type, data) VALUES ('seed', 'thing', '{}')`); err != nil {
		t.Fatalf("seed insert: %v", err)
	}
	writes := []string{
		`DELETE FROM resources WHERE id = 'seed'`,
		`UPDATE resources SET resource_type = 'hijacked' WHERE id = 'seed'`,
		`INSERT INTO resources (id, resource_type, data) VALUES ('evil', 'thing', '{}')`,
		`DELETE FROM resources WHERE id = 'seed' RETURNING id`,
		`-- setup` + "\n" + `DELETE FROM resources WHERE id = 'seed'`,
		`/* setup */ DELETE FROM resources WHERE id = 'seed'`,
		`delete from resources where id = 'seed'`,
	}
	writes = append(writes,
		`WITH r AS (SELECT id FROM resources) DELETE FROM resources WHERE id IN (SELECT id FROM r)`,
		`with x as (select 1) update resources set resource_type = 'hijacked'`,
		`WITH x AS (SELECT 1) INSERT INTO resources (id, resource_type, data) VALUES ('evil', 'thing', '{}')`,
		`WITH x AS (SELECT 1) REPLACE INTO resources (id, resource_type, data) VALUES ('seed', 'thing', '{}')`,
		`PRAGMA user_version = 99`,
		`PRAGMA journal_mode = DELETE`,
		`PRAGMA journal_mode(DELETE)`,
		`PRAGMA wal_checkpoint(TRUNCATE)`,
		`PRAGMA optimize`,
	)
	for _, stmt := range writes {
		if _, err := s.DB().Query(stmt); err == nil {
			t.Errorf("Query(%q) succeeded, want refusal", stmt)
		}
		if _, err := s.DB().QueryContext(context.Background(), stmt); err == nil {
			t.Errorf("QueryContext(%q) succeeded, want refusal", stmt)
		}
		if err := s.DB().QueryRow(stmt).Scan(new(int)); err == nil {
			t.Errorf("QueryRow(%q) scan succeeded, want refusal", stmt)
		}
		if err := s.DB().QueryRowContext(context.Background(), stmt).Scan(new(int)); err == nil {
			t.Errorf("QueryRowContext(%q) scan succeeded, want refusal", stmt)
		}
	}
	var count int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM resources WHERE id = 'seed'`).Scan(&count); err != nil {
		t.Fatalf("seed SELECT failed: %v", err)
	}
	if count != 1 {
		t.Fatalf("seed rows = %d, want 1 (no refused write may have landed)", count)
	}
}

// TestGuardedDBReadMethodsAcceptReadForms pins the allowlist side: plain
// SELECT, comment- and whitespace-prefixed SELECT, CTE-form SELECT, PRAGMA
// and EXPLAIN all still read through the guarded handle.
func TestGuardedDBReadMethodsAcceptReadForms(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "data.db")
	s, err := OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	if _, err := s.DB().Exec(`INSERT INTO resources (id, resource_type, data) VALUES ('seed', 'thing', '{}')`); err != nil {
		t.Fatalf("seed insert: %v", err)
	}
	reads := []struct {
		name string
		stmt string
		scan bool
		want int
	}{
		{"plain select", `SELECT COUNT(*) FROM resources`, true, 1},
		{"leading comment select", "  \n-- leading comment\n" + `SELECT COUNT(*) FROM resources`, true, 1},
		{"leading block select", `/* leading block */ SELECT COUNT(*) FROM resources`, true, 1},
		{"cte select", `WITH r AS (SELECT id FROM resources WHERE id = 'seed') SELECT COUNT(*) FROM r`, true, 1},
		{"cte with replace function", `WITH r AS (SELECT replace(id, 'x', 'y') AS id FROM resources WHERE id = 'seed') SELECT COUNT(*) FROM r`, true, 1},
		{"cte write keyword in literal", `WITH r AS (SELECT 'delete me' AS id FROM resources) SELECT COUNT(*) FROM r`, true, 1},
		{"pragma", `PRAGMA table_info(resources)`, false, 0},
		{"pragma user_version read", `PRAGMA user_version`, false, 0},
		{"explain", `EXPLAIN SELECT COUNT(*) FROM resources`, false, 0},
	}
	for _, r := range reads {
		t.Run(r.name, func(t *testing.T) {
			rows, err := s.DB().Query(r.stmt)
			if err != nil {
				t.Fatalf("Query = %v, want success", err)
			}
			rows.Close()
			rows, err = s.DB().QueryContext(context.Background(), r.stmt)
			if err != nil {
				t.Fatalf("QueryContext = %v, want success", err)
			}
			rows.Close()
			if !r.scan {
				return
			}
			var n int
			if err := s.DB().QueryRow(r.stmt).Scan(&n); err != nil {
				t.Fatalf("QueryRow scan = %v, want success", err)
			}
			if n != r.want {
				t.Fatalf("QueryRow count = %d, want %d", n, r.want)
			}
			if err := s.DB().QueryRowContext(context.Background(), r.stmt).Scan(&n); err != nil {
				t.Fatalf("QueryRowContext scan = %v, want success", err)
			}
			if n != r.want {
				t.Fatalf("QueryRowContext count = %d, want %d", n, r.want)
			}
		})
	}
}
