// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package store provides local SQLite persistence for zotio.
// Uses modernc.org/sqlite (pure Go, no CGO) for zero-dependency cross-compilation.
// FTS5 full-text search indexes are created for searchable content.
package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// StoreSchemaVersion is the on-disk schema version this binary understands.
// It is stamped into SQLite's PRAGMA user_version on fresh databases and
// checked on every open. Bump this whenever a migration changes table
// shape — adding columns, dropping indexes, changing FTS5 tokenizers —
// so an older binary refuses to open a newer database rather than silently
// producing wrong results against a schema it cannot read.
//
// Version 8 added `pending_writes.deleted` (ADR-0007). That bump is
// load-bearing rather than bookkeeping: the column changes what an existing
// pending_writes row MEANS. An older binary reads the table with a
// three-column SELECT, so it sees a deletion marker as a field-change marker
// carrying an empty change set, replays nothing, and upserts the very
// read-plane row the marker exists to suppress — silently resurrecting a
// permanently deleted item. During a staged rollout an older zotio on PATH is
// a normal state, so the version gate has to turn that into a loud refusal.
//
// Version 9 reaps orphaned resources_fts rows. ftsRowID has been changed twice
// (id-only multiplier hash, then sha256 over resource_type and id), and the
// writer deletes an index row by rowid before inserting the new document, so
// every row written under a superseded scheme survived as a second document
// for the same resource. A real 4906-item library carried two 'items'
// documents for 4063 of its items, and every reader that joins the index
// counted that item twice: `search` listed it twice, `items list --query`
// listed it twice and mis-paginated, and `items find --title` spent two of its
// five near-title suggestion slots on one item. Only the fulltext rows had
// ever been reaped (version 6), and only for that one resource type. This bump
// is what makes an existing mirror heal itself on open instead of asking the
// operator to delete it.
const StoreSchemaVersion = 9

// ErrNotFound identifies a resource read that found no matching row.
var ErrNotFound = errors.New("store: resource not found")

type Store struct {
	db *sql.DB
	// writeMu serializes all DB writes. Read paths bypass the lock and run
	// concurrently against WAL. Resource-level concurrency in internal/cli/sync.go
	// is one worker per resource (the len(resources)-sized work channel consumed
	// by the newSyncCmd pool via runSyncWorker) — read-then-write sequences
	// (e.g., GetSyncState → SaveSyncState) are race-free by construction within a resource.
	//
	// That argument does NOT extend across resources: concurrent workers do
	// share rows (items and items-trash always pair, and each item write
	// reconciles the opposite item state), so a read-then-write sequence whose
	// result depends on no other writer landing in between must hold the lock
	// across the whole sequence — see WithWriteLease.
	writeMu sync.Mutex

	upsertBatchHook func()
}

// OpenReadOnlyContext opens a ready SQLite store without ever migrating it.
// A first sync or migration publishes the required schema transactionally, so
// a concurrent reader can briefly see the prior (missing or old) schema. It
// waits a short, cancellable interval for that publication rather than handing
// an MCP query a transient "no such table" or "no such column" error.
func OpenReadOnlyContext(ctx context.Context, dbPath string) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, readOnlyReadinessTimeout())
	defer cancel()

	s, err := openReadOnlyStore(dbPath)
	if err != nil {
		return nil, err
	}
	s.db.SetMaxOpenConns(1)
	conn, err := s.db.Conn(probeCtx)
	if err != nil {
		s.Close()
		return nil, readinessOpenError(ctx, probeCtx, err)
	}
	if _, err := conn.ExecContext(probeCtx, fmt.Sprintf(`PRAGMA busy_timeout = %d`, max(readOnlyProbeBusyTimeout(probeCtx).Milliseconds(), 1))); err != nil {
		conn.Close()
		s.Close()
		return nil, readinessOpenError(ctx, probeCtx, err)
	}
	if err := s.waitForReadOnlyReadiness(ctx, probeCtx, conn); err != nil {
		conn.Close()
		s.Close()
		return nil, err
	}
	if _, err := conn.ExecContext(context.Background(), `PRAGMA busy_timeout = 10000`); err != nil {
		conn.Close()
		s.Close()
		return nil, fmt.Errorf("restoring read-only busy timeout: %w", err)
	}
	if err := conn.Close(); err != nil {
		s.Close()
		return nil, fmt.Errorf("releasing local store readiness connection: %w", err)
	}
	s.db.SetMaxOpenConns(2)
	if err := ctx.Err(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func readinessOpenError(ctx, probeCtx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("local store schema did not become ready within %s; run zotio sync to initialize or migrate it: %w", readOnlyReadinessTimeout(), err)
	}
	return fmt.Errorf("opening database (read-only): %w", err)
}

// OpenReadOnlyDiagnosticContext opens an existing store for diagnostic reads
// without migrating it or requiring the current query schema. It is for
// inspecting a partial or damaged store; normal local reads must use
// OpenReadOnlyContext so they retain its readiness requirements.
func OpenReadOnlyDiagnosticContext(ctx context.Context, dbPath string) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s, err := openReadOnlyStore(dbPath)
	if err != nil {
		return nil, err
	}
	if err := s.db.PingContext(ctx); err != nil {
		s.Close()
		return nil, fmt.Errorf("opening database (read-only): %w", err)
	}
	return s, nil
}

// OpenImmutableSnapshotContext opens an existing store with SQLite's
// immutable=1 URI flag. SQLite then takes no locks and never creates -wal or
// -shm sidecars, so callers that promise to leave the filesystem untouched
// (for example --dry-run previews) can read the main database file. Content
// still held only in an existing -wal file is not visible.
func OpenImmutableSnapshotContext(ctx context.Context, dbPath string) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", sqliteFileURI(dbPath)+"?mode=ro&immutable=1"+
		"&_pragma=foreign_keys(ON)"+
		"&_pragma=temp_store(MEMORY)")
	if err != nil {
		return nil, fmt.Errorf("opening database (immutable): %w", err)
	}
	db.SetMaxOpenConns(2)
	s := &Store{db: db}
	if err := s.db.PingContext(ctx); err != nil {
		s.Close()
		return nil, fmt.Errorf("opening database (immutable): %w", err)
	}
	return s, nil
}

// sqliteFileURI builds the "file:" URI prefix for dbPath. SQLite parses the
// path of a URI filename itself: '?' starts the query, '#' starts a fragment
// that is dropped, and '%HH' is percent-decoded. A data directory containing
// any of them would open a different file (or lose mode=ro) unless those
// three bytes are escaped. Every opener, writable and read-only, goes through
// here so all of them address the same file. A path that starts with "//" gets
// an empty authority, or SQLite would read its first segment as a host.
func sqliteFileURI(dbPath string) string {
	prefix := "file:"
	if strings.HasPrefix(dbPath, "//") {
		prefix = "file://"
	}
	return prefix + sqliteURIPathEscaper.Replace(dbPath)
}

var sqliteURIPathEscaper = strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")

func openReadOnlyStore(dbPath string) (*Store, error) {
	db, err := sql.Open("sqlite", sqliteFileURI(dbPath)+"?mode=ro"+
		"&_pragma=busy_timeout(10000)"+
		"&_pragma=foreign_keys(ON)"+
		"&_pragma=temp_store(MEMORY)"+
		"&_pragma=mmap_size(268435456)")
	if err != nil {
		return nil, fmt.Errorf("opening database (read-only): %w", err)
	}
	db.SetMaxOpenConns(2)
	return &Store{db: db}, nil
}

func readOnlyProbeBusyTimeout(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return readOnlyReadinessTimeout()
	}
	return min(time.Until(deadline), readOnlyReadinessTimeout())
}

// ownDatabaseName reports a file name zotio gives its own mirrors.
func ownDatabaseName(name string) bool {
	return name == "data.db" || name == "demo.db" || strings.HasPrefix(name, "data-group-")
}

// ErrForeignDatabase reports a database that zotio did not create.
var ErrForeignDatabase = errors.New("not a zotio mirror")

// refuseForeignDatabase rejects an existing database that has tables but none
// of zotio's, such as Zotero's own zotero.sqlite. The writable connection sets
// WAL mode in the file header before anything can read it, so the check runs
// first, on a connection that takes no lock and writes nothing. A file it cannot
// read, or whose tables are still in the WAL, is left to that connection.
func refuseForeignDatabase(ctx context.Context, dbPath string) error {
	if info, err := os.Stat(dbPath); err != nil || info.Size() == 0 {
		return nil
	}
	s, err := OpenImmutableSnapshotContext(ctx, dbPath)
	if err != nil {
		return ctx.Err()
	}
	defer s.Close()
	var tables, own int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(name IN ('resources', 'sync_state', 'pending_writes')), 0)
		 FROM sqlite_master WHERE type = 'table'`).Scan(&tables, &own); err != nil {
		return ctx.Err()
	}
	if tables > 0 && own == 0 {
		return fmt.Errorf("%s is %w: it holds the tables of another application, for example Zotero's own database, which zotio never writes; name another file or omit --db", dbPath, ErrForeignDatabase)
	}
	return nil
}

// OpenWithContext opens or creates the SQLite store at dbPath. The
// context is honored by the migration path: cancellation interrupts the
// retry-on-SQLITE_BUSY loop and propagates ctx.Err() back to the caller
// instead of waiting out the full migrationLockTimeout.
func OpenWithContext(ctx context.Context, dbPath string) (*Store, error) {
	dbDir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating db directory: %w", err)
	}
	// Tighten zotio's own data directory only. A --db path can name a file in
	// any folder of the user, whose mode is not zotio's to change.
	if filepath.Base(dbDir) == "zotio" && ownDatabaseName(filepath.Base(dbPath)) {
		if err := os.Chmod(dbDir, 0o700); err != nil {
			return nil, fmt.Errorf("securing db directory: %w", err)
		}
	}
	if filepath.Base(dbDir) != "zotio" || !ownDatabaseName(filepath.Base(dbPath)) {
		if err := refuseForeignDatabase(ctx, dbPath); err != nil {
			return nil, err
		}
	}
	// SQLite gives the WAL and SHM files the mode of the database file, so a new
	// file is private before SQLite opens it. An existing file is never opened
	// here: closing it would drop the locks this process holds on it.
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil {
			err = f.Close()
		}
		if err != nil && !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("creating database file: %w", err)
		}
	}

	// busy_timeout first: it governs how the pragmas after it behave under
	// contention, and the driver applies _pragma entries in order.
	//
	// _txlock=immediate makes BeginTx take the write lock up front. SQLite does
	// not call the busy handler when a DEFERRED transaction that has already
	// read upgrades to a write, so a read-first transaction would fail at once
	// with SQLITE_BUSY while another process writes. Every transaction on this
	// handle writes; the driver keeps ReadOnly transactions DEFERRED.
	db, err := sql.Open("sqlite", sqliteFileURI(dbPath)+
		"?_txlock=immediate"+
		"&_pragma=busy_timeout(5000)"+
		"&_pragma=journal_mode(WAL)"+
		"&_pragma=synchronous(NORMAL)"+
		"&_pragma=foreign_keys(ON)"+
		"&_pragma=temp_store(MEMORY)"+
		"&_pragma=mmap_size(268435456)")
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}

	// WAL mode + 2 connections allows one read cursor open while a second
	// query executes (e.g., analytics commands calling helpers during row
	// iteration). Writes are still serialized by SQLite's WAL lock.
	db.SetMaxOpenConns(2)

	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("running migrations: %w", err)
	}
	if err := os.Chmod(dbPath, 0o600); err != nil {
		db.Close()
		return nil, fmt.Errorf("securing database file: %w", err)
	}
	return s, nil
}

// RuntimePragmaNames are the connection settings worth reporting: the ones the
// concurrency and durability design depends on.
var RuntimePragmaNames = []string{"journal_mode", "busy_timeout", "synchronous", "foreign_keys"}

// RuntimePragmas reads the settings actually in force, rather than the ones
// the DSN asked for. Those diverged silently once already -- the DSN used a
// shorthand the pinned driver does not implement, so the store ran in
// rollback-journal mode with no busy timeout while every comment and code path
// assumed WAL. Reporting live state is what makes that visible.
func (s *Store) RuntimePragmas() (map[string]string, error) {
	pragmas := make(map[string]string, len(RuntimePragmaNames))
	for _, name := range RuntimePragmaNames {
		var value string
		if err := s.db.QueryRow("PRAGMA " + name).Scan(&value); err != nil {
			return nil, fmt.Errorf("reading pragma %s: %w", name, err)
		}
		pragmas[name] = value
	}
	return pragmas, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

// GuardedDB is the only gated ad-hoc SQL handle a Store exposes. It offers the
// read methods production callers need (doctor's cache inspection, preflight
// probes, import health checks) plus single-statement writes that serialize
// through the store's single-writer lock. It deliberately exposes no raw
// *sql.DB: no caller can Begin/Conn against the pool and interleave an
// auxiliary write with sync's batch transactions (ADR-0005). The GuardedDB read
// methods (Query, QueryContext, QueryRow, QueryRowContext) only accept
// read statements (SELECT, WITH-form SELECT, PRAGMA, EXPLAIN) and refuse
// anything else so a DELETE/UPDATE/INSERT ... RETURNING cannot slip a write
// through the read path that bypasses the single-writer lock. Writes belong
// in Exec/ExecContext/ExecWrite. Store.Query/QueryContext/QueryRowContext
// remain raw: they run no statement gate, so callers must pass fixed statements
// or (like the MCP sql tool) open read-only and pre-validate the text.
type GuardedDB struct {
	s *Store
}

// DB returns the store's guarded ad-hoc handle. Reads run through the
// store's busy-retry path and stay concurrent under WAL; writes run through
// ExecWrite and share the in-process serialization of every other writer.
// The returned handle must not be retained past Store.Close.
func (s *Store) DB() *GuardedDB {
	return &GuardedDB{s: s}
}

// Exec runs a single write statement under the store's write serialization
// lock. It is the contextless convenience over ExecWrite for callers with
// an explicit background-context contract (notably tests).
func (g *GuardedDB) Exec(query string, args ...any) (sql.Result, error) {
	return g.s.ExecWrite(context.Background(), query, args...)
}

// ExecContext runs a single write statement under the store's write
// serialization lock, honouring cancellation while waiting for the lock and
// while SQLite waits on the WAL writer.
func (g *GuardedDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return g.s.ExecWrite(ctx, query, args...)
}

// Query runs a read through the store's busy-retry path. Only read
// statements (SELECT, WITH, PRAGMA, EXPLAIN) are accepted; anything else is
// refused so a write cannot slip through the read path past the
// single-writer lock — use ExecWrite for those.
func (g *GuardedDB) Query(query string, args ...any) (*sql.Rows, error) {
	if err := validateGuardedRead(query); err != nil {
		return nil, err
	}
	return g.s.Query(query, args...)
}

// QueryContext runs a cancellable read through the store's busy-retry path.
// It enforces the same read-only statement gate as Query.
func (g *GuardedDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if err := validateGuardedRead(query); err != nil {
		return nil, err
	}
	return g.s.QueryContext(ctx, query, args...)
}

// QueryRow runs a single-row read. The returned row retries SQLite
// contention on Scan, like Store.QueryRowContext. A refused statement
// surfaces as the Scan error, since database/sql defers row errors until
// the caller consumes the row.
func (g *GuardedDB) QueryRow(query string, args ...any) *Row {
	if err := validateGuardedRead(query); err != nil {
		return &Row{store: g.s, ctx: context.Background(), query: query, args: args, err: err}
	}
	return g.s.QueryRowContext(context.Background(), query, args...)
}

// QueryRowContext runs a cancellable single-row read. Busy errors surface
// during Scan, so the scan itself is retried. A refused statement surfaces
// as the Scan error.
func (g *GuardedDB) QueryRowContext(ctx context.Context, query string, args ...any) *Row {
	if err := validateGuardedRead(query); err != nil {
		if ctx == nil {
			ctx = context.Background()
		}
		return &Row{store: g.s, ctx: ctx, query: query, args: args, err: err}
	}
	return g.s.QueryRowContext(ctx, query, args...)
}

// validateGuardedRead enforces the GuardedDB read contract: the statement
// must lead with SELECT, WITH, PRAGMA or EXPLAIN once leading whitespace
// and SQL comments are stripped, so a DELETE/UPDATE/INSERT (including
// INSERT ... RETURNING, which SQLite executes through a Query call) cannot
// bypass the single-writer lock. The keyword match is case-insensitive and
// requires a word boundary so a write hiding behind a read prefix (for
// example "-- setup\nDELETE ...") is still refused.
//
// A leading keyword alone cannot prove a statement is read-only, so two
// prefixes get a closer look: WITH is refused when its body carries a write
// keyword (a CTE-wrapped DELETE/UPDATE/INSERT), and PRAGMA is limited to a
// fixed set of read-only pragmas with no assignment, because many pragmas
// (journal_mode=, user_version=, ...) change database state. This is a
// conservative lexical gate, not a parser; read-only connections (mode=ro)
// remain the hard backstop.
func validateGuardedRead(query string) error {
	rest := stripGuardedReadPrefix(query)
	upper := strings.ToUpper(rest)
	for _, kw := range []string{"SELECT", "WITH", "PRAGMA", "EXPLAIN"} {
		if strings.HasPrefix(upper, kw) {
			if len(rest) != len(kw) && isGuardedReadIdentChar(rest[len(kw)]) {
				break
			}
			switch kw {
			case "WITH":
				if guardedBodyWrites(rest) {
					return fmt.Errorf("store: GuardedDB read methods refuse a WITH statement that contains a write; use ExecWrite for writes")
				}
			case "PRAGMA":
				if !guardedPragmaReadOnly(rest[len(kw):]) {
					return fmt.Errorf("store: GuardedDB read methods accept only read-only PRAGMA statements; use ExecWrite for writes")
				}
			}
			return nil
		}
	}
	return fmt.Errorf("store: GuardedDB read methods accept only SELECT, WITH, PRAGMA and EXPLAIN statements; use ExecWrite for writes")
}

// guardedReadPragmas are the pragmas GuardedDB reads may run. Each only
// reports state (with or without a table/index argument in parentheses).
var guardedReadPragmas = map[string]bool{
	"table_info":       true,
	"table_xinfo":      true,
	"table_list":       true,
	"index_list":       true,
	"index_info":       true,
	"index_xinfo":      true,
	"foreign_key_list": true,
	"database_list":    true,
	"collation_list":   true,
	"compile_options":  true,
	"user_version":     true,
	"schema_version":   true,
	"page_count":       true,
	"page_size":        true,
	"freelist_count":   true,
	"busy_timeout":     true,
	"journal_mode":     true,
	"synchronous":      true,
	"foreign_keys":     true,
	"encoding":         true,
}

// guardedPragmaReadOnly accepts "name" or "name(arg)" for an allowlisted
// pragma and refuses any assignment ("name = value") and any
// "name(value)" form of a pragma that is not an introspection pragma.
func guardedPragmaReadOnly(tail string) bool {
	tail = strings.TrimSpace(stripGuardedReadPrefix(tail))
	tail = strings.TrimRight(tail, "; \t\r\n")
	if strings.ContainsAny(tail, "=;") {
		return false
	}
	name, arg, hasArg := strings.Cut(tail, "(")
	name = strings.ToLower(strings.TrimSpace(name))
	// A schema qualifier ("main.table_info") is allowed.
	if _, after, ok := strings.Cut(name, "."); ok {
		name = after
	}
	if !guardedReadPragmas[name] {
		return false
	}
	if !hasArg {
		return true
	}
	// Parenthesised arguments are a read only for the introspection pragmas;
	// journal_mode(x), user_version(x) and friends assign.
	switch name {
	case "table_info", "table_xinfo", "index_list", "index_info", "index_xinfo", "foreign_key_list":
		return strings.HasSuffix(strings.TrimSpace(arg), ")") && !strings.ContainsAny(strings.TrimSuffix(strings.TrimSpace(arg), ")"), "()")
	}
	return false
}

// guardedWriteKeywords are the leading keywords of statements that change the
// database. A WITH statement carrying one of them is a CTE-wrapped write.
var guardedWriteKeywords = map[string]bool{
	"INSERT": true, "UPDATE": true, "DELETE": true, "DROP": true,
	"CREATE": true, "ALTER": true, "ATTACH": true, "DETACH": true,
	"VACUUM": true, "REINDEX": true,
}

// guardedBodyWrites reports whether stmt contains a write keyword outside
// quoted text and comments. REPLACE counts only as "REPLACE INTO", because
// replace() is a read-only scalar function.
func guardedBodyWrites(stmt string) bool {
	var prev string
	for i := 0; i < len(stmt); {
		c := stmt[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			i++
			for i < len(stmt) {
				if stmt[i] == c {
					if i+1 < len(stmt) && stmt[i+1] == c {
						i += 2
						continue
					}
					break
				}
				i++
			}
			i++
			prev = ""
		case c == '[':
			end := strings.IndexByte(stmt[i:], ']')
			if end < 0 {
				return false
			}
			i += end + 1
			prev = ""
		case strings.HasPrefix(stmt[i:], "--"):
			end := strings.IndexByte(stmt[i:], '\n')
			if end < 0 {
				return false
			}
			i += end + 1
		case strings.HasPrefix(stmt[i:], "/*"):
			end := strings.Index(stmt[i+2:], "*/")
			if end < 0 {
				return false
			}
			i += 2 + end + 2
		case isGuardedReadIdentChar(c):
			j := i
			for j < len(stmt) && isGuardedReadIdentChar(stmt[j]) {
				j++
			}
			tok := strings.ToUpper(stmt[i:j])
			if guardedWriteKeywords[tok] || (tok == "INTO" && prev == "REPLACE") {
				return true
			}
			prev = tok
			i = j
		default:
			i++
		}
	}
	return false
}

// stripGuardedReadPrefix removes the leading whitespace, statement
// separators and SQL comments SQLite itself skips before parsing the first
// keyword, so the read gate judges the same statement the driver runs.
func stripGuardedReadPrefix(s string) string {
	for {
		s = strings.TrimLeft(s, " \t\n\r\f\v;")
		switch {
		case strings.HasPrefix(s, "--"):
			if idx := strings.IndexByte(s, '\n'); idx >= 0 {
				s = s[idx+1:]
				continue
			}
			return ""
		case strings.HasPrefix(s, "/*"):
			if idx := strings.Index(s[2:], "*/"); idx >= 0 {
				s = s[2+idx+2:]
				continue
			}
			return ""
		default:
			return s
		}
	}
}

func isGuardedReadIdentChar(c byte) bool {
	return c == '_' || c == '$' ||
		(c >= '0' && c <= '9') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z')
}

// PingContext probes liveness without taking the writer lock.
func (g *GuardedDB) PingContext(ctx context.Context) error {
	return g.s.db.PingContext(ctx)
}

// writeLeaseKey carries the chain of already-held writeMu leases.
type writeLeaseKey struct{}

// writeLease is one link of the lease chain a context carries: a held lease on
// store, and the leases held by enclosing WithWriteLease calls on other stores.
// A chain (rather than a single value) lets nested leases on different Stores
// compose: an inner lease never hides an outer one.
type writeLease struct {
	store  *Store
	parent *writeLease
}

// holdsWriteLease reports whether ctx carries a lease on this store's
// writeMu, taken by WithWriteLease on the calling goroutine's behalf.
func (s *Store) holdsWriteLease(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	lease, _ := ctx.Value(writeLeaseKey{}).(*writeLease)
	for ; lease != nil; lease = lease.parent {
		if lease.store == s {
			return true
		}
	}
	return false
}

// WithWriteLease runs fn holding the store's single-writer lock, so a caller
// that must observe its own write — a read-before / write / read-after
// sequence whose result is only meaningful if nothing else wrote in between —
// is not interleaved with another in-process writer.
//
// Context-taking store writes called with the context fn receives see the
// lease and reuse the held lock instead of deadlocking on it. The lease is
// bound to this Store, so a write to any other Store still takes that store's
// own lock. Leases on different Stores nest: the context carries every lease
// held by enclosing calls. A write method that takes NO context cannot see the lease and must
// not be called inside fn: it waits for the lock fn holds. That covers the
// context-less wrappers (Upsert, UpsertBatch, UpsertMirroredWrite, ...) and
// the methods that lock writeMu directly (RecordPendingWrite, ReapResource,
// ReapMirroredItem, RestoreMirroredItem).
//
// fn must write on its own goroutine. A goroutine fn starts, or one that
// outlives it, inherits the lease without the lock's protection and must not
// write through the lease context.
//
// Reads stay lock-free and concurrent (ADR-0005): the lease serializes
// writers only.
func (s *Store) WithWriteLease(ctx context.Context, fn func(context.Context) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.holdsWriteLease(ctx) {
		return fn(ctx)
	}
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	outer, _ := ctx.Value(writeLeaseKey{}).(*writeLease)
	return fn(context.WithValue(ctx, writeLeaseKey{}, &writeLease{store: s, parent: outer}))
}

// acquireWrite serializes writers honouring cancellation. A plain
// writeMu.Lock ignores the context, so a cancelled sync stuck behind a slow
// writer would wait out the whole transaction; TryLock polling lets it fail
// fast with ctx.Err instead. A nil context reads as Background.
func (s *Store) acquireWrite(ctx context.Context) (release func(), err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// An enclosing WithWriteLease already holds writeMu for this goroutine;
	// writeMu is not reentrant, so re-locking it here would deadlock.
	if s.holdsWriteLease(ctx) {
		return func() {}, nil
	}
	if s.writeMu.TryLock() {
		return s.writeMu.Unlock, nil
	}
	backoff := 2 * time.Millisecond
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		if s.writeMu.TryLock() {
			return s.writeMu.Unlock, nil
		}
		if backoff < 20*time.Millisecond {
			backoff *= 2
		}
	}
}

// ExecWrite runs a write statement under the store's write serialization lock,
// so auxiliary writers (e.g. creators-audit ORCID evidence) share the same
// in-process serialization as sync's batch writers instead of racing them via
// a raw handle that bypasses writeMu. The lock wait honours ctx: a cancelled
// caller fails fast with ctx.Err instead of waiting out the holding writer.
func (s *Store) ExecWrite(ctx context.Context, query string, args ...any) (sql.Result, error) {
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.db.ExecContext(ctx, query, args...)
}

// SchemaVersion reads PRAGMA user_version, which is stamped by migrate().
// A zero value means the database predates the schema-version gate — not
// a bug, but the caller may want to warn.
func (s *Store) SchemaVersion() (int, error) {
	return s.SchemaVersionContext(context.Background())
}

// SchemaVersionContext is SchemaVersion bound to a request context.
func (s *Store) SchemaVersionContext(ctx context.Context) (int, error) {
	var v int
	if err := s.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		return 0, fmt.Errorf("read user_version: %w", err)
	}
	return v, nil
}

// ensureColumn adds a column to an existing table if it isn't already
// present. It is the upgrade-path safety valve for schema additions:
// CREATE TABLE IF NOT EXISTS is a no-op when the table already exists, so
// columns added by newer binaries (e.g. parent_id from the dependent-
// resources work) never land on databases created by older binaries —
// which then trip "no such column" when a follow-on CREATE INDEX runs.
//
// Skips silently if the table doesn't yet exist (fresh install — the
// CREATE TABLE migration will create it with the column already declared)
// or if the column already exists. Runs on the pinned migration
// connection so it sees the writes performed by the in-flight BEGIN
// IMMEDIATE transaction; using s.db here would route through the pool
// and BUSY against the holding writer under concurrent migrators.
func (s *Store) ensureColumn(ctx context.Context, conn *sql.Conn, table, column, decl string) error {
	var name string
	err := conn.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table,
	).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking table %s: %w", table, err)
	}

	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info("%s")`, table))
	if err != nil {
		return fmt.Errorf("table_info %s: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var n, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &n, &typ, &notnull, &dflt, &pk); err != nil {
			return fmt.Errorf("scan table_info %s: %w", table, err)
		}
		if n == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating table_info %s: %w", table, err)
	}

	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE "%s" ADD COLUMN "%s" %s`, table, column, decl)); err != nil {
		// A concurrent Open() may have added the column between our
		// PRAGMA check and this ALTER. SQLite returns SQLITE_ERROR with
		// "duplicate column name", which busy_timeout does not retry.
		// The DB is now in the desired state regardless of who won.
		if strings.Contains(err.Error(), "duplicate column name") {
			return nil
		}
		return fmt.Errorf("add column %s.%s: %w", table, column, err)
	}
	return nil
}

// backfillColumns adds columns that newer binaries declare but that
// pre-existing databases (created before those columns were added) lack.
// Must run before the migrations slice so that subsequent CREATE INDEX
// statements referencing the column can succeed against the upgraded
// table. Idempotent: safe to call on fresh DBs (table-not-found short-
// circuit) and on already-current DBs (column-exists short-circuit).
//
// Table names are emitted bare (no safeName) — ensureColumn double-quotes
// them at SQL emit time and uses parameter binding for the sqlite_master
// lookup, so the values flow as Go string literals first and SQL
// identifiers second. Wrapping with safeName here would embed literal
// double-quote characters into the Go string and break compilation for
// any spec whose dependent-resource snake_cased name is a SQL reserved
// word.
func (s *Store) backfillColumns(ctx context.Context, conn *sql.Conn) error {
	for _, c := range []struct{ table, column, decl string }{
		{table: "sync_state", column: "last_cursor", decl: "TEXT"},
		// Exact request identity for last_cursor. A pagination cursor is valid
		// only against the plane and filtered query that issued it.
		{table: "sync_state", column: "cursor_scope", decl: "TEXT"},
		{table: "sync_state", column: "last_synced_at", decl: "DATETIME"},
		{table: "sync_state", column: "total_count", decl: "INTEGER DEFAULT 0"},
		// Zotero incremental sync is keyed on an
		// integer library version (Last-Modified-Version), not a timestamp.
		{table: "sync_state", column: "library_version", decl: "INTEGER DEFAULT 0"},
		// Which plane issued library_version. Zotero's local desktop API and
		// api.zotero.org number versions independently, so a cursor from one is
		// meaningless against the other; without this the highest number ever
		// seen won the monotonic guard and froze incremental sync permanently.
		{table: "sync_state", column: "cursor_source", decl: "TEXT"},
		// When a sync pass last brought records back, as opposed to merely
		// running. "Cache: fresh" otherwise reported a recent poll for a mirror
		// that had received nothing in weeks.
		{table: "sync_state", column: "last_changed_at", decl: "DATETIME"},
		// indexed columns for dependent-resource sync
		// (annotations / attachments) so parent/type queries don't scan JSON.
		{table: "resources", column: "parent_key", decl: "TEXT"},
		{table: "resources", column: "item_type", decl: "TEXT"},
		{table: "resources", column: "annotation_color", decl: "TEXT"},
		{table: "resources", column: "item_date", decl: "TEXT"},
		// Deletion markers in pending_writes. A permanent delete lands on
		// api.zotero.org while reads come from the local desktop API, which
		// keeps listing the item until Zotero syncs the delete down; without a
		// marker recording "this key no longer exists", the next sync re-insert
		// resurrected the row (see ADR-0007).
		//
		// This IS the 7-to-8 migration: a database an older binary created has
		// the table without the column, and gains it here, before the
		// migrations slice and before the version stamp. The DEFAULT covers
		// its existing rows, which were all field-change markers and read back
		// as deleted=0. There is no accompanying data repair, so version 8 has
		// no `current < 8` block below.
		{table: "pending_writes", column: "deleted", decl: "INTEGER NOT NULL DEFAULT 0"},
	} {
		if err := s.ensureColumn(ctx, conn, c.table, c.column, c.decl); err != nil {
			return err
		}
	}
	return nil
}

// backfillIndexedColumnValues populates the dependent-resource columns for rows
// inserted before those columns existed. backfillColumns only ADDS the columns
// (leaving NULL for existing rows), which silently breaks every query that
// filters on them — e.g. `items audit` missing-pdf/missing-doi return 0 because
// `item_type IN (...)` never matches a NULL. The `item_type IS NULL` guard makes
// this a one-time, idempotent no-op on already-populated stores (insert writes
// ” rather than NULL for type-less rows like collections). The json paths
// mirror extractIndexedColumnsFromObj.
func (s *Store) backfillIndexedColumnValues(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, `
UPDATE resources SET
	item_type = COALESCE(json_extract(data, '$.data.itemType'), json_extract(data, '$.itemType'), ''),
	parent_key = COALESCE(json_extract(data, '$.data.parentItem'), json_extract(data, '$.parentItem'), ''),
	annotation_color = COALESCE(json_extract(data, '$.data.annotationColor'), json_extract(data, '$.annotationColor'), ''),
	item_date = COALESCE(json_extract(data, '$.data.dateModified'), json_extract(data, '$.dateModified'), json_extract(data, '$.data.date'), json_extract(data, '$.date'), '')
WHERE item_type IS NULL`)
	return err
}

// resourcesTablePKComposite reports whether the on-disk resources table uses the
// composite (resource_type, id) primary key. Older binaries created the table
// with an id-only PK, which both risks cross-resource-type id collisions (a tag
// named "annotation" vs the "annotation" itemType) and breaks the
// ON CONFLICT(resource_type, id) upsert. Returns (composite, exists).
func resourcesTablePKComposite(ctx context.Context, conn *sql.Conn) (composite bool, exists bool, err error) {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(resources)`)
	if err != nil {
		return false, false, err
	}
	defer rows.Close()
	pkCols := 0
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, false, err
		}
		exists = true
		if pk > 0 {
			pkCols++
		}
	}
	if err := rows.Err(); err != nil {
		return false, false, err
	}
	return pkCols >= 2, exists, nil
}

// rebuildResourcesPKIfNeeded upgrades a legacy id-only-PK resources table to the
// composite (resource_type, id) PK in place, preserving rows. No-op when the
// table is fresh or already composite. Runs inside the migration transaction
// after backfillColumns guarantees all columns exist; the migrations slice that
// follows recreates the (table-scoped) indexes dropped with the old table.
func (s *Store) rebuildResourcesPKIfNeeded(ctx context.Context, conn *sql.Conn) error {
	composite, exists, err := resourcesTablePKComposite(ctx, conn)
	if err != nil {
		return err
	}
	if !exists || composite {
		return nil
	}
	for _, stmt := range []string{
		`CREATE TABLE resources_pkfix (
			id TEXT NOT NULL,
			resource_type TEXT NOT NULL,
			data JSON NOT NULL,
			parent_key TEXT,
			item_type TEXT,
			annotation_color TEXT,
			item_date TEXT,
			synced_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (resource_type, id)
		)`,
		`INSERT OR IGNORE INTO resources_pkfix (id, resource_type, data, parent_key, item_type, annotation_color, item_date, synced_at, updated_at)
			SELECT id, resource_type, data, parent_key, item_type, annotation_color, item_date, synced_at, updated_at FROM resources`,
		`DROP TABLE resources`,
		`ALTER TABLE resources_pkfix RENAME TO resources`,
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("rebuilding resources primary key: %w", err)
		}
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	// One deadline covers acquiring the connection AND reading the schema
	// version. On a fresh DB the WAL-init race can BUSY either one — the
	// acquisition happens first, so leaving it unprotected while retrying the
	// SELECT below just moves the failure one line earlier. Sharing the budget
	// keeps the total bounded.
	deadline := time.Now().Add(migrationLockTimeout)

	var conn *sql.Conn
	if err := retryOnBusy(ctx, deadline, "acquiring migration connection", func() error {
		acquired, err := s.db.Conn(ctx)
		if err != nil {
			return err
		}
		conn = acquired
		return nil
	}); err != nil {
		return err
	}
	defer conn.Close()

	// Read user_version before the migration lock so an old binary
	// opening a newer-schema DB rejects immediately. WAL readers don't
	// normally block on writers, but the fresh-DB WAL-init race can BUSY
	// a SELECT — share the lock's deadline so total budget stays bounded.
	var current int
	if err := retryOnBusy(ctx, deadline, "reading schema version", func() error {
		return conn.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&current)
	}); err != nil {
		return err
	}
	if current > StoreSchemaVersion {
		return fmt.Errorf("database schema version %d is newer than supported version %d; upgrade the CLI binary or open an older database", current, StoreSchemaVersion)
	}

	migrations := []string{
		`CREATE TABLE IF NOT EXISTS resources (
			id TEXT NOT NULL,
			resource_type TEXT NOT NULL,
			data JSON NOT NULL,
			parent_key TEXT,
			item_type TEXT,
			annotation_color TEXT,
			item_date TEXT,
			synced_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (resource_type, id)
		)`, // parent_key/item_type/annotation_color/item_date.
		`CREATE INDEX IF NOT EXISTS idx_resources_type ON resources(resource_type)`,
		`CREATE INDEX IF NOT EXISTS idx_resources_synced ON resources(synced_at)`,
		// index the dependent-resource lookup columns.
		`CREATE INDEX IF NOT EXISTS idx_resources_parent_key ON resources(parent_key)`,
		`CREATE INDEX IF NOT EXISTS idx_resources_item_type ON resources(item_type)`,
		`CREATE TABLE IF NOT EXISTS sync_state (
			resource_type TEXT PRIMARY KEY,
			last_cursor TEXT,
			-- Exact plane and filtered-query identity for last_cursor.
			cursor_scope TEXT,
			last_synced_at DATETIME,
			total_count INTEGER DEFAULT 0,
			library_version INTEGER DEFAULT 0,
			-- Which plane issued library_version; see SaveLibraryVersion.
			cursor_source TEXT,
			-- When a pass last brought records back; see SaveSyncState.
			last_changed_at DATETIME
		)`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS resources_fts USING fts5(
			id, resource_type, content, tokenize='porter unicode61'
		)`,
		// pending_writes records a mutation that landed on the write plane
		// (api.zotero.org) but that the read plane (the local desktop API) has
		// not reported back yet. Sync pulls from the read plane, so without
		// this it re-applied the pre-write copy over the mirror and silently
		// rolled the write back for every later read. The table itself was
		// additive: an older binary that had never heard of it simply ignored
		// it, so introducing it needed no schema-version bump.
		//
		// deleted=1 turns the row into a DELETION marker: the key no longer
		// exists on the write plane, so a row the read plane still reports for
		// it must be dropped rather than merged (ADR-0007). changes is never
		// replayed there ('[]', or the parent a cascade went through) — a
		// deletion is not expressible as a field change, which is why the flag
		// is a column and not a sentinel inside the JSON.
		//
		// That column DID require a bump, to version 8, and the earlier "no
		// bump required" reasoning does not extend to it. An older binary does
		// not ignore this change: it still reads the table, with a SELECT that
		// omits the column, and therefore reads a deletion marker as a
		// field-change marker with an empty change set. It then stores the
		// read-plane row the marker exists to suppress. Reinterpreting an
		// existing row is a shape change, not an addition.
		`CREATE TABLE IF NOT EXISTS pending_writes (
			resource_type TEXT NOT NULL,
			id TEXT NOT NULL,
			changes JSON NOT NULL,
			written_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			deleted INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (resource_type, id)
		)`,
		// Repair: an empty list response was once stored keyed by its own resource
		// name, producing rows like (items-trash, '[]'). They surfaced in local
		// reads as an entry with no `data` object, breaking `jq '.results[].data'`.
		// Genuine singleton records are JSON objects, preserved by the json_type
		// guard.
		`DELETE FROM resources
		 WHERE id = resource_type
		   AND COALESCE(json_type(data), 'invalid') != 'object'`,
	}

	// Run every migration — including the column backfill and the
	// schema-version stamp — inside a single BEGIN IMMEDIATE transaction
	// pinned to one connection. IMMEDIATE acquires SQLite's RESERVED lock
	// at BEGIN time so concurrent migrators serialize on it instead of
	// racing per-statement and tripping SQLITE_BUSY despite busy_timeout.
	// modernc.org/sqlite's busy_timeout does not always cover write-write
	// contention at BEGIN/COMMIT time, so we retry both explicitly on
	// SQLITE_BUSY for up to migrationLockTimeout.
	return withMigrationLock(ctx, conn, deadline, func() error {
		// Re-read user_version inside the lock. This is load-bearing,
		// not paranoid: between the pre-lock read above and our
		// successful BEGIN IMMEDIATE, a newer-binary peer may have
		// committed a higher version stamp. Without this re-read, an
		// older binary (smaller StoreSchemaVersion) would proceed to
		// stamp its own lower version at the end of the closure,
		// silently downgrading user_version on a schema that's already
		// at the newer level. Future maintainers: leave this read in.
		var current int
		if err := conn.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&current); err != nil {
			return fmt.Errorf("reading schema version: %w", err)
		}
		if current > StoreSchemaVersion {
			return fmt.Errorf("database schema version %d is newer than supported version %d; upgrade the CLI binary or open an older database", current, StoreSchemaVersion)
		}

		if err := s.backfillColumns(ctx, conn); err != nil {
			return fmt.Errorf("backfilling columns: %w", err)
		}
		// upgrade a legacy id-only-PK resources table to the
		// composite (resource_type, id) PK so ON CONFLICT(resource_type, id) works
		// and cross-type ids cannot collide. No-op on fresh/already-composite DBs.
		if err := s.rebuildResourcesPKIfNeeded(ctx, conn); err != nil {
			return err
		}
		for _, m := range migrations {
			if _, err := conn.ExecContext(ctx, m); err != nil {
				return fmt.Errorf("migration failed: %w", err)
			}
		}
		if current < 6 {
			if err := reindexLegacyFulltextResources(ctx, conn); err != nil {
				return fmt.Errorf("reindexing legacy fulltext resources: %w", err)
			}
		}
		if current < 5 {
			if err := resetLegacyTagResources(ctx, conn); err != nil {
				return fmt.Errorf("resetting legacy tag resources: %w", err)
			}
		}
		if current < 4 {
			if err := reconcileExistingItemLifecycle(ctx, conn); err != nil {
				return fmt.Errorf("reconciling item lifecycle: %w", err)
			}
		}
		// populate the indexed columns for rows that
		// predate them; without this, item_type/parent_key stay NULL and break
		// the audit/query commands that filter on them.
		if err := s.backfillIndexedColumnValues(ctx, conn); err != nil {
			return fmt.Errorf("backfilling indexed column values: %w", err)
		}
		// pre-canonicalization archive
		// runs wrote items-top/collections-top as independent resource types.
		// New syncs fold those aliases into items/collections, so purge the
		// frozen alias resource/sync-state rows idempotently on open instead of
		// surfacing stale counts in status/doctor.
		if err := s.purgeAliasResources(ctx, conn); err != nil {
			return fmt.Errorf("purging alias resources: %w", err)
		}
		// Runs after the alias purge on purpose: an alias resource that is
		// about to be deleted must not be reindexed under its current rowid
		// first, and every earlier data migration has finished writing index
		// rows by here.
		if current < 9 {
			if err := reapOrphanedFTSIndexRows(ctx, conn); err != nil {
				return fmt.Errorf("reaping orphaned FTS index rows: %w", err)
			}
		}
		// run novel-feature auxiliary-table
		// migrations after the generated migrations and before the version
		// stamp, as migrateExtras documents. It owns the creator_orcids table
		// (with its name_hash and orcid indexes) and schema_sync_versions, which
		// SaveZoteroSchemaVersionContext writes.
		if err := s.migrateExtras(ctx, conn); err != nil {
			return err
		}
		// Stamp the current schema version only after all schema and data
		// migrations succeed. On an already-current DB this is a no-op write;
		// older and pre-gate databases are upgraded transactionally above.
		if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, StoreSchemaVersion)); err != nil {
			return fmt.Errorf("stamp user_version: %w", err)
		}
		return nil
	})
}

// reapOrphanedFTSIndexRows is the version-9 data migration. Every write path
// removes a resource's index row by `DELETE ... WHERE rowid = ftsRowID(type,
// id)` before inserting the new document, so a row written under a superseded
// rowid scheme is never addressed again: it stays in the index as a second,
// stale document for a resource that already has a current one. Readers join
// the index on (id, resource_type) rather than on rowid, so both documents
// match and the resource is returned twice.
//
// The repair deletes the rows whose rowid disagrees with the current scheme
// rather than rebuilding the whole index. A rebuild would have to re-read and
// re-render every resource document, including synced PDF bodies, which is
// most of the bytes in a large mirror — minutes of work and a WAL the size of
// the library, to reproduce documents that are already correct. It would also
// throw away any document whose `resources` row has since been deleted
// without deleting the resource, hiding rather than fixing an inconsistency.
// Reaping touches only the rows that are provably unreachable.
//
// Deleting alone is not enough. A resource that was last written by the older
// binary has its ONLY document under the stale rowid, and dropping it would
// silently make that resource unsearchable, so a resource left without a
// current document is reindexed here from its stored payload. A stale row
// whose resource no longer exists is pure residue and is simply dropped —
// that is how the pre-canonicalization items-top/collections-top index rows,
// which purgeAliasResources could not address by rowid, finally leave.
//
// The scan reads the whole index once, which is the price of finding rows that
// cannot be found by key. Only the mismatching triples are held in memory, so
// the cost is one pass and a slice proportional to the damage, not to the
// library.
func reapOrphanedFTSIndexRows(ctx context.Context, conn *sql.Conn) error {
	type orphanRow struct {
		rowid        int64
		id           string
		resourceType string
	}
	rows, err := conn.QueryContext(ctx, `SELECT rowid, id, resource_type FROM resources_fts`)
	if err != nil {
		return err
	}
	var orphans []orphanRow
	for rows.Next() {
		var rowid int64
		// A legacy row may hold NULL where a column is expected. NULL folds to
		// "" here, which cannot match any rowid the current scheme produces
		// for a real resource, so such a row is reaped like any other orphan
		// and finds no payload to reindex from.
		var id, resourceType sql.NullString
		if err := rows.Scan(&rowid, &id, &resourceType); err != nil {
			_ = rows.Close()
			return err
		}
		if rowid == ftsRowID(resourceType.String, id.String) {
			continue
		}
		orphans = append(orphans, orphanRow{rowid: rowid, id: id.String, resourceType: resourceType.String})
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, orphan := range orphans {
		if _, err := conn.ExecContext(ctx, `DELETE FROM resources_fts WHERE rowid = ?`, orphan.rowid); err != nil {
			return err
		}
		current := ftsRowID(orphan.resourceType, orphan.id)
		var present int
		if err := conn.QueryRowContext(ctx,
			`SELECT count(*) FROM resources_fts WHERE rowid = ?`, current,
		).Scan(&present); err != nil {
			return err
		}
		if present > 0 {
			continue
		}
		var data string
		err := conn.QueryRowContext(ctx,
			`SELECT data FROM resources WHERE resource_type = ? AND id = ?`,
			orphan.resourceType, orphan.id,
		).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO resources_fts (rowid, id, resource_type, content) VALUES (?, ?, ?, ?)`,
			current, orphan.id, orphan.resourceType,
			buildSearchDocument(orphan.resourceType, json.RawMessage(data)),
		); err != nil {
			return err
		}
	}
	return nil
}

// reindexLegacyFulltextResources is the version-6 data migration. Earlier
// versions indexed the raw fulltext JSON, and some used an older FTS rowid
// algorithm. Remove every legacy fulltext index row, then rebuild one PDF body
// at a time so large libraries do not materialize every document in memory.
func reindexLegacyFulltextResources(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `SELECT rowid FROM resources_fts WHERE resource_type = 'fulltext'`)
	if err != nil {
		return err
	}
	var legacyRowIDs []int64
	for rows.Next() {
		var rowid int64
		if err := rows.Scan(&rowid); err != nil {
			_ = rows.Close()
			return err
		}
		legacyRowIDs = append(legacyRowIDs, rowid)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, rowid := range legacyRowIDs {
		if _, err := conn.ExecContext(ctx, `DELETE FROM resources_fts WHERE rowid = ?`, rowid); err != nil {
			return err
		}
	}

	var lastResourceRowID int64
	for {
		var resourceRowID int64
		var id, data string
		err := conn.QueryRowContext(ctx, `
SELECT rowid, id, data
FROM resources
WHERE resource_type = 'fulltext' AND rowid > ?
ORDER BY rowid
LIMIT 1`, lastResourceRowID).Scan(&resourceRowID, &id, &data)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO resources_fts (rowid, id, resource_type, content) VALUES (?, ?, 'fulltext', ?)`,
			ftsRowID("fulltext", id), id, buildSearchDocument("fulltext", json.RawMessage(data)),
		); err != nil {
			return err
		}
		lastResourceRowID = resourceRowID
	}
}

// resetLegacyTagResources invalidates the name-keyed tag cache. That cache has
// already collapsed same-name manual and automatic rows, so no data migration
// can restore the missing row. Removing its sync checkpoint forces the next
// tag sync to hydrate both typed identities from Zotero.
func resetLegacyTagResources(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `SELECT rowid FROM resources_fts WHERE resource_type = 'tags'`)
	if err != nil {
		return err
	}
	var rowids []int64
	for rows.Next() {
		var rowid int64
		if err := rows.Scan(&rowid); err != nil {
			_ = rows.Close()
			return err
		}
		rowids = append(rowids, rowid)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, rowid := range rowids {
		if _, err := conn.ExecContext(ctx, `DELETE FROM resources_fts WHERE rowid = ?`, rowid); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM resources WHERE resource_type = 'tags'`); err != nil {
		return err
	}
	hasResourceType, err := tableHasColumn(ctx, conn, "sync_state", "resource_type")
	if err != nil {
		return err
	}
	if hasResourceType {
		if _, err := conn.ExecContext(ctx, `DELETE FROM sync_state WHERE resource_type = 'tags'`); err != nil {
			return err
		}
	} else {
		hasID, err := tableHasColumn(ctx, conn, "sync_state", "id")
		if err != nil {
			return err
		}
		if hasID {
			if _, err := conn.ExecContext(ctx, `DELETE FROM sync_state WHERE id = 'tags'`); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) purgeAliasResources(ctx context.Context, conn *sql.Conn) error {
	aliases := []string{"items-top", "collections-top"}
	hasSyncStateResourceType, err := tableHasColumn(ctx, conn, "sync_state", "resource_type")
	if err != nil {
		return err
	}
	for _, resourceType := range aliases {
		rows, err := conn.QueryContext(ctx, `SELECT id FROM resources WHERE resource_type = ?`, resourceType)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, id := range ids {
			if _, err := conn.ExecContext(ctx, `DELETE FROM resources_fts WHERE rowid = ?`, ftsRowID(resourceType, id)); err != nil {
				fmt.Fprintf(os.Stderr, "warning: FTS alias cleanup failed for %s/%s: %v\n", resourceType, id, err)
			}
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM resources WHERE resource_type = ?`, resourceType); err != nil {
			return err
		}
		if hasSyncStateResourceType {
			if _, err := conn.ExecContext(ctx, `DELETE FROM sync_state WHERE resource_type = ?`, resourceType); err != nil {
				return err
			}
		}
	}
	return nil
}

// reconcileExistingItemLifecycle is the version-4 data migration. It runs on
// the pinned connection while migrate holds BEGIN IMMEDIATE, so each losing
// resource and its deterministic FTS row disappear in the same migration
// transaction. Reading all conflicts before deleting also keeps cursor
// lifetimes separate from writes for SQLite driver portability.
func reconcileExistingItemLifecycle(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `
SELECT live.id, live.data, trash.data
FROM resources AS live
JOIN resources AS trash ON trash.id = live.id
WHERE live.resource_type = 'items'
  AND trash.resource_type = 'items-trash'`)
	if err != nil {
		return err
	}
	type conflict struct {
		id        string
		liveData  string
		trashData string
	}
	var conflicts []conflict
	for rows.Next() {
		var item conflict
		if err := rows.Scan(&item.id, &item.liveData, &item.trashData); err != nil {
			rows.Close()
			return err
		}
		conflicts = append(conflicts, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for _, item := range conflicts {
		var live, trash map[string]any
		if err := json.Unmarshal([]byte(item.liveData), &live); err != nil {
			return fmt.Errorf("reconcile lifecycle: unmarshal live item %s: %w", item.id, err)
		}
		if err := json.Unmarshal([]byte(item.trashData), &trash); err != nil {
			return fmt.Errorf("reconcile lifecycle: unmarshal trash item %s: %w", item.id, err)
		}
		loserType := "items"
		if zoteroObjectVersion(live) > zoteroObjectVersion(trash) {
			loserType = "items-trash"
		}
		if _, err := conn.ExecContext(ctx,
			`DELETE FROM resources WHERE resource_type = ? AND id = ?`,
			loserType, item.id,
		); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx,
			`DELETE FROM resources_fts WHERE rowid = ?`,
			ftsRowID(loserType, item.id),
		); err != nil {
			return err
		}
	}
	return nil
}

func tableHasColumn(ctx context.Context, queryer schemaQueryer, table, column string) (bool, error) {
	rows, err := queryer.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info("%s")`, table))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

const (
	migrationLockTimeout    = 30 * time.Second
	migrationLockBackoffMin = 5 * time.Millisecond
	migrationLockBackoffMax = 100 * time.Millisecond
)

// withMigrationLock runs fn inside a BEGIN IMMEDIATE / COMMIT pair on
// conn, retrying both BEGIN and COMMIT on SQLITE_BUSY against the
// caller-provided deadline. Sharing the deadline with the pre-lock
// version read keeps total Open() latency bounded by a single budget.
// The real upper bound is deadline + one trailing backoff interval
// (≤100ms) + the driver's busy_timeout for the in-flight Exec, since
// the deadline is checked after each failed attempt rather than as a
// hard wall-clock cutoff. fn must use conn (not s.db) so its writes
// participate in the held transaction.
func withMigrationLock(ctx context.Context, conn *sql.Conn, deadline time.Time, fn func() error) error {
	if err := execWithBusyRetry(ctx, conn, "BEGIN IMMEDIATE", "begin migration transaction", deadline); err != nil {
		return err
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		// ROLLBACK uses context.Background() so caller-context cancellation
		// can't strand the connection in an open transaction. A failed
		// rollback is rare on local SQLite (broken file handle, fatal
		// driver error) but worth surfacing — silent swallow leaves a
		// pinned connection returned to the pool with state that will
		// confuse later queries.
		if _, rerr := conn.ExecContext(context.Background(), "ROLLBACK"); rerr != nil {
			fmt.Fprintf(os.Stderr, "warning: store migration rollback failed: %v\n", rerr)
		}
	}()

	if err := fn(); err != nil {
		return err
	}

	if err := execWithBusyRetry(ctx, conn, "COMMIT", "commit migration transaction", deadline); err != nil {
		return err
	}
	committed = true
	return nil
}

// execWithBusyRetry runs stmt on conn and retries on SQLITE_BUSY until
// deadline. It covers BEGIN IMMEDIATE and COMMIT contention;
// modernc.org/sqlite's busy_timeout does not reliably cover either when
// multiple connections race for the WAL write lock.
func execWithBusyRetry(ctx context.Context, conn *sql.Conn, stmt, label string, deadline time.Time) error {
	return retryOnBusy(ctx, deadline, label, func() error {
		_, err := conn.ExecContext(ctx, stmt)
		return err
	})
}

// retryOnBusy runs op and retries it on SQLITE_BUSY/LOCKED until
// deadline. The same retry shape covers Exec, Query, and any other
// SQLite call that can race the WAL writer lock — including the
// pre-lock user_version read, where the WAL initialization race on a
// fresh DB can BUSY a SELECT that should otherwise succeed under WAL
// reader/writer concurrency.
func retryOnBusy(ctx context.Context, deadline time.Time, label string, op func() error) error {
	backoff := migrationLockBackoffMin
	for {
		err := op()
		if err == nil {
			return nil
		}
		if !isSQLiteBusy(err) {
			return fmt.Errorf("%s: %w", label, err)
		}
		if time.Now().After(deadline) {
			// The label carries the operation context (e.g. "begin
			// migration transaction", "reading schema version") — we
			// don't hardcode "waiting for write lock" because pre-lock
			// reads also flow through this helper.
			return fmt.Errorf("%s: timed out after %s under SQLite contention: %w", label, migrationLockTimeout, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", label, ctx.Err())
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, migrationLockBackoffMax)
	}
}

// isSQLiteBusy reports whether err is a retryable SQLite lock condition.
// Covers both the file-level WAL writer race (SQLITE_BUSY / "database is
// locked") and the table-level shared-cache contention (SQLITE_LOCKED /
// "database table is locked"). The match is on the error string because
// modernc.org/sqlite does not export an error type the generated code
// can switch on without dragging the driver package into every store
// consumer.
func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") ||
		strings.Contains(msg, "SQLITE_LOCKED") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

// upsertGenericResourceTx reports written=false when the version-monotonic
// guard retained a newer stored row, so callers can count rows that actually
// landed rather than rows they merely offered. Statements run with ctx so a
// cancelled sync aborts the batch instead of writing past its deadline; the
// caller's transaction rollback then discards the whole batch.
func (s *Store) upsertGenericResourceTx(ctx context.Context, tx *sql.Tx, resourceType, id string, data json.RawMessage, obj map[string]any) (written bool, err error) {
	// populate indexed dependent-resource columns from the
	// payload so annotation/attachment queries avoid scanning JSON. Non-item
	// rows (collections, tags) leave these empty, which is harmless.
	// Reuse the caller's already-unmarshaled obj (UpsertContext for items and
	// UpsertBatch) instead of parsing the same payload a second time. The
	// caller-keyed paths (UpsertKeyed batch, mirrored create/reconcile writes)
	// and non-item UpsertContext calls pass nil and use the raw-bytes extractor.
	var parentKey, itemType, color, itemDate string
	if obj != nil {
		parentKey, itemType, color, itemDate = extractIndexedColumnsFromObj(obj)
	} else {
		parentKey, itemType, color, itemDate = extractIndexedColumns(data)
	}
	// Same-resource writes are version-monotonic: an out-of-order or concurrent
	// write carrying an OLDER Zotero version must not clobber a newer row that is
	// already persisted. The guard is evaluated atomically inside the statement,
	// so it holds across concurrent processes (which each open their own Store
	// and share no in-process writeMu). The effective version is defined by
	// zoteroObjectVersion; keep this SQL guard in lockstep with its top-level
	// version and nested data.version fallback. Rows lacking a version (or equal
	// versions) still update, preserving the prior always-overwrite behavior.
	res, execErr := tx.ExecContext(ctx,
		`INSERT INTO resources (id, resource_type, data, parent_key, item_type, annotation_color, item_date, synced_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(resource_type, id) DO UPDATE SET data = excluded.data, parent_key = excluded.parent_key, item_type = excluded.item_type, annotation_color = excluded.annotation_color, item_date = excluded.item_date, synced_at = excluded.synced_at, updated_at = excluded.updated_at
		 WHERE COALESCE(json_extract(excluded.data, '$.version'), json_extract(excluded.data, '$.data.version')) IS NULL
		    OR COALESCE(json_extract(resources.data, '$.version'), json_extract(resources.data, '$.data.version')) IS NULL
		    OR CAST(COALESCE(json_extract(excluded.data, '$.version'), json_extract(excluded.data, '$.data.version')) AS INTEGER) >= CAST(COALESCE(json_extract(resources.data, '$.version'), json_extract(resources.data, '$.data.version')) AS INTEGER)`,
		id, resourceType, string(data), parentKey, itemType, color, itemDate, time.Now(), time.Now(),
	)
	if execErr != nil {
		return false, execErr
	}
	// A retained older version is a no-op update (0 rows affected); leave the
	// existing FTS document in place so it stays consistent with the kept row.
	if affected, aerr := res.RowsAffected(); aerr == nil && affected == 0 {
		return false, nil
	}

	ftsRowid := ftsRowID(resourceType, id)
	// FTS maintenance is part of the row's write contract: Store.Search joins
	// resources_fts, so a row committed without its index entry is silently
	// unsearchable. Fail the enclosing transaction on any FTS error instead of
	// logging and continuing — resource row and FTS document are all-or-nothing.
	// A DELETE that matches no rowid is not an error in SQLite, so this only
	// fires on genuine corruption/lock. Explicit rowid is used for FTS5
	// compatibility with modernc.org/sqlite (DELETE WHERE column=? may not work).
	if _, err = tx.ExecContext(ctx, `DELETE FROM resources_fts WHERE rowid = ?`, ftsRowid); err != nil {
		return false, fmt.Errorf("fts index cleanup for %s/%s: %w", resourceType, id, err)
	}

	var searchDocument string
	if obj != nil {
		searchDocument = buildSearchDocumentFromObj(resourceType, data, obj)
	} else {
		searchDocument = buildSearchDocument(resourceType, data)
	}
	if _, err = tx.ExecContext(ctx,
		`INSERT INTO resources_fts (rowid, id, resource_type, content)
		 VALUES (?, ?, ?, ?)`,
		// index a curated Zotero-aware document for items
		// instead of the raw JSON blob (raw JSON retained for other types).
		ftsRowid, id, resourceType, searchDocument,
	); err != nil {
		return false, fmt.Errorf("fts index update for %s/%s: %w", resourceType, id, err)
	}

	return true, nil
}

// reconcileItemLifecycleTx enforces the single canonical item state after an
// items or items-trash row has been written. Item sync invalidates foreign
// versions on both sides before publishing. A versionless row cannot outrank
// a versioned observation. Trash wins equal versions (including when neither
// has a version) so a late live page cannot resurrect a deletion.
//
// written is upsertGenericResourceTx's result. When the version-monotonic guard
// rejected the offered payload, the stored row is the one that must be
// arbitrated: comparing the rejected, older payload against the opposite state
// would pick the NEWER stored row as the loser and delete it. The persisted
// row is read back inside the transaction and stands in for the offer.
func reconcileItemLifecycleTx(ctx context.Context, tx *sql.Tx, resourceType, id string, written bool, incoming map[string]any) error {
	if resourceType != "items" && resourceType != "items-trash" {
		return nil
	}
	if !written {
		var storedData string
		err := tx.QueryRowContext(ctx,
			`SELECT data FROM resources WHERE resource_type = ? AND id = ?`,
			resourceType, id,
		).Scan(&storedData)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading retained item state %s/%s: %w", resourceType, id, err)
		}
		incoming = nil
		if err := json.Unmarshal([]byte(storedData), &incoming); err != nil {
			return fmt.Errorf("reconcile lifecycle: unmarshal retained item state %s/%s: %w", resourceType, id, err)
		}
	}
	oppositeType := "items"
	if resourceType == "items" {
		oppositeType = "items-trash"
	}

	var oppositeData string
	err := tx.QueryRowContext(ctx,
		`SELECT data FROM resources WHERE resource_type = ? AND id = ?`,
		oppositeType, id,
	).Scan(&oppositeData)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading opposite item state %s/%s: %w", oppositeType, id, err)
	}

	var opposite map[string]any
	if err := json.Unmarshal([]byte(oppositeData), &opposite); err != nil {
		return fmt.Errorf("reconcile lifecycle: unmarshal opposite item state %s/%s: %w", oppositeType, id, err)
	}
	incomingVersion := zoteroObjectVersion(incoming)
	oppositeVersion := zoteroObjectVersion(opposite)
	loserType := resourceType
	switch {
	case oppositeVersion <= 0:
		if incomingVersion > 0 || resourceType == "items-trash" {
			loserType = oppositeType
		}
	case incomingVersion > 0 && (incomingVersion > oppositeVersion ||
		(incomingVersion == oppositeVersion && resourceType == "items-trash")):
		loserType = oppositeType
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM resources WHERE resource_type = ? AND id = ?`,
		loserType, id,
	); err != nil {
		return fmt.Errorf("deleting losing item state %s/%s: %w", loserType, id, err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM resources_fts WHERE rowid = ?`,
		ftsRowID(loserType, id),
	); err != nil {
		return fmt.Errorf("deleting losing item FTS row %s/%s: %w", loserType, id, err)
	}
	return nil
}

func zoteroObjectVersion(obj map[string]any) float64 {
	if obj == nil {
		return 0
	}
	if version, ok := obj["version"]; ok {
		value, _ := version.(float64)
		return value
	}
	if data, ok := obj["data"].(map[string]any); ok {
		value, _ := data["version"].(float64)
		return value
	}
	return 0
}

// extractIndexedColumns pulls the indexed dependent-resource columns out of a
// stored item payload. Zotero item objects nest the real fields under a "data"
// sub-object ({key, version, data:{itemType, parentItem, ...}}); this descends
// into "data" when present and falls back to the top level otherwise. Missing
// fields yield empty strings.
func extractIndexedColumns(data json.RawMessage) (parentKey, itemType, color, itemDate string) {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return "", "", "", ""
	}
	return extractIndexedColumnsFromObj(obj)
}

// extractIndexedColumnsFromObj is the map-based core of extractIndexedColumns,
// letting the batch upsert path reuse the object it already unmarshaled instead
// of parsing the same payload twice.
func extractIndexedColumnsFromObj(obj map[string]any) (parentKey, itemType, color, itemDate string) {
	fields := obj
	if inner, ok := obj["data"].(map[string]any); ok {
		fields = inner
	}
	asStr := func(v any) string {
		s, _ := v.(string)
		return s
	}
	parentKey = asStr(LookupFieldValue(fields, "parent_item"))
	itemType = asStr(LookupFieldValue(fields, "item_type"))
	color = asStr(LookupFieldValue(fields, "annotation_color"))
	itemDate = asStr(LookupFieldValue(fields, "date_modified"))
	if itemDate == "" {
		itemDate = asStr(LookupFieldValue(fields, "date"))
	}
	return parentKey, itemType, color, itemDate
}

func buildSearchDocumentFromObj(resourceType string, data json.RawMessage, obj map[string]any) string {
	if resourceType == "fulltext" {
		return fulltextSearchContent(obj)
	}
	named := namedSearchFields[resourceType]
	if resourceType != "items" && named == nil {
		return string(data)
	}
	fields := obj
	if inner, ok := obj["data"].(map[string]any); ok {
		fields = inner
	}
	if named != nil {
		values := make([]string, 0, len(named))
		for _, f := range named {
			if v, ok := fields[f].(string); ok {
				values = append(values, v)
			}
		}
		return strings.Join(values, " ")
	}

	var parts []string
	add := func(v any) {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			parts = append(parts, s)
		}
	}

	add(obj["key"])
	for _, f := range itemSearchFields {
		add(fields[f])
	}
	if creators, ok := fields["creators"].([]any); ok {
		for _, c := range creators {
			if cm, ok := c.(map[string]any); ok {
				add(cm["firstName"])
				add(cm["lastName"])
				add(cm["name"])
			}
		}
	}
	if tags, ok := fields["tags"].([]any); ok {
		for _, t := range tags {
			if tm, ok := t.(map[string]any); ok {
				add(tm["tag"])
			}
		}
	}

	doc := strings.Join(parts, " ")
	if strings.TrimSpace(doc) == "" {
		return string(data)
	}
	return doc
}

func (s *Store) Upsert(resourceType, id string, data json.RawMessage) error {
	return s.UpsertContext(context.Background(), resourceType, id, data)
}

// UpsertContext stores one record honouring cancellation. A cancelled context
// rolls the transaction back, so the row and its FTS document land together
// or not at all.
func (s *Store) UpsertContext(ctx context.Context, resourceType, id string, data json.RawMessage) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var obj map[string]any
	if resourceType == "items" || resourceType == "items-trash" {
		if err := json.Unmarshal(data, &obj); err != nil {
			return fmt.Errorf("upsert %s/%s: unmarshal item payload: %w", resourceType, id, err)
		}
	}
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	written, err := s.upsertGenericResourceTx(ctx, tx, resourceType, id, data, obj)
	if err != nil {
		return err
	}
	if err := reconcileItemLifecycleTx(ctx, tx, resourceType, id, written, obj); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

// UpsertKeyed inserts or replaces multiple records whose primary keys come from
// the caller (not the payload) in a single transaction. It fits resources whose
// id is carried by the request path rather than the body — e.g. per-item
// fulltext, where the response is {content, indexedChars, ...} with no id field.
// Uses a single batched transaction instead of one writeMu-serialized Upsert
// per item, avoiding many tiny transactions and lock contention.
//
// The returned count is rows that actually landed, matching UpsertBatch: the
// version-monotonic guard retains a newer stored row and writes nothing, so a
// caller that counted the ids it offered overstated its sync totals.
func (s *Store) UpsertKeyed(resourceType string, ids []string, data []json.RawMessage) (int, error) {
	return s.UpsertKeyedContext(context.Background(), resourceType, ids, data)
}

// UpsertKeyedContext stores a caller-keyed batch honouring cancellation. A
// cancelled context rolls the transaction back, so no half-written batch
// survives: rows the plane sent either all land or none do.
func (s *Store) UpsertKeyedContext(ctx context.Context, resourceType string, ids []string, data []json.RawMessage) (int, error) {
	return s.upsertKeyedContext(ctx, resourceType, ids, data, nil)
}

// UpsertFulltextContext stores public fulltext payloads and private resume
// metadata atomically, skipping permanently deleted attachments. Metadata rows
// never enter the public search index.
func (s *Store) UpsertFulltextContext(ctx context.Context, ids []string, data []json.RawMessage, source string, versions map[string]int) (int, error) {
	metadata := make([]json.RawMessage, len(ids))
	for i, id := range ids {
		var err error
		metadata[i], err = json.Marshal(struct {
			Source  string `json:"source"`
			Version int    `json:"fulltextVersion"`
		}{source, versions[id]})
		if err != nil {
			return 0, err
		}
	}
	return s.upsertKeyedContext(ctx, "fulltext", ids, data, metadata)
}

func (s *Store) upsertKeyedContext(ctx context.Context, resourceType string, ids []string, data, metadata []json.RawMessage) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(ids) != len(data) {
		return 0, fmt.Errorf("UpsertKeyed: ids/data length mismatch (%d vs %d)", len(ids), len(data))
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("starting keyed batch transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var stored int
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if resourceType == "fulltext" {
			// The attachment may have been reaped after the fetch started.
			// Check in the same transaction that publishes its text and metadata.
			var deleted bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM pending_writes WHERE id = ?
				AND resource_type IN ('items', 'items-trash') AND deleted = 1
			)`, id).Scan(&deleted); err != nil {
				return 0, fmt.Errorf("reading deletion marker for fulltext/%s: %w", id, err)
			}
			if deleted {
				continue
			}
		}
		written, err := s.upsertGenericResourceTx(ctx, tx, resourceType, id, data[i], nil)
		if err != nil {
			return 0, fmt.Errorf("upserting %s/%s: %w", resourceType, id, err)
		}
		if written {
			if metadata != nil {
				if _, err := tx.ExecContext(ctx, `INSERT INTO resources (resource_type, id, data)
					VALUES ('fulltext-versions', ?, ?)
					ON CONFLICT(resource_type, id) DO UPDATE SET data = excluded.data,
					synced_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP`,
					id, string(metadata[i])); err != nil {
					return 0, fmt.Errorf("persisting fulltext resume metadata for %s: %w", id, err)
				}
			}
			stored++
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return stored, nil
}

func (s *Store) Get(resourceType, id string) (json.RawMessage, error) {
	return s.GetContext(context.Background(), resourceType, id)
}

// GetContext is Get bound to a request context, so a cancelled MCP or CLI
// read stops the SQLite lookup instead of running it to completion.
func (s *Store) GetContext(ctx context.Context, resourceType, id string) (json.RawMessage, error) {
	var data string
	err := s.QueryRowContext(ctx,
		`SELECT data FROM resources WHERE resource_type = ? AND id = ?`,
		resourceType, id,
	).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s/%s", ErrNotFound, resourceType, id)
	}
	if err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}

// SchemaItemTypes returns the cached global /itemTypes rows.
func (s *Store) SchemaItemTypes() ([]json.RawMessage, error) {
	return s.List("schema", -1)
}

// SchemaItemTypeFields returns the cached /itemTypeFields row for itemType.
func (s *Store) SchemaItemTypeFields(itemType string) (json.RawMessage, error) {
	return s.Get("schema-item-type-fields", itemType)
}

// SchemaItemTypeCreatorTypes returns the cached /itemTypeCreatorTypes row for itemType.
func (s *Store) SchemaItemTypeCreatorTypes(itemType string) (json.RawMessage, error) {
	return s.Get("schema-item-type-creator-types", itemType)
}

// SaveZoteroSchemaVersionContext records the Zotero-Schema-Version used to
// populate a schema resource, honouring cancellation while waiting on the
// SQLite write. The checkpoint advances only after the resource rows land.
func (s *Store) SaveZoteroSchemaVersionContext(ctx context.Context, resourceType, version string) error {
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO schema_sync_versions (resource_type, schema_version, updated_at)
		 VALUES (?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(resource_type) DO UPDATE SET
			schema_version = excluded.schema_version,
			updated_at = excluded.updated_at`,
		resourceType, version,
	)
	return err
}

// ZoteroSchemaVersion returns the Zotero-Schema-Version recorded for resourceType.
// An absent checkpoint is reported as an empty version.
func (s *Store) ZoteroSchemaVersion(resourceType string) (string, error) {
	var version string
	err := s.db.QueryRow(
		`SELECT schema_version FROM schema_sync_versions WHERE resource_type = ?`,
		resourceType,
	).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return version, nil
}

func (s *Store) List(resourceType string, limit int) ([]json.RawMessage, error) {
	return s.ListContext(context.Background(), resourceType, limit)
}

// ListContext is List bound to a request context, so a cancelled generic
// local list read stops scanning instead of dumping the whole collection.
func (s *Store) ListContext(ctx context.Context, resourceType string, limit int) ([]json.RawMessage, error) {
	query := `SELECT data FROM resources WHERE resource_type = ? ORDER BY updated_at DESC`
	args := []any{resourceType}
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.queryWithBusyRetryContext(ctx,
		// limit <= 0 means "all rows" for local list reads.
		query,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []json.RawMessage
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		results = append(results, json.RawMessage(data))
	}
	return results, rows.Err()
}

// Search runs an FTS search over all resource types. A limit of 0 applies the
// interactive default of 50; a negative limit means no limit (SQLite LIMIT -1),
// letting callers such as resolveScope enumerate the full match cohort.
func (s *Store) Search(query string, limit int) ([]json.RawMessage, error) {
	return s.SearchContext(context.Background(), query, limit)
}

// SearchContext is Search bound to a request context, so a cancelled caller
// stops the SQLite read instead of running it to completion.
//
// Items in the trash are not results, as on the live item search: rows under
// items-trash, and item or full-text rows whose item fails the shared trash
// predicate (ItemNotTrashedSQL). A full-text row whose attachment is not
// mirrored is kept unless its own key sits in the trash.
//
// A full-text match is a FulltextSearchResult, not the stored row: that is the
// whole document without a key. A standalone attachment is its own item; ItemKey
// is empty when that item is not mirrored.
func (s *Store) SearchContext(ctx context.Context, query string, limit int) ([]json.RawMessage, error) {
	if limit == 0 {
		limit = 50
	}
	rows, err := s.queryWithBusyRetryContext(ctx,
		`SELECT r.resource_type = 'fulltext',
			CASE r.resource_type WHEN 'fulltext' THEN substr(snippet(resources_fts, 2, '', '', ' … ', 24), 1, 4096) ELSE r.data END,
			r.id, COALESCE(parent.id, ''), COALESCE(json_extract(parent.data, '$.data.title'), json_extract(parent.data, '$.data.caseName'),
				json_extract(parent.data, '$.data.nameOfAct'), json_extract(parent.data, '$.data.subject'), '')
		 FROM resources r
		 JOIN resources_fts f ON r.id = f.id AND r.resource_type = f.resource_type
		 LEFT JOIN resources subject
			ON r.resource_type IN ('items', 'fulltext')
			AND subject.resource_type = 'items' AND subject.id = r.id
		 LEFT JOIN resources parent
			ON r.resource_type = 'fulltext'
			AND parent.resource_type = 'items' AND parent.id = COALESCE(NULLIF(subject.parent_key, ''), subject.id)
		 WHERE resources_fts MATCH ?
			AND r.resource_type != 'items-trash'
			AND (r.resource_type NOT IN ('items', 'fulltext')
				OR (subject.id IS NOT NULL AND `+ItemNotTrashedSQL("subject")+`)
				OR (subject.id IS NULL AND NOT EXISTS (
					SELECT 1 FROM resources orphan WHERE orphan.resource_type = 'items-trash' AND orphan.id = r.id)))
		 ORDER BY rank
		 LIMIT ?`,
		// ftsMatchQuery preserves documented boolean operators and phrases.
		ftsContentQuery(query), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	results := make([]json.RawMessage, 0)
	for rows.Next() {
		var fulltext bool
		var data string
		var hit FulltextSearchResult
		if err := rows.Scan(&fulltext, &data, &hit.AttachmentKey, &hit.ItemKey, &hit.Title); err != nil {
			return nil, err
		}
		if fulltext {
			hit.Snippet = truncateFulltextSnippet(data)
			raw, err := json.Marshal(hit)
			if err != nil {
				return nil, err
			}
			results = append(results, raw)
			continue
		}
		results = append(results, json.RawMessage(data))
	}
	return results, rows.Err()
}

// SearchByTypeContext is the type-filtered FTS path bound to a request
// context, so the CLI --type search aborts on Ctrl+C like the cross-resource
// and fulltext paths. Yes, the type-filtered path needed the same treatment:
// it runs the same FTS read and previously used the background context.
func (s *Store) SearchByTypeContext(ctx context.Context, query, resourceType string, limit int) ([]json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if limit == 0 {
		limit = 50
	}
	rows, err := s.queryWithBusyRetryContext(ctx,
		`SELECT r.data FROM resources r
		 JOIN resources_fts f ON r.id = f.id AND r.resource_type = f.resource_type
		 WHERE resources_fts MATCH ? AND f.resource_type = ?
		 ORDER BY rank
		 LIMIT ?`,
		ftsContentQuery(query), resourceType, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	results := make([]json.RawMessage, 0)
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		results = append(results, json.RawMessage(data))
	}
	return results, rows.Err()
}

// Both aliases are pinned to resource_type 'items'. Ids are unique only
// WITHIN a resource_type (see the composite primary key), and
// mirrorTrashedItem deliberately leaves an attachment in both 'items' and
// 'items-trash' for the whole write-through window, so an unpinned join
// matches the attachment twice and emits every annotation twice.
//
// The unary + and the rowid lookup make SQLite start from the item keys and
// follow the parent_key index: without statistics it prefers the item_type or
// resource_type one, which reads the whole library. ?1 is a JSON array of
// top-level keys.
var annotationsForItemsSQL = `SELECT COALESCE(NULLIF(att.parent_key, ''), att.id), a.data FROM resources a
	JOIN resources att ON a.parent_key = att.id AND +att.resource_type = 'items'
	WHERE +a.resource_type = 'items' AND +a.item_type = 'annotation'
	AND att.rowid IN (
		SELECT rowid FROM resources WHERE parent_key IN (SELECT value FROM json_each(?1))
		UNION ALL
		SELECT rowid FROM resources
		WHERE resource_type = 'items' AND id IN (SELECT value FROM json_each(?1)) AND COALESCE(parent_key, '') = '')
	AND ` + ItemNotTrashedSQL("a") + ` ORDER BY a.rowid`

// AnnotationsForItemContext returns every annotation whose attachment parent's
// own parent is topItemKey. Zotero nests annotations under attachments under
// the top-level item, so this joins annotation -> attachment -> top item. A
// standalone attachment is its own top-level item, as in annotation search. The
// trash is excluded (ItemNotTrashedSQL), as in annotation search. It is bound
// to a request context, so a cancelled item-bundle read stops the annotation
// join instead of running it to completion.
func (s *Store) AnnotationsForItemContext(ctx context.Context, topItemKey string) ([]json.RawMessage, error) {
	byKey, err := s.annotationsForItems(ctx, []string{topItemKey})
	return byKey[topItemKey], err
}

// AnnotationsForItems returns annotations grouped by their top-level item key
// for every key in topItemKeys, trash excluded (ItemNotTrashedSQL). A standalone
// attachment is its own top-level item. Keys with no annotations are simply
// absent from the returned map.
func (s *Store) AnnotationsForItems(topItemKeys []string) (map[string][]json.RawMessage, error) {
	return s.annotationsForItems(context.Background(), topItemKeys)
}

func (s *Store) annotationsForItems(ctx context.Context, topItemKeys []string) (map[string][]json.RawMessage, error) {
	out := make(map[string][]json.RawMessage, len(topItemKeys))
	if len(topItemKeys) == 0 {
		return out, nil
	}
	keys, err := json.Marshal(topItemKeys)
	if err != nil {
		return nil, err
	}
	rows, err := s.queryWithBusyRetryContext(ctx, annotationsForItemsSQL, string(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var top, data string
		if err := rows.Scan(&top, &data); err != nil {
			return nil, err
		}
		out[top] = append(out[top], json.RawMessage(data))
	}
	return out, rows.Err()
}

// Fulltext returns the stored full-text payload unless the attachment carries
// a deletion marker. Older mirrors can still have text for a reaped item.
func (s *Store) Fulltext(attachmentKey string) (json.RawMessage, bool, error) {
	var data string
	err := s.db.QueryRow(
		`SELECT ft.data FROM resources ft WHERE ft.resource_type = 'fulltext' AND ft.id = ?
		 AND NOT EXISTS (
			SELECT 1 FROM pending_writes WHERE id = ft.id
			AND resource_type IN ('items', 'items-trash') AND deleted = 1
		 )`,
		attachmentKey,
	).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return json.RawMessage(data), true, nil
}

// ftsRowID derives a deterministic rowid from a resource-qualified ID for use
// with FTS5. modernc.org/sqlite's FTS5 implementation may not support DELETE
// WHERE column=? on virtual tables, so we use explicit rowids and DELETE WHERE
// rowid=? instead.
func ftsRowID(resourceType, id string) int64 {
	// include resourceType in the
	// key and use a SHA-256-derived 63-bit value instead of the old small
	// multiplier hash, reducing accidental FTS overwrite risk.
	sum := sha256.Sum256([]byte(resourceType + "\x00" + id))
	return int64(binary.BigEndian.Uint64(sum[:8]) & 0x7FFFFFFFFFFFFFFF)
}

// LookupFieldValue resolves a field value from a JSON object map, trying
// the snake_case key first and the camelCase rendering second. Exported so
// the sync command's extractID and the upsert path resolve fields the same
// way — a divergence here produces silent drops on heterogeneous payloads.
func LookupFieldValue(obj map[string]any, snakeKey string) any {
	if v, ok := obj[snakeKey]; ok {
		return sqliteFieldValue(v)
	}
	parts := strings.Split(snakeKey, "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] == "" {
			continue
		}
		parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
	}
	if v, ok := obj[strings.Join(parts, "")]; ok {
		return sqliteFieldValue(v)
	}
	return nil
}

func sqliteFieldValue(v any) any {
	switch v.(type) {
	case nil, string, bool, int, int64, float64, []byte:
		return v
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(data)
	}
}

// lookupFieldValue is an unexported alias for in-package callers (used only by
// ExtractResourceID) so the identity function reads naturally without prefixing
// every call with the package name.
func lookupFieldValue(obj map[string]any, snakeKey string) any {
	return LookupFieldValue(obj, snakeKey)
}

// ResourceIDFieldOverrides maps resources whose primary key comes from a
// domain field. Tags still appear here so sync chooses its keyed path, but
// ExtractResourceID combines tag name and type because Zotero can return one
// manual and one automatic row with the same name.
var ResourceIDFieldOverrides = map[string]string{
	"tags":                  "tag",
	"schema":                "itemType",
	"schema-creator-fields": "field",
	"schema-item-fields":    "field",
}

// genericIDFieldFallbacks is the runtime safety net for resources that did
// NOT receive a templated IDField. API-specific names belong in spec
// annotations (x-resource-id), not this list.
var genericIDFieldFallbacks = []string{"id", "ID", "name", "uuid", "slug", "key", "code", "uid"}

// ExtractResourceID is the single resource identity function shared by sync
// and direct store upserts.
func ExtractResourceID(resourceType string, obj map[string]any) string {
	if resourceType == "tags" {
		if value := lookupFieldValue(obj, "tag"); value != nil {
			tag := fmt.Sprintf("%v", value)
			if tag != "" && tag != "<nil>" {
				typeID := "0"
				if meta, ok := obj["meta"].(map[string]any); ok && meta["type"] != nil {
					typeID = fmt.Sprintf("%v", meta["type"])
				} else if value := lookupFieldValue(obj, "type"); value != nil {
					typeID = fmt.Sprintf("%v", value)
				}
				return fmt.Sprintf("%d:%s:%s", len(tag), tag, typeID)
			}
		}
	}
	if override, ok := ResourceIDFieldOverrides[resourceType]; ok && override != "" {
		if value := lookupFieldValue(obj, override); value != nil {
			id := fmt.Sprintf("%v", value)
			if id != "" && id != "<nil>" {
				return id
			}
		}
	}
	for _, key := range genericIDFieldFallbacks {
		if value := lookupFieldValue(obj, key); value != nil {
			id := fmt.Sprintf("%v", value)
			if id != "" && id != "<nil>" {
				return id
			}
		}
	}
	return ""
}

type preparedResourceItem struct {
	id   string
	data json.RawMessage
	obj  map[string]any
}

func prepareResourceItem(resourceType string, item json.RawMessage) (preparedResourceItem, bool, bool) {
	var obj map[string]any
	if err := json.Unmarshal(item, &obj); err != nil {
		return preparedResourceItem{}, false, false
	}

	id := ExtractResourceID(resourceType, obj)
	if id == "" {
		return preparedResourceItem{}, false, true
	}
	return preparedResourceItem{id: id, data: item, obj: obj}, true, true
}

// UpsertBatch inserts or replaces multiple records in a single transaction
// and returns (stored, extractFailures, err). stored counts rows actually
// landed; extractFailures counts decoded objects for which neither the
// resource-specific ID field nor the generic fallback supplied a key.
// Sync checks listing identities before writing the page.
//
// Every item lands through upsertGenericResourceTx plus
// reconcileItemLifecycleTx in the same transaction; indexed columns such as
// parent_key are populated there from the unmarshaled payload, and there is
// no separate typed-table dispatch or generated template.
func (s *Store) UpsertBatch(resourceType string, items []json.RawMessage) (int, int, error) {
	return s.UpsertBatchContext(context.Background(), resourceType, items)
}

// UpsertBatchContext inserts or replaces multiple records in a single
// transaction honouring cancellation. Parsing stays outside the write lock
// so concurrent sync workers serialize only for SQLite; a cancelled context
// rolls the transaction back, so no half-written batch survives.
func (s *Store) UpsertBatchContext(ctx context.Context, resourceType string, items []json.RawMessage) (int, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// parse JSON and extract
	// primary keys before taking the write lock so concurrent sync workers are only
	// serialized for the SQLite transaction, not CPU-heavy unmarshalling.
	prepared := make([]preparedResourceItem, 0, len(items))
	var skippedCount, extractFailures int
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return 0, extractFailures, err
		}
		row, ok, parsed := prepareResourceItem(resourceType, item)
		if !ok {
			skippedCount++
			if parsed {
				extractFailures++
			}
			continue
		}
		prepared = append(prepared, row)
	}

	release, err := s.acquireWrite(ctx)
	if err != nil {
		return 0, extractFailures, err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, extractFailures, fmt.Errorf("starting batch transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var stored int
	for _, item := range prepared {
		if err := ctx.Err(); err != nil {
			return 0, extractFailures, err
		}
		if s.upsertBatchHook != nil {
			s.upsertBatchHook()
		}
		// stored counts rows that actually landed. A page the plane re-sent at an
		// older version is retained-as-newer by the version-monotonic guard and
		// writes nothing, so counting the offer instead of the write overstated
		// sync totals and softened the stored-vs-consumed diagnostic signal.
		written, err := s.upsertGenericResourceTx(ctx, tx, resourceType, item.id, item.data, item.obj)
		if err != nil {
			return 0, extractFailures, fmt.Errorf("upserting %s/%s: %w", resourceType, item.id, err)
		}
		if err := reconcileItemLifecycleTx(ctx, tx, resourceType, item.id, written, item.obj); err != nil {
			return 0, extractFailures, fmt.Errorf("reconciling %s/%s: %w", resourceType, item.id, err)
		}
		if written {
			stored++
		}
	}

	// Warn when most items in a batch lack an extractable ID — this likely
	// means the API uses a primary key field we don't recognize yet.
	if skippedCount > 0 && len(items) > 0 && skippedCount*2 > len(items) {
		fmt.Fprintf(os.Stderr, "warning: %d/%d %s items skipped (no extractable ID field found)\n", skippedCount, len(items), resourceType)
	}

	if err := ctx.Err(); err != nil {
		return 0, extractFailures, err
	}
	if err := tx.Commit(); err != nil {
		return 0, extractFailures, err
	}
	return stored, extractFailures, nil
}

// SaveSyncState records an unqualified sync outcome. Callers that persist a
// resumable Zotero cursor must use SaveSyncResumeStateContext instead.
func (s *Store) SaveSyncState(resourceType, cursor string, count int) error {
	return s.saveSyncStateContext(context.Background(), resourceType, cursor, "", count)
}

// SaveSyncStateContext records an unqualified sync outcome honouring
// cancellation while waiting on the SQLite write.
func (s *Store) SaveSyncStateContext(ctx context.Context, resourceType, cursor string, count int) error {
	return s.saveSyncStateContext(ctx, resourceType, cursor, "", count)
}

// SaveSyncResumeStateContext records a pagination cursor and its exact
// request scope in one statement, honouring cancellation while waiting on the
// SQLite write. A cleared cursor also clears its scope.
func (s *Store) SaveSyncResumeStateContext(ctx context.Context, resourceType, cursor, scope string, count int) error {
	if cursor != "" && scope == "" {
		return fmt.Errorf("sync cursor for %s requires request provenance", resourceType)
	}
	return s.saveSyncStateContext(ctx, resourceType, cursor, scope, count)
}

// saveSyncStateContext persists the pagination cursor and its request scope.
// last_synced_at advances only when the pass completes (cursor == ""): page
// progress saves carry an unfinished offset and must not stamp freshness, or
// --require-fresh, doctor, and MCP freshness would report a failed pass as
// just synced. A cleared completion cursor also clears its scope.
func (s *Store) saveSyncStateContext(ctx context.Context, resourceType, cursor, scope string, count int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if cursor == "" {
		scope = ""
	}
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	// Completion stamps freshness; page progress only moves the cursor.
	var completedAt any
	if cursor == "" {
		completedAt = time.Now()
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO sync_state (resource_type, last_cursor, cursor_scope, last_synced_at, total_count, last_changed_at)
		 VALUES (?, ?, ?, ?, ?, CASE WHEN ? > 0 THEN ? ELSE NULL END)
		 ON CONFLICT(resource_type) DO UPDATE SET last_cursor = excluded.last_cursor,
		 cursor_scope = excluded.cursor_scope,
		 last_synced_at = COALESCE(excluded.last_synced_at, sync_state.last_synced_at),
		 total_count = excluded.total_count,
		 last_changed_at = COALESCE(excluded.last_changed_at, sync_state.last_changed_at)`,
		resourceType, cursor, scope, completedAt, count, count, time.Now(),
	)
	return err
}

// ForgetLibraryCheckpointsContext marks every library resource as never
// synced: an unfinished pass without checkpoint, plane or completion stamp.
// For a mirror whose library is being replaced, where each of them describes
// the previous library. The schema is the same for every library, and a tail:
// row belongs to tail. Rows stay, and so do deletion markers. Create and update
// markers go with the previous library, except those of a row, live or trashed,
// that names the served one ("users/1").
func (s *Store) ForgetLibraryCheckpointsContext(ctx context.Context, served string) error {
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE sync_state
		SET library_version = NULL, cursor_source = NULL, last_synced_at = NULL, last_cursor = '0', cursor_scope = NULL
		WHERE resource_type != 'schema' AND resource_type NOT LIKE 'schema-%' AND resource_type NOT LIKE 'tail:%'`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pending_writes
		WHERE deleted = 0 AND NOT EXISTS (
			SELECT 1 FROM resources r
			WHERE r.id = pending_writes.id
			AND (r.resource_type = pending_writes.resource_type
				OR (r.resource_type IN ('items', 'items-trash') AND pending_writes.resource_type IN ('items', 'items-trash')))
			AND json_extract(r.data, '$.library.type') || 's/' || CAST(json_extract(r.data, '$.library.id') AS INTEGER) = ?)`, served); err != nil {
		return fmt.Errorf("dropping pending writes of the previous library: %w", err)
	}
	return tx.Commit()
}

// RestartSyncCursorContext discards an unsafe offset without marking its pass
// complete or refreshing any timestamp. Cursor "0" is an explicit unfinished
// pass: readiness checks must not trust an initial prefix as a complete mirror.
// scope may retain the original watermark, or be empty when provenance is lost.
func (s *Store) RestartSyncCursorContext(ctx context.Context, resourceType, scope string) error {
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO sync_state (resource_type, last_cursor, cursor_scope)
		 VALUES (?, '0', ?)
		 ON CONFLICT(resource_type) DO UPDATE SET
			last_cursor = excluded.last_cursor, cursor_scope = excluded.cursor_scope`,
		resourceType, scope,
	)
	return err
}

// GetSyncState reads the cursor, last completed pass time, and last delta count.
func (s *Store) GetSyncState(resourceType string) (cursor string, lastSynced time.Time, count int, err error) {
	return s.GetSyncStateContext(context.Background(), resourceType)
}

// GetSyncStateContext is GetSyncState bound to a request context.
func (s *Store) GetSyncStateContext(ctx context.Context, resourceType string) (cursor string, lastSynced time.Time, count int, err error) {
	cursor, _, lastSynced, count, err = s.GetSyncResumeStateContext(ctx, resourceType)
	return cursor, lastSynced, count, err
}

// GetSyncResumeState also returns the cursor's request provenance. Every column
// is nullable because SaveLibraryVersion can create the row first.
func (s *Store) GetSyncResumeState(resourceType string) (cursor, scope string, lastSynced time.Time, count int, err error) {
	return s.GetSyncResumeStateContext(context.Background(), resourceType)
}

// GetSyncResumeStateContext is GetSyncResumeState bound to a request context.
func (s *Store) GetSyncResumeStateContext(ctx context.Context, resourceType string) (cursor, scope string, lastSynced time.Time, count int, err error) {
	var rawCursor, rawScope sql.NullString
	var rawSynced NullTime
	var rawCount sql.NullInt64
	err = s.QueryRowContext(ctx,
		`SELECT last_cursor, cursor_scope, last_synced_at, total_count FROM sync_state WHERE resource_type = ?`,
		resourceType,
	).Scan(&rawCursor, &rawScope, &rawSynced, &rawCount)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", time.Time{}, 0, nil
	}
	if err != nil {
		return "", "", time.Time{}, 0, err
	}
	return rawCursor.String, rawScope.String, rawSynced.Time, int(rawCount.Int64), nil
}

// HasSyncBaselineContext reports whether resourceType has a completed pass on
// the plane source: a completion stamp (last_synced_at) together with a
// checkpoint issued by that plane. sync refuses a positive --since-version for
// a resource without one, because a filtered first pass stores only recent
// objects; with that refusal in place every completion stamp is evidence of an
// unfiltered baseline. An unfinished pass on top of a baseline keeps it.
func (s *Store) HasSyncBaselineContext(ctx context.Context, resourceType, source string) (bool, error) {
	var synced NullTime
	var storedSource sql.NullString
	err := s.QueryRowContext(ctx,
		`SELECT last_synced_at, cursor_source FROM sync_state WHERE resource_type = ?`,
		resourceType,
	).Scan(&synced, &storedSource)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return synced.Valid && !synced.Time.IsZero() && storedSource.String == source, nil
}

// RecordPendingWrite marks a resource row as carrying a write that landed on the
// write plane but that the read plane has not reported back yet. changes is the
// serialized []mutation.Change the caller applied, so a later sync can tell
// whether the read plane has caught up.
//
// Writes to one row ACCUMULATE: recording again extends the marker's change
// list, and a later change supersedes the earlier entries it overrules (see
// recordPendingWriteTx).
//
// A deletion marker outranks it. One envelope can carry a field update and a
// permanent delete for the same key, and the delete already removed the row, so
// recording changes to replay onto a resurrected copy would defeat the marker
// that suppresses the resurrection. The upsert therefore skips a row with
// deleted = 1 instead of overwriting it.
func (s *Store) RecordPendingWrite(resourceType, id string, changes []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := recordPendingWriteTx(ctx, tx, resourceType, id, changes, false); err != nil {
		return err
	}
	return tx.Commit()
}

// recordPendingWriteTx inserts or updates one field-change marker inside the
// caller's transaction. The caller must hold the write lock.
//
// The marker is the obligation to replay every confirmed-but-unreported write
// onto the read plane's copy of the row, and that obligation accumulates: a
// second write to the same item while the first is still unconfirmed must not
// shrink it to the second write alone, or a sync inside the lag window replays
// only the newest change onto the stale read-plane row and rolls the earlier
// one back in the mirror with nothing to say so. Replay is order-preserving and
// idempotent (a change the read plane already carries is a no-op), so the list
// converges to a no-op, and the marker clears, exactly when the read plane
// carries every write.
//
// Accumulation is not append-only. A later change SUPERSEDES the earlier
// entries it overrules (supersedePendingChanges), so the list stays bounded
// and never replays a value the newer write already replaced.
//
// replace skips the accumulation and stores changes as the whole marker. It is
// for a write that is a reconciliation against the live write-plane item (a
// journal undo): what it sent already accounts for the live state, so an
// earlier marker entry it did not send (a field the user corrected since) is
// exactly what must not be replayed over that state.
//
// A deletion marker outranks any field change. Report it to the caller so
// the mirrored row and its search document stay absent too.
func recordPendingWriteTx(ctx context.Context, tx *sql.Tx, resourceType, id string, changes []byte, replace bool) (suppressed bool, err error) {
	var existing string
	var deleted int
	err = tx.QueryRowContext(ctx,
		`SELECT changes, deleted FROM pending_writes WHERE resource_type = ? AND id = ?`,
		resourceType, id,
	).Scan(&existing, &deleted)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		existing = ""
	case err != nil:
		return false, fmt.Errorf("reading pending write for %s/%s: %w", resourceType, id, err)
	case deleted != 0:
		return true, nil
	}
	if len(changes) == 0 {
		return false, nil
	}
	merged := changes
	if existing != "" && !replace {
		merged = mergePendingChanges([]byte(existing), changes)
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO pending_writes (resource_type, id, changes, written_at, deleted)
		 VALUES (?, ?, ?, CURRENT_TIMESTAMP, 0)
		 ON CONFLICT(resource_type, id) DO UPDATE SET changes = excluded.changes,
		 written_at = CURRENT_TIMESTAMP
		 WHERE pending_writes.deleted = 0`,
		resourceType, id, string(merged),
	)
	return false, err
}

// mergePendingChanges appends next to the change list prior already holds and
// drops the earlier entries next supersedes. A side that is not a JSON array
// carries nothing replayable, so the other side stands alone rather than the
// merge corrupting the marker.
func mergePendingChanges(prior, next []byte) []byte {
	var earlier, later []json.RawMessage
	if json.Unmarshal(prior, &earlier) != nil || len(earlier) == 0 {
		return next
	}
	if json.Unmarshal(next, &later) != nil {
		return prior
	}
	merged, err := json.Marshal(supersedePendingChanges(append(earlier, later...)))
	if err != nil {
		return next
	}
	return merged
}

// pendingChangeShape is the part of a serialized mutation.Change that decides
// what it supersedes. It is decoded here rather than imported so the store
// keeps treating the marker as opaque bytes apart from this one rule.
//
// Was is the set of values a scalar field could legitimately still show on the
// read plane while it lags: what the mirror held before the write, plus the
// value of every earlier write to the field that this entry superseded. Replay
// uses it to tell a lagging read plane (shows a Was value) from a field someone
// else has since changed (shows neither the written value nor a Was value).
type pendingChangeShape struct {
	Field   string   `json:"field"`
	Add     any      `json:"add"`
	Remove  any      `json:"remove"`
	TagType int      `json:"tag_type"`
	Was     []string `json:"was"`
}

// supersedePendingChanges keeps, in order, the entries of an accumulated change
// list that still decide the final state, and drops the ones a later entry
// overrules:
//
//   - a scalar field (title, DOI, ...): the latest change to that field wins,
//     and inherits the dropped entries' written values and Was values so the
//     read plane's intermediate states still read as lag;
//   - tags and collections membership: per value, so a later add or remove of V
//     supersedes earlier ones for V and leaves every other value alone;
//   - a whole-list replacement (tags_set, collections_set): supersedes every
//     earlier change to that list, including an earlier replacement.
//
// An entry survives whenever any of its effect is not yet overruled, so a
// compound entry (an add and a remove) is never split. Anything the rule cannot
// read (a creator rename, a non-string value, a malformed element) is kept:
// accumulating too much is safe because replay is sequential and idempotent,
// whereas dropping a live obligation reintroduces the rollback this prevents.
func supersedePendingChanges(entries []json.RawMessage) []json.RawMessage {
	owner := map[string]int{} // slot -> index of the newest kept entry deciding it
	wholeList := map[string]bool{}
	keep := make([]bool, len(entries))
	carried := map[int][]string{} // kept scalar entry -> values inherited from dropped ones
	for i := len(entries) - 1; i >= 0; i-- {
		var c pendingChangeShape
		if json.Unmarshal(entries[i], &c) != nil || c.Field == "" {
			keep[i] = true
			continue
		}
		slots, list := pendingChangeSlots(c)
		if list != "" && wholeList[list] {
			continue // a later whole-list replacement overrules it entirely
		}
		if len(slots) > 0 {
			overruled := true
			for _, slot := range slots {
				if _, ok := owner[slot]; !ok {
					overruled = false
					break
				}
			}
			if overruled {
				if len(slots) == 1 && strings.HasPrefix(slots[0], "field\x00") {
					written, _ := c.Add.(string)
					carried[owner[slots[0]]] = append(append(carried[owner[slots[0]]], written), c.Was...)
				}
				continue
			}
		}
		keep[i] = true
		for _, slot := range slots {
			owner[slot] = i
		}
		if whole := pendingWholeListOf(c.Field); whole != "" {
			wholeList[whole] = true
		}
	}
	kept := make([]json.RawMessage, 0, len(entries))
	for i, entry := range entries {
		if !keep[i] {
			continue
		}
		if extra := carried[i]; len(extra) > 0 {
			entry = withInheritedWas(entry, extra)
		}
		kept = append(kept, entry)
	}
	return kept
}

// withInheritedWas adds values to an entry's Was list, without duplicates. An
// entry that carries no Was list is returned as it is: it predates Was, and
// giving it a partial list would make replay treat its lagging read plane as a
// plane someone else has edited.
func withInheritedWas(entry json.RawMessage, inherited []string) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(entry, &fields) != nil {
		return entry
	}
	var was []string
	if json.Unmarshal(fields["was"], &was) != nil || fields["was"] == nil {
		return entry
	}
	for _, v := range inherited {
		if !slices.Contains(was, v) {
			was = append(was, v)
		}
	}
	encoded, err := json.Marshal(was)
	if err != nil {
		return entry
	}
	fields["was"] = encoded
	out, err := json.Marshal(fields)
	if err != nil {
		return entry
	}
	return out
}

// pendingWholeListOf names the list a whole-list replacement field overwrites.
func pendingWholeListOf(field string) string {
	switch field {
	case "tags_set":
		return "tags"
	case "collections_set":
		return "collections"
	}
	return ""
}

// pendingChangeSlots returns the independent facts a change decides, as the
// keys supersession compares, and the list a membership or replacement change
// belongs to. A change with no slots is never superseded.
func pendingChangeSlots(c pendingChangeShape) (slots []string, list string) {
	value := func(v any) (string, bool) {
		s, ok := v.(string)
		return s, ok && s != ""
	}
	switch c.Field {
	case "tags":
		list = "tags"
		for _, v := range []any{c.Add, c.Remove} {
			if name, ok := value(v); ok {
				slots = append(slots, fmt.Sprintf("tags\x00%s\x00%d", name, c.TagType))
			} else if v != nil {
				return nil, list // an unreadable value: keep the entry
			}
		}
	case "collections":
		list = "collections"
		for _, v := range []any{c.Add, c.Remove} {
			if key, ok := value(v); ok {
				slots = append(slots, "collections\x00"+key)
			} else if v != nil {
				return nil, list
			}
		}
	case "tags_set", "collections_set":
		list = pendingWholeListOf(c.Field)
	case "creators":
		// A rename is relative to the name the row holds: A->B then B->C only
		// replays as the pair, so no entry overrules another.
	case "extra_line":
		if line, ok := value(c.Remove); ok && c.Add == nil {
			slots = append(slots, "extra_line\x00"+line)
		}
	default:
		slots = append(slots, "field\x00"+c.Field)
	}
	return slots, list
}

// UpsertMirroredWrite stores one mirrored row and its pending-write marker in
// a single transaction, so a crash between the two cannot leave a confirmed
// write in the mirror without its suppression (finding zotio-f570e9ac7c877d14).
// The next sync would otherwise read the still-stale read plane over the
// just-written row and roll the confirmed write back until Zotero syncs it
// down. A marker failure rolls the row back with it; the write already
// succeeded remotely, so the caller warns and the next sync reconciles.
//
// It mirrors the UpsertKeyed single-row contract (no lifecycle arbitration):
// the only change from the former UpsertKeyed + RecordPendingWrite pair is
// that both land or neither does. The marker accumulates across writes to one
// row (recordPendingWriteTx).
func (s *Store) UpsertMirroredWrite(resourceType, id string, data json.RawMessage, changes []byte) error {
	return s.upsertMirroredWrite(resourceType, id, data, changes, false)
}

// ReconcileMirroredWrite is UpsertMirroredWrite for a write that is a
// reconciliation against the live write-plane item (a journal undo): the marker
// becomes exactly changes instead of accumulating onto the earlier entries, so
// a field the live item no longer holds is not replayed over it on the next
// sync. A deletion marker is still preserved.
func (s *Store) ReconcileMirroredWrite(resourceType, id string, data json.RawMessage, changes []byte) error {
	return s.upsertMirroredWrite(resourceType, id, data, changes, true)
}

func (s *Store) upsertMirroredWrite(resourceType, id string, data json.RawMessage, changes []byte, replace bool) error {
	ctx := context.Background()
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	suppressed, err := recordPendingWriteTx(ctx, tx, resourceType, id, changes, replace)
	if err != nil {
		return fmt.Errorf("recording pending write for %s/%s: %w", resourceType, id, err)
	}
	if suppressed {
		return nil
	}
	if _, err := s.upsertGenericResourceTx(ctx, tx, resourceType, id, data, nil); err != nil {
		return fmt.Errorf("upserting %s/%s: %w", resourceType, id, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateMirroredItem writes the row for a just-created item and its
// pending-write marker in a single transaction, retiring any deletion marker
// the key still carries (finding zotio-f570e9ac7c877d14). A deletion marker
// would make reconcilePendingWrites drop the row from every synced page, so a
// create the write plane confirmed must retire it in the same commit that
// publishes the row — otherwise a crash between the clear and the upsert
// leaves either a suppressed object that never mirrors or a confirmed write
// with no suppression. An empty changes payload skips the marker insert but
// still clears and upserts atomically.
func (s *Store) CreateMirroredItem(key string, data json.RawMessage, changes []byte) error {
	ctx := context.Background()
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, resourceType := range []string{"items", "items-trash"} {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM pending_writes WHERE resource_type = ? AND id = ?`,
			resourceType, key,
		); err != nil {
			return fmt.Errorf("clearing pending write for %s/%s: %w", resourceType, key, err)
		}
	}
	if _, err := s.upsertGenericResourceTx(ctx, tx, "items", key, data, nil); err != nil {
		return fmt.Errorf("upserting items/%s: %w", key, err)
	}
	if len(changes) > 0 {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO pending_writes (resource_type, id, changes, written_at, deleted)
			 VALUES (?, ?, ?, CURRENT_TIMESTAMP, 0)
			 ON CONFLICT(resource_type, id) DO UPDATE SET changes = excluded.changes,
			 written_at = CURRENT_TIMESTAMP
			 WHERE pending_writes.deleted = 0`,
			"items", key, string(changes),
		); err != nil {
			return fmt.Errorf("recording pending write for items/%s: %w", key, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

// cascadeMarker is the changes payload of a deletion marker the reap wrote for
// a descendant: the parent it was reached through. The mirrored link can be
// stale, so the marker stays open to proof that the item had moved away. A
// direct deletion records '[]' and nothing reopens it.
//
// Erased marks a delete that the read plane itself applied. No listing can
// name what it erased, so such a marker is no evidence of a deletion: it is
// only the note that the next sync must read the key.
type cascadeMarker struct {
	CascadedFrom string `json:"cascadedFrom"`
	Erased       bool   `json:"erased,omitempty"`
}

// CascadedFrom returns the parent a deletion marker's cascade went through, or
// "" for a direct deletion.
func CascadedFrom(changes []byte) string {
	var marker cascadeMarker
	if json.Unmarshal(changes, &marker) != nil {
		return ""
	}
	return marker.CascadedFrom
}

// recordedParentLocked returns the parent a new deletion marker for id may
// record, given the one the cascade went through. It returns "", a deletion
// nothing reopens, when a direct deletion is already recorded, or when an
// unconfirmed write moved the item: the mirror is then ahead of the plane, so a
// different parent there proves nothing. It must run before the reap, which
// drops the markers it reads.
func recordedParentLocked(ctx context.Context, tx *sql.Tx, id, parent string) (string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT changes, deleted FROM pending_writes WHERE id = ? AND resource_type IN ('items', 'items-trash')`, id)
	if err != nil {
		return "", fmt.Errorf("reading pending writes of %s: %w", id, err)
	}
	defer rows.Close()
	for rows.Next() {
		var changes string
		var deleted bool
		if err := rows.Scan(&changes, &deleted); err != nil {
			return "", err
		}
		if deleted {
			if CascadedFrom([]byte(changes)) == "" {
				parent = ""
			}
			continue
		}
		var entries []struct {
			Field string `json:"field"`
		}
		if json.Unmarshal([]byte(changes), &entries) != nil {
			continue
		}
		for _, entry := range entries {
			if entry.Field == "parentItem" {
				parent = ""
			}
		}
	}
	return parent, rows.Err()
}

// markPendingDeletionLocked replaces any marker for a row with a DELETION
// marker inside the caller's transaction. The caller must hold writeMu.
// cascade is zero for the key the delete named.
//
// It runs in the same transaction as the reap it accompanies, so no reader and
// no concurrent sync can observe the mirror row gone while the marker that
// suppresses its re-insertion is not yet written. A deletion is not a field
// change: the deleted flag carries the meaning, and changes is never replayed.
func markPendingDeletionLocked(ctx context.Context, tx *sql.Tx, resourceType, id string, cascade cascadeMarker) error {
	changes := []byte("[]")
	if cascade.CascadedFrom != "" {
		var err error
		if changes, err = json.Marshal(cascade); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO pending_writes (resource_type, id, changes, written_at, deleted)
		 VALUES (?, ?, ?, CURRENT_TIMESTAMP, 1)
		 ON CONFLICT(resource_type, id) DO UPDATE SET changes = excluded.changes,
		 written_at = CURRENT_TIMESTAMP, deleted = 1`,
		resourceType, id, string(changes),
	); err != nil {
		return fmt.Errorf("marking %s/%s deleted: %w", resourceType, id, err)
	}
	return nil
}

// PendingWrite is one unconfirmed write: the changes that were applied, when,
// and whether the write was a deletion rather than a field change.
type PendingWrite struct {
	Changes   []byte
	WrittenAt time.Time
	// Deleted reports a deletion marker: the key is gone on the write plane, so
	// a row the read plane still reports for it must be dropped, not merged.
	Deleted bool
}

// PendingWrites returns every unconfirmed write of a resource type, keyed by row
// id. An empty map means the mirror agrees with the read plane.
func (s *Store) PendingWrites(resourceType string) (map[string]PendingWrite, error) {
	return s.PendingWritesContext(context.Background(), resourceType)
}

// PendingWritesContext reads the markers using the caller's context.
func (s *Store) PendingWritesContext(ctx context.Context, resourceType string) (map[string]PendingWrite, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, changes, written_at, deleted FROM pending_writes WHERE resource_type = ?`, resourceType)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pending := map[string]PendingWrite{}
	for rows.Next() {
		var id, changes string
		var writtenAt NullTime
		var deleted int
		if err := rows.Scan(&id, &changes, &writtenAt, &deleted); err != nil {
			return nil, err
		}
		pending[id] = PendingWrite{Changes: []byte(changes), WrittenAt: writtenAt.Time, Deleted: deleted != 0}
	}
	return pending, rows.Err()
}

// PendingDeletion reports whether one key carries a DELETION marker for a
// resource type. It answers about a single key rather than loading every
// marker, because the delete path asks about exactly one. An erased cascade
// marker (cascadeMarker) is no answer.
//
// A deletion marker is evidence about the WRITE plane, not the read plane, and
// that is why the delete path consults it. The marker is written only after
// the write plane reported the delete applied (ADR-0007), so the key IS gone
// there. A later 404 from the same plane for the same key is therefore
// confirmation of that delete rather than a fresh failure, and a repeated
// permanent delete can report the idempotent no-op it actually is instead of
// an error that contradicts the mirror.
func (s *Store) PendingDeletion(resourceType, id string) (bool, error) {
	var deleted int
	err := s.db.QueryRow(
		`SELECT CASE WHEN deleted = 1 THEN json_extract(changes, '$.erased') IS NOT 1 ELSE 0 END
		 FROM pending_writes WHERE resource_type = ? AND id = ?`,
		resourceType, id).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return deleted != 0, nil
}

// ExpiredPendingWrites lists the field-change markers of a resource type
// written before cutoff: the ones ExpirePendingWrites may retire.
func (s *Store) ExpiredPendingWrites(ctx context.Context, resourceType string, cutoff time.Time) ([]string, error) {
	return pendingWriteIDsLockedContext(ctx, s.db,
		`SELECT id FROM pending_writes
		 WHERE resource_type = ? AND deleted = 0 AND written_at IS NOT NULL AND written_at < ?
		 ORDER BY id`,
		resourceType, sqliteTimestamp(cutoff))
}

// ExpirePendingWrites retires those of ids that still carry a FIELD-CHANGE
// marker written before cutoff, returning the ids it removed. A retired id
// named in copies, the read plane's current objects, has its mirror row
// replaced by that copy in the same transaction, at any version: the row
// holds the replayed write, which no later pass would take back out, since the
// object need never change again.
//
// Deletion markers are deliberately out of scope, and the predicate says so
// with `deleted = 0`. A field marker can legitimately expire: replaying a
// recorded change is not guaranteed to converge, so after long enough the read
// plane's copy is the better answer. A deletion marker is a different kind of
// claim — it is written only after the write plane reported the delete applied,
// so the key IS gone, authoritatively. Retiring it on a clock would let elapsed
// time overrule a confirmed fact and put a purged item back into offline reads
// and search, in precisely the situation the marker exists for: a desktop that
// has not synced. Only confirmation removes one; see SweepMissing.
//
// Expiry is a property of the marker and the clock, NOT of what a fetched page
// happened to contain, so it cannot be folded into the per-row reconciliation.
// The row a marker guards is exactly the row the read plane is not reporting
// yet: an incremental sync that finds nothing changed returns an empty page and
// never reaches the reconciliation at all, so a marker checked only against
// page members never ages out.
//
// A NULL written_at never expires. It cannot be aged, so treating it as
// infinitely old would retire a marker whose clock was simply never recorded.
func (s *Store) ExpirePendingWrites(ctx context.Context, resourceType string, cutoff time.Time, ids []string, copies []MirrorRow) ([]string, error) {
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	byID := make(map[string]MirrorRow, len(copies))
	for _, row := range copies {
		byID[row.ID] = row
	}
	var expired []string
	for _, id := range ids {
		res, err := tx.ExecContext(ctx,
			`DELETE FROM pending_writes
			 WHERE resource_type = ? AND id = ? AND deleted = 0 AND written_at IS NOT NULL AND written_at < ?`,
			resourceType, id, sqliteTimestamp(cutoff))
		if err != nil {
			return nil, fmt.Errorf("retiring expired pending write for %s/%s: %w", resourceType, id, err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if n == 0 {
			continue
		}
		expired = append(expired, id)
		if row, ok := byID[id]; ok {
			if err := s.overwriteRowTx(ctx, tx, row); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return expired, nil
}

// overwriteRowTx makes row the only mirrored state of its object, bypassing the
// version guard. An item with a deletion marker stays gone.
func (s *Store) overwriteRowTx(ctx context.Context, tx *sql.Tx, row MirrorRow) error {
	resourceTypes := []string{row.ResourceType}
	if row.ResourceType == "items" || row.ResourceType == "items-trash" {
		var deleted bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM pending_writes WHERE id = ? AND resource_type IN ('items', 'items-trash') AND deleted = 1
		)`, row.ID).Scan(&deleted); err != nil {
			return fmt.Errorf("reading deletion marker for %s: %w", row.ID, err)
		}
		if deleted {
			return nil
		}
		resourceTypes = []string{"items", "items-trash"}
	}
	for _, resourceType := range resourceTypes {
		if _, err := tx.ExecContext(ctx, `DELETE FROM resources_fts WHERE rowid = ?`, ftsRowID(resourceType, row.ID)); err != nil {
			return fmt.Errorf("fts cleanup for %s/%s: %w", resourceType, row.ID, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM resources WHERE resource_type = ? AND id = ?`, resourceType, row.ID); err != nil {
			return fmt.Errorf("replacing %s/%s: %w", resourceType, row.ID, err)
		}
	}
	if _, err := s.upsertGenericResourceTx(ctx, tx, row.ResourceType, row.ID, row.Data, nil); err != nil {
		return fmt.Errorf("upserting %s/%s: %w", row.ResourceType, row.ID, err)
	}
	return nil
}

// UnconfirmedDeletions lists the keys of a resource type whose deletion marker
// was written before cutoff and is still outstanding.
//
// Purely diagnostic: the marker is correct and stays. Past the TTL it means the
// write plane confirmed the delete but the read plane has never stopped listing
// the key, which in practice means the Zotero desktop is not syncing. The
// caller says so; nothing here changes state.
func (s *Store) UnconfirmedDeletions(ctx context.Context, resourceType string, cutoff time.Time) ([]string, error) {
	return pendingWriteIDsLockedContext(ctx, s.db,
		`SELECT id FROM pending_writes
		 WHERE resource_type = ? AND deleted = 1 AND written_at IS NOT NULL AND written_at < ?
		 AND json_extract(changes, '$.erased') IS NOT 1`,
		resourceType, sqliteTimestamp(cutoff))
}

// sqliteTimestamp renders t in the form CURRENT_TIMESTAMP stores: UTC text,
// which SQLite compares as a string. A bound time.Time arrives as local-time
// text and would shift every age check by the zone offset.
func sqliteTimestamp(t time.Time) string {
	return t.UTC().Format(time.DateTime)
}

// pendingWriteIDsLockedContext runs an id-selecting pending_writes query
// honouring cancellation.
func pendingWriteIDsLockedContext(ctx context.Context, queryer resourceIDQueryerContext, query string, args ...any) ([]string, error) {
	rows, err := queryer.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ClearPendingWrite drops the marker once the read plane reports the written
// state, so a row is never pinned to a local copy indefinitely.
func (s *Store) ClearPendingWrite(ctx context.Context, resourceType, id string) error {
	_, err := s.ExecWrite(ctx, `DELETE FROM pending_writes WHERE resource_type = ? AND id = ?`, resourceType, id)
	return err
}

// PendingWriteCount reports how many rows hold a write the read plane has not
// confirmed. Surfaced by doctor so the gap between the two planes is visible.
func (s *Store) PendingWriteCount() (int, error) {
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pending_writes`).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// SaveLibraryVersion records the Zotero Last-Modified-Version checkpoint for a
// resource so the next incremental sync can pass it as the integer `since`
// parameter. source identifies the plane that issued the version (the client's
// base URL): version numbers are per-plane, so a checkpoint is only valid against
// the plane it came from.
func (s *Store) SaveLibraryVersion(resourceType, source string, version int) error {
	return s.SaveLibraryVersionContext(context.Background(), resourceType, source, version)
}

// SaveLibraryVersionContext records the Last-Modified-Version checkpoint
// honouring cancellation while waiting on the SQLite write.
func (s *Store) SaveLibraryVersionContext(ctx context.Context, resourceType, source string, version int) error {
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	// Incremental passes preserve the checkpoint within a plane, including
	// empty local responses that carry no usable version. An authoritative
	// full pass uses ResetLibraryVersionContext to allow a restored library.
	// Across planes the guard must NOT apply — a web-API version (12689) would
	// otherwise outrank every local version (71) forever and freeze incremental
	// sync, because `?since=12689` against the local plane matches nothing.
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO sync_state (resource_type, library_version, cursor_source)
		 VALUES (?, ?, ?)
		 ON CONFLICT(resource_type) DO UPDATE SET
			library_version = CASE
				WHEN COALESCE(sync_state.cursor_source, '') = excluded.cursor_source
				THEN MAX(COALESCE(sync_state.library_version, 0), excluded.library_version)
				ELSE excluded.library_version
			END,
			cursor_source = excluded.cursor_source`,
		resourceType, version, source,
	)
	return err
}

// ResetLibraryVersionContext replaces the checkpoint after an authoritative
// full pass, even when a restored library at the same URL has lower versions.
// The caller must hold the installation writer lock and complete the pass
// before replacing the checkpoint; an interrupted pass must keep the old one.
func (s *Store) ResetLibraryVersionContext(ctx context.Context, resourceType, source string, version int) error {
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO sync_state (resource_type, library_version, cursor_source)
		 VALUES (?, ?, ?)
		 ON CONFLICT(resource_type) DO UPDATE SET
			library_version = excluded.library_version,
			cursor_source = excluded.cursor_source`,
		resourceType, version, source,
	)
	return err
}

// NullTime scans a timestamp column like sql.NullTime, in every time zone. The
// driver stores a bound time.Time as its String form and cannot parse that back
// where the zone has no name but a four-digit offset ("+0545 +0545" in Nepal),
// so it hands over the text.
type NullTime sql.NullTime

// Scan implements sql.Scanner.
func (n *NullTime) Scan(value any) error {
	if text, ok := value.(string); ok {
		if fields := strings.Fields(text); len(fields) >= 3 {
			t, err := time.Parse("2006-01-02 15:04:05.999999999 -0700", strings.Join(fields[:3], " "))
			if err == nil {
				n.Time, n.Valid = t, true
				return nil
			}
		}
	}
	return (*sql.NullTime)(n).Scan(value)
}

// GetLibraryVersion returns the stored Zotero library version checkpoint for a
// resource, or 0 when none has been recorded for this plane. A checkpoint issued
// by a different plane (or by a build that did not record one) returns 0 so the
// caller performs a full pass instead of sending a cursor the plane cannot
// interpret.
func (s *Store) GetLibraryVersion(resourceType, source string) (int, error) {
	var v sql.NullInt64
	var storedSource sql.NullString
	err := s.db.QueryRow(
		`SELECT library_version, cursor_source FROM sync_state WHERE resource_type = ?`,
		resourceType,
	).Scan(&v, &storedSource)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if storedSource.String != source {
		return 0, nil
	}
	return int(v.Int64), nil
}

// StoredLibraryVersionContext returns the recorded checkpoint and the plane
// that issued it, without filtering by plane. For status reporting only — a
// sync decision must use GetLibraryVersion so a foreign cursor is never
// replayed as `since`.
func (s *Store) StoredLibraryVersionContext(ctx context.Context, resourceType string) (int, string, error) {
	var v sql.NullInt64
	var source sql.NullString
	err := s.QueryRowContext(ctx,
		`SELECT library_version, cursor_source FROM sync_state WHERE resource_type = ?`,
		resourceType,
	).Scan(&v, &source)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	return int(v.Int64), source.String, nil
}

// PlaneChanged reports whether rows of this resource can carry versions of a
// plane other than source. Only a checkpoint of source rules that out: without
// one, a live read may have cached rows of any plane.
func (s *Store) PlaneChanged(resourceType, source string) (bool, error) {
	var stored sql.NullString
	err := s.db.QueryRow(
		`SELECT cursor_source FROM sync_state WHERE resource_type = ?`,
		resourceType,
	).Scan(&stored)
	if err == sql.ErrNoRows {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// A row with no recorded plane predates this bookkeeping; treat it as foreign
	// so one resync repairs it, after which the plane is always recorded.
	return stored.String != source, nil
}

// RecordedPlaneContext returns the plane resourceType's rows were synced
// from: the plane of its checkpoint, else the one an unfinished first pass
// names in its resume cursor, else "".
func (s *Store) RecordedPlaneContext(ctx context.Context, resourceType string) (string, error) {
	var plane sql.NullString
	err := s.QueryRowContext(ctx,
		`SELECT COALESCE(NULLIF(cursor_source, ''),
			CASE WHEN json_valid(cursor_scope) THEN json_extract(cursor_scope, '$.plane') END)
		 FROM sync_state WHERE resource_type = ?`,
		resourceType,
	).Scan(&plane)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return plane.String, err
}

// ClearResourceVersionsContext strips the stored Zotero object version from
// every row of a resource type, honouring cancellation while waiting on the
// SQLite write.
//
// Required when the read plane changes. Row upserts are version-monotonic, which
// is correct within one plane but not across planes: a row carrying a web-API
// version (11973) would reject every incoming row from the local desktop API
// (version 65) as "older", freezing that row forever even during a full pass.
// The stored number is meaningless for the new plane, so removing it lets the
// guard's null branch accept the fresh data — the same reasoning by which
// write-through drops the version from rows it replays.
func (s *Store) ClearResourceVersionsContext(ctx context.Context, resourceType string) error {
	_, err := s.ExecWrite(ctx, clearStoredVersionsSQL+` AND resource_type = ?`, resourceType)
	return err
}

const clearStoredVersionsSQL = `UPDATE resources
	SET data = json_remove(data, '$.version', '$.data.version')
	WHERE COALESCE(json_extract(data, '$.version'), json_extract(data, '$.data.version')) IS NOT NULL`

// resumesFirstPassSQL is true for a sync_state row that holds only the resume
// cursor of an unfinished first pass from the bound plane.
const resumesFirstPassSQL = `(cursor_source IS NULL AND json_valid(COALESCE(cursor_scope, ''))
	AND json_extract(cursor_scope, '$.plane') IS ?)`

// PrepareItemSyncVersionsContext clears unbound or foreign versions from both
// item states. A full pass also clears versions for its selected resources.
// Either feed can remove the other's rows through lifecycle arbitration, and
// a scheduled feed can still fail before it replaces its checkpoint. So every
// foreign item checkpoint is invalidated in the same transaction: returning to
// that plane must refetch rows the other feed removed, even if they have not
// changed there. Do not stamp freshness.
//
// A first pass that stopped early has no cursor_source yet: only completion
// records one. Its resume cursor names its plane in cursor_scope. For that plane
// the cursor and the versions of the rows already read are kept, or a library
// above the page cap would start over on every run and never complete.
func (s *Store) PrepareItemSyncVersionsContext(ctx context.Context, source string, resetLive, resetTrash bool) error {
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := repairItemDeletionPairs(ctx, tx); err != nil {
		return err
	}
	// A full pass keeps the last completed checkpoint until it succeeds.
	// If it stops after stripping versions, that checkpoint alone would
	// hide unchanged rows from the next incremental pass. Record the debt
	// in the same transaction, independently for each reset feed.
	if resetLive || resetTrash {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_state (resource_type, cursor_source, library_version)
			SELECT 'reload:' || resource_type, cursor_source, 1 FROM sync_state
			WHERE cursor_source = ? AND library_version > 0 AND
				((resource_type = 'items' AND ?) OR (resource_type = 'items-trash' AND ?))
			ON CONFLICT(resource_type) DO UPDATE SET cursor_source = excluded.cursor_source, library_version = 1`,
			source, resetLive, resetTrash); err != nil {
			return fmt.Errorf("recording item version reload: %w", err)
		}
		// A subset such as items-top also resets the canonical rows.
		// No saved prefix can still vouch for the versions it contained.
		if _, err := tx.ExecContext(ctx, `UPDATE sync_state SET last_cursor = '0', cursor_scope = NULL
			WHERE (resource_type = 'items' AND ?) OR (resource_type = 'items-trash' AND ?)`,
			resetLive, resetTrash); err != nil {
			return fmt.Errorf("resetting item version cursors: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, clearStoredVersionsSQL+` AND resource_type IN (
		SELECT item_types.resource_type
		FROM (SELECT 'items' AS resource_type UNION ALL SELECT 'items-trash') AS item_types
		LEFT JOIN sync_state USING (resource_type)
		WHERE (COALESCE(cursor_source, '') != ? AND NOT `+resumesFirstPassSQL+`)
		   OR (item_types.resource_type = 'items' AND ?)
		   OR (item_types.resource_type = 'items-trash' AND ?)
	)`, source, source, resetLive, resetTrash); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sync_state
		SET library_version = NULL, cursor_source = NULL, last_cursor = '0', cursor_scope = NULL
		WHERE resource_type IN ('items', 'items-trash') AND COALESCE(cursor_source, '') != ?
		  AND NOT `+resumesFirstPassSQL, source, source); err != nil {
		return err
	}
	return tx.Commit()
}

// ConflictingCascadesContext finds children that an older sync already
// listed under a different parent, despite a remaining cascade marker.
// Check these by key before repairing the missing side of the deletion.
func (s *Store) ConflictingCascadesContext(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.id, json_extract(p.changes, '$.cascadedFrom')
		FROM pending_writes p JOIN resources r ON r.id = p.id
		WHERE p.resource_type IN ('items', 'items-trash') AND p.deleted = 1
		  AND r.resource_type IN ('items', 'items-trash')
		  AND json_extract(p.changes, '$.cascadedFrom') != COALESCE(r.parent_key, '')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var parents map[string]string
	for rows.Next() {
		var id, parent string
		if err := rows.Scan(&id, &parent); err != nil {
			return nil, err
		}
		if parents == nil {
			parents = make(map[string]string)
		}
		parents[id] = parent
	}
	return parents, rows.Err()
}

// Earlier syncs could retire one half of a deletion while the desktop
// still listed the key in the other state. Restore the missing guard before
// either worker can publish a move, preserving cascade and age evidence.
func repairItemDeletionPairs(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO pending_writes (resource_type, id, changes, written_at, deleted)
		SELECT CASE resource_type WHEN 'items' THEN 'items-trash' ELSE 'items' END, id, changes, written_at, 1
		FROM pending_writes p WHERE deleted = 1 AND resource_type IN ('items', 'items-trash')
		AND NOT EXISTS (SELECT 1 FROM pending_writes q WHERE q.id = p.id AND q.deleted = 1 AND q.resource_type =
			CASE p.resource_type WHEN 'items' THEN 'items-trash' ELSE 'items' END)
		ON CONFLICT(resource_type, id) DO UPDATE SET changes = excluded.changes,
			written_at = excluded.written_at, deleted = 1`)
	if err != nil {
		return fmt.Errorf("restoring paired item deletions: %w", err)
	}
	// An older sync may already have restored the live row through the
	// unguarded side. Do not remove a trash row here: it can hide children
	// until the trash sweep has checked their whereabouts.
	ids, err := pendingWriteIDsLockedContext(ctx, tx, `SELECT p.id FROM pending_writes p
		WHERE p.resource_type = 'items' AND p.deleted = 1 AND EXISTS
		(SELECT 1 FROM resources r WHERE r.resource_type = 'items' AND r.id = p.id)`)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := reapRowLocked(ctx, tx, "items", id); err != nil {
			return err
		}
		if err := reapFulltextLocked(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// (ExecWrite lives next to DB above so the whole guarded write surface reads
// in one place.)

// Query executes a raw SQL query and returns the rows.
// Used by workflow commands that need custom queries against the local store.
func (s *Store) Query(query string, args ...any) (*sql.Rows, error) {
	return s.queryWithBusyRetry(query, args...)
}

// Row retries Scan because database/sql defers QueryRowContext errors until
// the caller consumes the row.
type Row struct {
	store *Store
	ctx   context.Context
	query string
	args  []any
	err   error
}

// QueryRowContext executes a raw SQL query for one row with cancellation.
// Busy errors arise during Scan, so the scan itself is retried.
func (s *Store) QueryRowContext(ctx context.Context, query string, args ...any) *Row {
	if ctx == nil {
		ctx = context.Background()
	}
	return &Row{store: s, ctx: ctx, query: query, args: args}
}

// Scan reads the query row, retrying SQLite contention until the store deadline.
// A refused GuardedDB read surfaces its gate error here without touching SQLite.
func (r *Row) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	deadline := time.Now().Add(migrationLockTimeout)
	return retryOnBusy(r.ctx, deadline, "querying local store", func() error {
		return r.store.db.QueryRowContext(r.ctx, r.query, r.args...).Scan(dest...)
	})
}

func (s *Store) queryWithBusyRetryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var rows *sql.Rows
	deadline := time.Now().Add(migrationLockTimeout)
	err := retryOnBusy(ctx, deadline, "querying local store", func() error {
		var err error
		rows, err = s.db.QueryContext(ctx, query, args...)
		return err
	})
	return rows, err
}

func (s *Store) queryWithBusyRetry(query string, args ...any) (*sql.Rows, error) {
	return s.queryWithBusyRetryContext(context.Background(), query, args...)
}

func (s *Store) Count(resourceType string) (int, error) {
	return s.CountContext(context.Background(), resourceType)
}

// CountContext is Count bound to a request context, so a cancelled local
// hydration check stops the SQLite count instead of running it to completion.
func (s *Store) CountContext(ctx context.Context, resourceType string) (int, error) {
	var count int
	err := s.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM resources WHERE resource_type = ?`,
		resourceType,
	).Scan(&count)
	return count, err
}

// ItemsRestoredResource is the sync_state row that records a restored library
// whose items were not read whole yet.
const ItemsRestoredResource = "items-restored"

// IsInternalResourceType identifies mirror metadata that is not a public resource.
func IsInternalResourceType(resourceType string) bool {
	return resourceType == "fulltext-versions" || resourceType == ItemsRestoredResource ||
		resourceType == "reload:items" || resourceType == "reload:items-trash"
}

func (s *Store) Status() (map[string]int, error) {
	rows, err := s.db.Query(
		`SELECT resource_type, COUNT(*) FROM resources GROUP BY resource_type ORDER BY resource_type`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	status := make(map[string]int)
	for rows.Next() {
		var rt string
		var count int
		if err := rows.Scan(&rt, &count); err != nil {
			return nil, err
		}
		if !IsInternalResourceType(rt) {
			status[rt] = count
		}
	}
	return status, rows.Err()
}

// reapResourceLocked removes a mirror row and its FTS document within the
// caller's transaction. The caller must hold writeMu when the transaction
// participates in a read-then-modify operation.
func reapResourceLocked(ctx context.Context, tx *sql.Tx, resourceType, id string) error {
	if err := reapRowLocked(ctx, tx, resourceType, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM pending_writes WHERE resource_type = ? AND id = ?`, resourceType, id); err != nil {
		return fmt.Errorf("clearing pending write for %s/%s: %w", resourceType, id, err)
	}
	return nil
}

// A trash sweep can settle edits but cannot confirm a permanent deletion.
func reapKeepingDeletesLocked(ctx context.Context, tx *sql.Tx, resourceType, id string) error {
	if err := reapRowLocked(ctx, tx, resourceType, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM pending_writes WHERE resource_type = ? AND id = ? AND deleted = 0`, resourceType, id)
	return err
}

// reapRowLocked is reapResourceLocked without the pending-write marker.
func reapRowLocked(ctx context.Context, tx *sql.Tx, resourceType, id string) error {
	// Explicit rowid for FTS5 compatibility with modernc.org/sqlite.
	if _, err := tx.ExecContext(ctx, `DELETE FROM resources_fts WHERE rowid = ?`, ftsRowID(resourceType, id)); err != nil {
		return fmt.Errorf("fts cleanup for %s/%s: %w", resourceType, id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM resources WHERE resource_type = ? AND id = ?`, resourceType, id); err != nil {
		return fmt.Errorf("reaping %s/%s: %w", resourceType, id, err)
	}
	return nil
}

// ReapResource removes a mirror row and its FTS document, for an object that no
// longer exists upstream.
//
// Nothing reaped rows before: zotio's own permanent deletes left them behind, and
// so did deletions made anywhere else, because the local desktop API does not
// implement /deleted. Offline reads then served items that return 404 on both
// planes, and every mirror-derived count drifted upward (933 top-level items
// against 929 real ones).
func (s *Store) ReapResource(resourceType, id string) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := reapResourceLocked(context.Background(), tx, resourceType, id); err != nil {
		return err
	}
	return tx.Commit()
}

// ReapMirroredItem removes every trace of one permanently deleted item in a
// single transaction: the live row, trash row, fulltext and its resume metadata,
// their FTS documents, and — in place of the field-change markers it clears —
// a deletion marker per canonical item resource. Readers must never observe
// the item gone from one resource while it is still present in another.
//
// A reap needs no lifecycle arbitration, unlike RestoreMirroredItem. A
// permanent delete removes the object from Zotero altogether, so neither
// canonical row can legitimately survive and there is nothing to choose
// between.
//
// The deletion markers close the resurrection window (ADR-0007). The delete
// lands on api.zotero.org while sync reads the local desktop API, which keeps
// listing the item until Zotero syncs the delete down; reconcilePendingWrites
// drops a listed row whose key is marked deleted, so no sync inside that lag
// window can re-insert it. Both canonical resources get a marker because both
// planes keep listing the key: /items during the lag, and /items/trash when the
// item was trashed before it was purged. The markers are written in THIS
// transaction, so there is no instant at which the rows are gone and the
// suppression is not yet in force.
//
// The server's erase cascades, so the reap does too: a regular item takes its
// child notes and attachments with it, and an attachment takes its annotations.
// Every mirrored descendant, in items and items-trash alike, is reaped and
// marked in the same transaction. Removing only the parent left the children
// live in offline reads, search, annotation exports and mirror-derived counts,
// attached to a parent that no longer exists, and an incremental sync never
// reaps them (its key listings cover collections and trash, not items), so
// nothing short of `sync --full` cleared them. The same markers keep a sync
// inside the lag window from re-inserting children the read plane still lists.
func (s *Store) ReapMirroredItem(key string) error {
	return s.reapItem(key, false)
}

// ReapErasedItem is ReapMirroredItem for a delete the read plane itself has
// applied: no listing there can still name the item, so it gets no deletion
// marker. The mirrored links to what was below it can be stale, so each of
// those keys gets an erased cascade marker, and the next sync reads it.
func (s *Store) ReapErasedItem(key string) error {
	return s.reapItem(key, true)
}

// reapItem reaps key and its mirrored descendants and leaves their deletion
// markers; erased says that the read plane applied the delete.
func (s *Store) reapItem(key string, erased bool) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	ctx := context.Background()
	return s.withDurableTx(ctx, func(tx *sql.Tx) error {
		descendants, parents, err := mirroredItemDescendantsLocked(ctx, tx, key)
		if err != nil {
			return err
		}
		for _, id := range append([]string{key}, descendants...) {
			cascade := cascadeMarker{CascadedFrom: parents[id], Erased: erased}
			if !erased {
				if cascade.CascadedFrom, err = recordedParentLocked(ctx, tx, id, parents[id]); err != nil {
					return err
				}
			}
			for _, resourceType := range []string{"items", "items-trash"} {
				if err := reapResourceLocked(ctx, tx, resourceType, id); err != nil {
					return err
				}
				if erased && id == key {
					continue
				}
				if err := markPendingDeletionLocked(ctx, tx, resourceType, id, cascade); err != nil {
					return err
				}
			}
			if err := reapFulltextLocked(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

func reapFulltextLocked(ctx context.Context, tx *sql.Tx, id string) error {
	if err := reapResourceLocked(ctx, tx, "fulltext", id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM resources WHERE resource_type = 'fulltext-versions' AND id = ?`, id,
	); err != nil {
		return fmt.Errorf("reaping fulltext resume metadata for %s: %w", id, err)
	}
	return nil
}

// mirroredItemDescendantsLocked lists the keys of every mirrored item below
// key, across items and items-trash, breadth first: children of the item, then
// their children (annotations hang off attachments). The whole subtree is read
// before the caller deletes anything, so no cursor is open across a write, and
// a visited set keeps a corrupt parent cycle from looping. The caller must hold
// writeMu. parents names, per descendant, the key it was reached through.
func mirroredItemDescendantsLocked(ctx context.Context, tx *sql.Tx, key string) (descendants []string, parents map[string]string, err error) {
	seen := map[string]bool{key: true}
	parents = map[string]string{}
	frontier := []string{key}
	for len(frontier) > 0 {
		var next []string
		for _, parent := range frontier {
			rows, err := tx.QueryContext(ctx,
				`SELECT DISTINCT id FROM resources
				 WHERE resource_type IN ('items', 'items-trash') AND parent_key = ?`, parent)
			if err != nil {
				return nil, nil, fmt.Errorf("listing children of %s: %w", parent, err)
			}
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					_ = rows.Close()
					return nil, nil, err
				}
				if !seen[id] {
					seen[id] = true
					parents[id] = parent
					next = append(next, id)
				}
			}
			if err := rows.Close(); err != nil {
				return nil, nil, err
			}
			if err := rows.Err(); err != nil {
				return nil, nil, err
			}
		}
		descendants = append(descendants, next...)
		frontier = next
	}
	return descendants, parents, nil
}

// ReviveMovedItem retires the cascade deletion markers of an item the plane
// lists under another parent than the cascade recorded: it had moved before
// the delete and is alive. Direct deletions are untouched.
func (s *Store) ReviveMovedItem(ctx context.Context, key string) error {
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := reviveItemTx(ctx, tx, key); err != nil {
		return err
	}
	return tx.Commit()
}

// reviveItemTx retires one item's cascade markers. The reap dropped its full
// text, which an incremental fulltext pass does not list again, so the
// fulltext checkpoint goes back to zero; documents still stored are skipped by
// their resume metadata.
func reviveItemTx(ctx context.Context, tx *sql.Tx, key string) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM pending_writes WHERE id = ? AND resource_type IN ('items', 'items-trash')
		 AND deleted = 1 AND changes != '[]'`, key,
	); err != nil {
		return fmt.Errorf("retiring deletion markers of moved item %s: %w", key, err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE sync_state SET library_version = 0 WHERE resource_type = 'fulltext'`,
	); err != nil {
		return fmt.Errorf("resetting the fulltext checkpoint for %s: %w", key, err)
	}
	return nil
}

// CascadedBelowLiveContext lists the keys owed a read: those whose cascade
// marker names a parent the mirror holds again, which turned out to have moved,
// and those of an erased cascade.
func (s *Store) CascadedBelowLiveContext(ctx context.Context) ([]string, error) {
	return pendingWriteIDsLockedContext(ctx, s.db,
		`SELECT DISTINCT p.id FROM pending_writes p
		 WHERE p.resource_type IN ('items', 'items-trash') AND p.deleted = 1
		 AND (json_extract(p.changes, '$.erased') = 1 OR json_extract(p.changes, '$.cascadedFrom') IN (
			SELECT id FROM resources WHERE resource_type IN ('items', 'items-trash')))
		 ORDER BY p.id`)
}

// SettleCascadedContext applies a keyed read of CascadedBelowLiveContext keys:
// present rows are stored and their markers retired in one transaction. The
// erased marker of an absent key goes, since no listing can name the key; any
// other becomes a direct deletion, which is not read again.
func (s *Store) SettleCascadedContext(ctx context.Context, present []MirrorRow, absent []string) error {
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, row := range present {
		if err := reviveItemTx(ctx, tx, row.ID); err != nil {
			return err
		}
		if err := s.storeItemRowTx(ctx, tx, row); err != nil {
			return err
		}
	}
	for _, id := range absent {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM pending_writes
			 WHERE id = ? AND resource_type IN ('items', 'items-trash') AND deleted = 1
			 AND json_extract(changes, '$.erased') = 1`, id,
		); err != nil {
			return fmt.Errorf("dropping erased marker of %s: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE pending_writes SET changes = '[]'
			 WHERE id = ? AND resource_type IN ('items', 'items-trash') AND deleted = 1`, id,
		); err != nil {
			return fmt.Errorf("settling deletion marker of %s: %w", id, err)
		}
	}
	return tx.Commit()
}

// withDurableTx runs fn in a transaction whose commit is synced to disk before
// it returns. The pool runs with synchronous=NORMAL, which in WAL mode does
// not sync the WAL at commit: an acknowledged commit can be lost on power
// loss. That trade is right for mirror rows a sync rebuilds, and wrong for a
// transaction that records authoritative deletion state (ADR-0007), where the
// loss leaves the mirror row alive with no marker to suppress it.
//
// synchronous is a per-connection setting that SQLite reads at commit, and
// PRAGMA synchronous is a no-op inside a transaction. The helper therefore
// takes one dedicated connection, raises it to FULL before BEGIN, and puts it
// back to NORMAL after the transaction ends and before the connection returns
// to the pool. A connection whose setting cannot be restored is discarded, so
// the pool never hands out a FULL connection by accident. Every other write
// keeps the NORMAL cost. The caller must hold writeMu.
func (s *Store) withDurableTx(ctx context.Context, fn func(tx *sql.Tx) error) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "PRAGMA synchronous=FULL"); err != nil {
		return fmt.Errorf("raising synchronous to FULL: %w", err)
	}
	// Registered before the transaction's rollback defer, so it runs after the
	// transaction has ended. It uses a fresh context so a cancelled ctx cannot
	// leave the connection at FULL.
	defer func() {
		if _, rerr := conn.ExecContext(context.Background(), "PRAGMA synchronous=NORMAL"); rerr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			if err == nil {
				err = fmt.Errorf("restoring synchronous to NORMAL: %w", rerr)
			}
		}
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// RestoreMirroredItem atomically reinstates a trashed item into the live
// mirror and removes its trash row. It is the single-transaction replacement
// for the former UpsertKeyed("items", ...) + ReapResource("items-trash", ...)
// pair, which left a window where a concurrent reader could observe both
// canonical rows (P2 lifecycle violation, zotio-a13b50b).
//
// Restore is an explicit local state transition, not a synced upsert, so it
// deliberately does NOT call reconcileItemLifecycleTx: lifecycle arbitration
// makes trash win on equal versions, which would defeat the restore. Trash
// path (mirrorTrashedItem) is intentionally unchanged and keeps NOT reaping
// the live row. The whole operation commits or rolls back as one unit under
// writeMu; a partial commit is the bug this fixes.
func (s *Store) RestoreMirroredItem(key string, payload json.RawMessage) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var obj map[string]any
	if err := json.Unmarshal(payload, &obj); err != nil {
		return fmt.Errorf("restore %s: unmarshal item payload: %w", key, err)
	}
	if _, err := s.upsertGenericResourceTx(context.Background(), tx, "items", key, payload, obj); err != nil {
		return fmt.Errorf("restoring %s: %w", key, err)
	}
	if _, err := tx.Exec(`DELETE FROM resources_fts WHERE rowid = ?`, ftsRowID("items-trash", key)); err != nil {
		return fmt.Errorf("fts cleanup for items-trash/%s: %w", key, err)
	}
	if _, err := tx.Exec(`DELETE FROM resources WHERE resource_type = ? AND id = ?`, "items-trash", key); err != nil {
		return fmt.Errorf("reaping items-trash/%s: %w", key, err)
	}
	if _, err := tx.Exec(`DELETE FROM pending_writes WHERE resource_type = ? AND id = ?`, "items-trash", key); err != nil {
		return fmt.Errorf("clearing pending write for items-trash/%s: %w", key, err)
	}
	return tx.Commit()
}

type resourceIDQueryer interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

type resourceIDQueryerContext interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// resourceIDsLocked lists every mirrored row id for a resource type using the
// caller's query handle. The caller must hold writeMu when it shares a
// transaction with subsequent reaping.
func resourceIDsLocked(queryer resourceIDQueryer, resourceType string) (map[string]bool, error) {
	rows, err := queryer.Query(`SELECT id FROM resources WHERE resource_type = ?`, resourceType)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// resourceIDsLockedContext lists mirrored row ids honouring cancellation.
func resourceIDsLockedContext(ctx context.Context, queryer resourceIDQueryerContext, resourceType string) (map[string]bool, error) {
	rows, err := queryer.QueryContext(ctx, `SELECT id FROM resources WHERE resource_type = ?`, resourceType)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// ResourceIDs lists every mirrored row id for a resource type. Production
// callers include the incremental collection reap planner
// (internal/cli/sync_reap.go), which uses it to find absent collections;
// mark-and-sweep reads the ids inside SweepMissing's transaction through
// resourceIDsLocked. Tests in other packages also use it to assert mirror
// contents.
func (s *Store) ResourceIDs(resourceType string) (map[string]bool, error) {
	return resourceIDsLocked(s.db, resourceType)
}

// SweepMissing reaps every mirrored row of a resource type whose id is not in
// seen, returning how many it removed, and retires the deletion markers the
// pass has confirmed.
//
// Only safe after a COMPLETE pass over the resource: an incremental sync sees
// only what changed, so anything absent is unchanged rather than deleted. The
// local desktop API implements no /deleted feed, so a full pass (or an
// incremental key listing complete by construction, see sync_reap.go) is the
// only way zotio can learn that an object it mirrors is gone.
//
// That same property makes this the ONLY thing that CONFIRMS a deletion marker.
// A marker suppresses re-insertion of a purged key while the read plane still
// lists it; once a pass that could have observed every object stops listing the
// key, Zotero has synced the delete down and the marker has nothing left to
// suppress. Nothing else confirms one, and no clock retires one, because the
// marker records a delete the write plane already confirmed, so letting elapsed
// time retire it would resurrect a purged item exactly when the desktop is not
// syncing (ADR-0007). An incremental pass cannot confirm one either: absence
// there means unchanged, not gone.
//
// The one other thing that drops a deletion marker is not a confirmation of the
// delete but newer evidence against it: a create the write plane confirmed under
// the same key (CreateMirroredItem) clears both lifecycle markers in the commit
// that publishes the row, since the marker would otherwise suppress an object
// that now exists. That path is defensive (Zotero mints item keys and does not
// reuse them) and deliberately kept; it is not a TTL and does not weaken the
// no-clock rule.
func (s *Store) SweepMissing(resourceType string, seen map[string]bool) (int, error) {
	return s.SweepMissingContext(context.Background(), resourceType, seen)
}

// SweepMissingContext reaps mirrored rows absent from a complete pass,
// honouring cancellation. The snapshot-and-reap stays one transaction under
// the write lock; a cancelled context rolls it back, so the mirror keeps
// every row instead of a half-reaped prefix.
//
// An item row that was its key's last one takes the key's full text with it:
// no other pass would remove that text, and search would keep returning it.
// Full text of an attachment that was never mirrored is not touched.
func (s *Store) SweepMissingContext(ctx context.Context, resourceType string, seen map[string]bool) (int, error) {
	return s.sweepMissing(ctx, resourceType, seen, sweepOptions{})
}

// SweepMissingKeepingTextContext is SweepMissingContext for an item resource
// whose sibling state may not be published yet: a key absent here may only
// have moved to or from the trash, so no full text is removed. The caller
// owes a ReapOrphanFulltextContext decision once both states are stored.
func (s *Store) SweepMissingKeepingTextContext(ctx context.Context, resourceType string, seen map[string]bool) (int, error) {
	return s.sweepMissing(ctx, resourceType, seen, sweepOptions{keepText: true, keepDeletes: true})
}

// SweepMovedItemsContext is SweepMissingKeepingTextContext for a caller that
// will hold complete listings of both item states: it also leaves the create
// and update markers of the rows it reaps, for
// DropPendingWritesAbsentFromContext to settle against both.
func (s *Store) SweepMovedItemsContext(ctx context.Context, resourceType string, seen map[string]bool) (int, error) {
	return s.sweepMissing(ctx, resourceType, seen, sweepOptions{keepText: true, keepWrites: true, keepDeletes: true})
}

// OrphanFulltextKeys lists the keys that hold full text or its resume metadata
// but no item row. Such a key is either an attachment never mirrored or one
// that was erased; only the plane can tell which.
func (s *Store) OrphanFulltextKeys(ctx context.Context) ([]string, error) {
	return pendingWriteIDsLockedContext(ctx, s.db,
		`SELECT DISTINCT t.id FROM resources t
		 WHERE t.resource_type IN ('fulltext', 'fulltext-versions') AND NOT EXISTS (
			SELECT 1 FROM resources i WHERE i.resource_type IN ('items', 'items-trash') AND i.id = t.id)
		 ORDER BY t.id`)
}

// ReapOrphanFulltextContext removes the full text of keys the caller confirmed
// erased, leaving any key that has an item row by now. It returns how many keys
// lost their text.
func (s *Store) ReapOrphanFulltextContext(ctx context.Context, keys []string) (int, error) {
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	reaped := 0
	for _, id := range keys {
		held, err := itemRowExistsTx(ctx, tx, id)
		if err != nil {
			return 0, err
		}
		if held {
			continue
		}
		if err := reapFulltextLocked(ctx, tx, id); err != nil {
			return 0, err
		}
		reaped++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return reaped, nil
}

func itemRowExistsTx(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var held bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM resources WHERE resource_type IN ('items', 'items-trash') AND id = ?)`,
		id).Scan(&held); err != nil {
		return false, fmt.Errorf("looking up item rows of %s: %w", id, err)
	}
	return held, nil
}

type sweepOptions struct {
	// keepText leaves all full text to a later orphan decision.
	keepText bool
	// keepWrites leaves the create and update markers of reaped rows.
	keepWrites bool
	// keepDeletes leaves item deletion markers for the paired listing.
	keepDeletes bool
	// textHeld names swept keys the library still holds.
	textHeld map[string]bool
	// before runs ahead of the sweep, in its transaction.
	before func(tx *sql.Tx) error
	// then runs after the sweep, in its transaction.
	then func(tx *sql.Tx) error
}

// MirrorRow is one object the read plane returned, with the resource type it
// belongs under.
type MirrorRow struct {
	ResourceType string
	ID           string
	Data         json.RawMessage
}

// MirroredDescendantsContext lists the keys mirrored below an item, in either
// item state.
func (s *Store) MirroredDescendantsContext(ctx context.Context, key string) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	descendants, _, err := mirroredItemDescendantsLocked(ctx, tx, key)
	return descendants, err
}

// SweepEmptiedTrashContext is SweepMissingContext for the trash, together with
// what a purge did below the swept rows. erased keys leave both item states
// with their full text; present rows, fetched by key, are stored as given.
// It is one transaction: the swept trash row is what hides its mirrored
// children, so it must not go before they are settled. No deletion marker is
// written, because the plane itself already reports the objects gone.
//
// A present row filed under items must not be a key the trash still lists.
//
// It returns the trash rows swept, the erased keys that had an item row, and
// the unconfirmed local writes it dropped with erased keys.
func (s *Store) SweepEmptiedTrashContext(ctx context.Context, seen map[string]bool, erased []string, present []MirrorRow) (swept, reaped int, dropped []UpstreamDeletedWrite, err error) {
	textHeld := make(map[string]bool, len(present))
	for _, row := range present {
		textHeld[row.ID] = true
	}
	// Read before the sweep, whose reaps drop markers.
	before := func(tx *sql.Tx) error {
		for _, id := range erased {
			for _, resourceType := range []string{"items", "items-trash"} {
				var pending bool
				if err := tx.QueryRowContext(ctx,
					`SELECT EXISTS(SELECT 1 FROM pending_writes WHERE resource_type = ? AND id = ? AND deleted = 0)`,
					resourceType, id).Scan(&pending); err != nil {
					return fmt.Errorf("reading pending write for %s/%s: %w", resourceType, id, err)
				}
				if pending {
					dropped = append(dropped, UpstreamDeletedWrite{Resource: resourceType, Key: id})
				}
			}
		}
		return nil
	}
	swept, err = s.sweepMissing(ctx, "items-trash", seen, sweepOptions{keepDeletes: true, textHeld: textHeld, before: before, then: func(tx *sql.Tx) error {
		for _, id := range erased {
			held, err := itemRowExistsTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if held {
				reaped++
			}
			for _, resourceType := range []string{"items", "items-trash"} {
				if err := reapKeepingDeletesLocked(ctx, tx, resourceType, id); err != nil {
					return err
				}
			}
			if err := reapFulltextLocked(ctx, tx, id); err != nil {
				return err
			}
		}
		for _, row := range present {
			// Trash wins an equal version, so a row that left the trash loses
			// its trash state before it is stored.
			if row.ResourceType == "items" {
				if err := reapKeepingDeletesLocked(ctx, tx, "items-trash", row.ID); err != nil {
					return err
				}
			}
			if err := s.storeItemRowTx(ctx, tx, row); err != nil {
				return err
			}
		}
		return nil
	}})
	if err != nil {
		return 0, 0, nil, err
	}
	return swept, reaped, dropped, nil
}

// storeItemRowTx publishes one item row and settles its lifecycle state.
func (s *Store) storeItemRowTx(ctx context.Context, tx *sql.Tx, row MirrorRow) error {
	var obj map[string]any
	if err := json.Unmarshal(row.Data, &obj); err != nil {
		return fmt.Errorf("decoding %s/%s: %w", row.ResourceType, row.ID, err)
	}
	written, err := s.upsertGenericResourceTx(ctx, tx, row.ResourceType, row.ID, row.Data, obj)
	if err != nil {
		return fmt.Errorf("upserting %s/%s: %w", row.ResourceType, row.ID, err)
	}
	return reconcileItemLifecycleTx(ctx, tx, row.ResourceType, row.ID, written, obj)
}

func (s *Store) sweepMissing(ctx context.Context, resourceType string, seen map[string]bool, opts sweepOptions) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Hold the write lock for the full snapshot-and-reap transaction. Without one
	// critical section, a row inserted after the snapshot could be reaped as
	// missing even though it was written before the delete.
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if opts.before != nil {
		if err := opts.before(tx); err != nil {
			return 0, err
		}
	}
	existing, err := resourceIDsLockedContext(ctx, tx, resourceType)
	if err != nil {
		return 0, err
	}
	reaped := 0
	var marked []string
	if !opts.keepDeletes {
		marked, err = pendingWriteIDsLockedContext(ctx, tx,
			`SELECT id FROM pending_writes WHERE resource_type = ? AND deleted = 1`, resourceType)
		if err != nil {
			return reaped, err
		}
	}
	for _, id := range marked {
		if err := ctx.Err(); err != nil {
			return reaped, err
		}
		if seen[id] {
			continue // the read plane still lists it; keep suppressing
		}
		// Older binaries could leave text behind when they first marked a
		// delete. Remove it before the marker can stop hiding it.
		if resourceType == "items" || resourceType == "items-trash" {
			if err := reapFulltextLocked(ctx, tx, id); err != nil {
				return reaped, err
			}
		}
		// The row reap below also clears its marker when a legacy row remains,
		// unless it keeps the markers.
		if existing[id] && !opts.keepWrites {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM pending_writes WHERE resource_type = ? AND id = ? AND deleted = 1`,
			resourceType, id,
		); err != nil {
			return reaped, fmt.Errorf("retiring deletion marker for %s/%s: %w", resourceType, id, err)
		}
	}
	for id := range existing {
		if err := ctx.Err(); err != nil {
			return reaped, err
		}
		if seen[id] {
			continue
		}
		reap := reapResourceLocked
		if opts.keepWrites {
			reap = reapRowLocked
		} else if opts.keepDeletes {
			reap = reapKeepingDeletesLocked
		}
		if err := reap(ctx, tx, resourceType, id); err != nil {
			return reaped, err
		}
		reaped++
		if opts.keepText || (resourceType != "items" && resourceType != "items-trash") {
			continue
		}
		held, err := itemRowExistsTx(ctx, tx, id)
		if err != nil {
			return reaped, err
		}
		if !held && !opts.textHeld[id] {
			if err := reapFulltextLocked(ctx, tx, id); err != nil {
				return reaped, err
			}
		}
	}
	if opts.then != nil {
		if err := opts.then(tx); err != nil {
			return reaped, err
		}
	}
	if err := ctx.Err(); err != nil {
		return reaped, err
	}
	if err := tx.Commit(); err != nil {
		return reaped, err
	}
	return reaped, nil
}

// UpstreamDeletions lists the keys a Web API deletion feed (GET /deleted)
// reports as permanently deleted after a library version.
type UpstreamDeletions struct {
	Items       []string
	Collections []string
	Searches    []string
}

// SyncCheckpoint is the completion stamp of one resource pass whose commit
// waits for the deletion feed that covers the same window.
type SyncCheckpoint struct {
	Resource string
	Source   string
	Version  int
	Count    int
}

// UpstreamDeletedWrite names a pending local write (not a deletion) whose
// object the deletion feed reports gone: the row and the write were dropped.
type UpstreamDeletedWrite struct {
	Resource string `json:"resource"`
	Key      string `json:"key"`
}

// LibraryRef identifies the library a deletion feed describes, as the
// Zotero object JSON names it: Type "user" or "group" and the numeric ID. A
// zero LibraryRef identifies nothing and disables the identity check.
type LibraryRef struct {
	Type string
	ID   string
}

// UpstreamDeletionResult reports what ApplyUpstreamDeletionsContext removed.
// Reaped counts removed rows per resource type, full-text rows included.
// Foreign counts rows left in place because another library owns them.
type UpstreamDeletionResult struct {
	Reaped          map[string]int
	DeletedUpstream []UpstreamDeletedWrite
	Foreign         int
}

// ApplyUpstreamDeletionsContext removes the objects a deletion feed reports
// gone and commits the checkpoints that feed covers, in one durable
// transaction: the checkpoints advance past the window only together with the
// reaps that window owes, and a failure keeps both.
//
// It removes exactly the keys it is given; the caller passes only keys the
// feed names and a keyed read confirmed absent. An item key goes from items,
// items-trash and full text. Children are not reached through parent links:
// a mirrored link can be stale, and the feed lists every erased descendant.
// A collection in keepCollections stays: mirrored items still name it, and
// its row is the only record that their links need a repair (see the
// incremental collection reconciliation).
//
// A row whose recorded library differs from library belongs to another
// library sharing this database and stays. Rows without a recorded library
// (write-through creates) are taken as this library's.
//
// Deletion markers (ADR-0007) are left exactly as they are: they belong to
// deletes this installation made and retire only on a total-observation pass.
// A field-change or create marker for a reaped row is dropped and reported,
// because the server says the object it would replay onto is gone.
func (s *Store) ApplyUpstreamDeletionsContext(ctx context.Context, del UpstreamDeletions, keepCollections map[string]bool, checkpoints []SyncCheckpoint, library LibraryRef) (UpstreamDeletionResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	result := UpstreamDeletionResult{Reaped: map[string]int{}}
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return result, err
	}
	defer release()
	err = s.withDurableTx(ctx, func(tx *sql.Tx) error {
		// foreign reports a row that records a library other than library.
		foreign := func(resourceType, id string) (bool, error) {
			if library.Type == "" {
				return false, nil
			}
			var libType, libID sql.NullString
			err := tx.QueryRowContext(ctx,
				`SELECT json_extract(data, '$.library.type'), CAST(json_extract(data, '$.library.id') AS TEXT)
				 FROM resources WHERE resource_type = ? AND id = ?`, resourceType, id).Scan(&libType, &libID)
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf("reading library of %s/%s: %w", resourceType, id, err)
			}
			if !libType.Valid || libType.String == "" {
				return false, nil
			}
			return libType.String != library.Type || libID.String != library.ID, nil
		}
		reap := func(resourceType, id string) error {
			var deleted int
			err := tx.QueryRowContext(ctx,
				`SELECT deleted FROM pending_writes WHERE resource_type = ? AND id = ?`,
				resourceType, id).Scan(&deleted)
			switch {
			case errors.Is(err, sql.ErrNoRows):
			case err != nil:
				return fmt.Errorf("reading pending write for %s/%s: %w", resourceType, id, err)
			case deleted == 0:
				if _, err := tx.ExecContext(ctx,
					`DELETE FROM pending_writes WHERE resource_type = ? AND id = ? AND deleted = 0`,
					resourceType, id); err != nil {
					return fmt.Errorf("dropping pending write for %s/%s: %w", resourceType, id, err)
				}
				result.DeletedUpstream = append(result.DeletedUpstream, UpstreamDeletedWrite{Resource: resourceType, Key: id})
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM resources_fts WHERE rowid = ?`, ftsRowID(resourceType, id)); err != nil {
				return fmt.Errorf("fts cleanup for %s/%s: %w", resourceType, id, err)
			}
			res, err := tx.ExecContext(ctx, `DELETE FROM resources WHERE resource_type = ? AND id = ?`, resourceType, id)
			if err != nil {
				return fmt.Errorf("reaping %s/%s: %w", resourceType, id, err)
			}
			if n, err := res.RowsAffected(); err == nil && n > 0 {
				result.Reaped[resourceType]++
			}
			return nil
		}
		reapOwned := func(id string, resourceTypes ...string) (bool, error) {
			for _, resourceType := range resourceTypes {
				other, err := foreign(resourceType, id)
				if err != nil {
					return false, err
				}
				if other {
					result.Foreign++
					return false, nil
				}
			}
			for _, resourceType := range resourceTypes {
				if err := reap(resourceType, id); err != nil {
					return false, err
				}
			}
			return true, nil
		}
		seen := map[string]bool{}
		for _, id := range del.Items {
			if seen[id] {
				continue
			}
			seen[id] = true
			owned, err := reapOwned(id, "items", "items-trash")
			if err != nil {
				return err
			}
			if !owned {
				continue
			}
			if err := reap("fulltext", id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM resources WHERE resource_type = 'fulltext-versions' AND id = ?`, id,
			); err != nil {
				return fmt.Errorf("reaping fulltext resume metadata for %s: %w", id, err)
			}
		}
		for _, id := range del.Collections {
			if keepCollections[id] {
				continue
			}
			if _, err := reapOwned(id, "collections"); err != nil {
				return err
			}
		}
		for _, id := range del.Searches {
			if _, err := reapOwned(id, "searches"); err != nil {
				return err
			}
		}
		now := time.Now()
		for _, cp := range checkpoints {
			// The same stamp a completed pass writes: cleared cursor and
			// scope, freshness, and a plane-bound checkpoint that never moves
			// backwards within its plane (SaveLibraryVersionContext).
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO sync_state (resource_type, last_cursor, cursor_scope, last_synced_at, total_count, last_changed_at, library_version, cursor_source)
				 VALUES (?, '', '', ?, ?, CASE WHEN ? > 0 THEN ? ELSE NULL END, ?, ?)
				 ON CONFLICT(resource_type) DO UPDATE SET last_cursor = '', cursor_scope = '',
				 last_synced_at = excluded.last_synced_at, total_count = excluded.total_count,
				 last_changed_at = COALESCE(excluded.last_changed_at, sync_state.last_changed_at),
				 library_version = CASE
					WHEN COALESCE(sync_state.cursor_source, '') = excluded.cursor_source
					THEN MAX(COALESCE(sync_state.library_version, 0), excluded.library_version)
					ELSE excluded.library_version
				 END,
				 cursor_source = excluded.cursor_source`,
				cp.Resource, now, cp.Count, cp.Count, now, cp.Version, cp.Source,
			); err != nil {
				return fmt.Errorf("persisting sync checkpoint for %s: %w", cp.Resource, err)
			}
		}
		return ctx.Err()
	})
	if err != nil {
		return UpstreamDeletionResult{Reaped: map[string]int{}}, err
	}
	return result, nil
}

// HeldKeysContext returns which of keys have a row under any of
// resourceTypes, in one query. An empty key list costs nothing.
func (s *Store) HeldKeysContext(ctx context.Context, resourceTypes []string, keys []string) (map[string]bool, error) {
	held := map[string]bool{}
	if len(keys) == 0 || len(resourceTypes) == 0 {
		return held, nil
	}
	keyJSON, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	typeJSON, err := json.Marshal(resourceTypes)
	if err != nil {
		return nil, err
	}
	rows, err := s.queryWithBusyRetryContext(ctx,
		`SELECT DISTINCT id FROM resources
		 WHERE resource_type IN (SELECT value FROM json_each(?)) AND id IN (SELECT value FROM json_each(?))`,
		string(typeJSON), string(keyJSON))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		held[id] = true
	}
	return held, rows.Err()
}

// ReplacePendingWriteChanges rewrites the change list of one field-change
// marker, keeping its clock. It never touches a deletion marker. The caller
// uses it to drop the part of a marker the read plane has confirmed (a
// create) while the rest still waits.
func (s *Store) ReplacePendingWriteChanges(ctx context.Context, resourceType, id string, changes []byte) error {
	_, err := s.ExecWrite(ctx,
		`UPDATE pending_writes SET changes = ? WHERE resource_type = ? AND id = ? AND deleted = 0`,
		string(changes), resourceType, id)
	return err
}

// DropPendingWritesAbsentFromContext settles markers only for keys absent
// from both complete listings and a subsequent lookup. Each value records
// the checked marker's Deleted bit. Never treat a marker that arrived after
// the check as proof of absence, or report a deletion as a lost edit.
func (s *Store) DropPendingWritesAbsentFromContext(ctx context.Context, absent map[string]bool) ([]UpstreamDeletedWrite, error) {
	if len(absent) == 0 {
		return nil, nil
	}
	release, err := s.acquireWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx,
		`SELECT resource_type, id, deleted FROM pending_writes
		 WHERE resource_type IN ('items', 'items-trash') ORDER BY resource_type, id`)
	if err != nil {
		return nil, err
	}
	var dropped []UpstreamDeletedWrite
	var confirmed []string
	for rows.Next() {
		var w UpstreamDeletedWrite
		var deleted bool
		if err := rows.Scan(&w.Resource, &w.Key, &deleted); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if wasDelete, checked := absent[w.Key]; checked && wasDelete == deleted {
			if !deleted {
				dropped = append(dropped, w)
			} else if w.Resource == "items" {
				confirmed = append(confirmed, w.Key)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, key := range confirmed {
		if err := reapFulltextLocked(ctx, tx, key); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM pending_writes WHERE id = ? AND deleted = 1
			AND resource_type IN ('items', 'items-trash')`, key); err != nil {
			return nil, fmt.Errorf("retiring item deletion for %s: %w", key, err)
		}
	}
	for _, w := range dropped {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM pending_writes WHERE resource_type = ? AND id = ? AND deleted = 0`, w.Resource, w.Key); err != nil {
			return nil, fmt.Errorf("dropping pending write for %s/%s: %w", w.Resource, w.Key, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return dropped, nil
}
