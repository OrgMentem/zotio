// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// append-only run journal. Every applied mutation
// run is recorded as one JSON line so it can be listed, inspected, and (where
// reversible) undone. Pure model + file I/O; the cli resolves the directory.

package mutation

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// journalRandRead is the entropy source for NewRunID, exposed as a seam so
// tests can simulate crypto/rand failure without monkey-patching the stdlib.
var journalRandRead = rand.Read

// JournalSchemaVersion versions the on-disk journal-entry format.
const JournalSchemaVersion = 2

// JournalFileName is the append-only log within the journal directory.
const JournalFileName = "journal.jsonl"

// JournalOp is one operation as recorded in the journal, carrying the applied
// status and the field-level changes needed to describe (and later reverse) it.
type JournalOp struct {
	ID          string   `json:"id"`
	Key         string   `json:"key"`
	Kind        string   `json:"kind"`
	Status      string   `json:"status"`
	Destructive bool     `json:"destructive,omitempty"`
	Changes     []Change `json:"changes"`
	// Revert is the inverse the op captured at write time (see Op.Revert). It
	// is empty for ops that predate it and for ops whose Changes invert on
	// their own; undo then falls back to inverting Changes.
	Revert          []Change `json:"revert,omitempty"`
	LibraryIdentity string   `json:"library_identity,omitempty"`
	Connector       bool     `json:"connector,omitempty"`
	CreatedChild    string   `json:"created_child,omitempty"`
	Reason          any      `json:"reason,omitempty"`
	// Detail is the op's own description of its values (see Op.Detail).
	Detail map[string]any `json:"detail,omitempty"`
}

// JournalEntry records one applied mutation run. WorkflowRunID groups the
// entries applied under one transactional `workflow run` approval.
type JournalEntry struct {
	SchemaVersion        int           `json:"schema_version"`
	RunID                string        `json:"run_id"`
	WorkflowRunID        string        `json:"workflow_run_id,omitempty"`
	Undoes               string        `json:"undoes,omitempty"`
	Operation            string        `json:"operation"`
	Library              string        `json:"library"`
	LibraryIdentity      string        `json:"library_identity,omitempty"`
	LibraryIdentityMixed bool          `json:"library_identity_mixed,omitempty"`
	Mode                 string        `json:"mode"`
	Timestamp            time.Time     `json:"timestamp"`
	OK                   bool          `json:"ok"`
	StartedAt            *time.Time    `json:"started_at,omitempty"`
	Summary              ResultSummary `json:"summary"`
	Ops                  []JournalOp   `json:"ops"`
	// Partial marks a run that landed writes without finishing. On disk it is
	// an op-level record appended right after one op's write (ops holds just
	// that op, summary is empty); the run's final record, without Partial,
	// follows when the run ends. Readers fold the two: a run with a final
	// record shows only that record, and a run killed before it shows the
	// merge of its op-level records with Partial still true, so a kill
	// mid-run leaves every landed write listed and undoable.
	Partial bool `json:"partial,omitempty"`
}

// IncompleteJournalError reports that a final unterminated journal record could
// not be decoded after bounded retries. Entries preceding it are valid, but the
// journal cannot establish whether the missing record contains a requested run.
type IncompleteJournalError struct {
	Path string
	Err  error
}

func (e *IncompleteJournalError) Error() string {
	return fmt.Sprintf("journal %s has an incomplete final record: %v", e.Path, e.Err)
}

func (e *IncompleteJournalError) Unwrap() error { return e.Err }

// JournalEntryNotFoundError reports a complete journal lookup with no matching
// run. It lets callers distinguish a definite absence from an incomplete tail.
type JournalEntryNotFoundError struct {
	RunID string
}

func (e *JournalEntryNotFoundError) Error() string {
	return fmt.Sprintf("no journal entry with run id %q", e.RunID)
}

// BuildJournalEntry builds an entry from an applied envelope, joining each plan
// operation with its result status and post-write key. It returns ok=false when
// the envelope is not an apply (no Result) so callers can skip recording previews.
func BuildJournalEntry(env Envelope, now time.Time) (JournalEntry, bool) {
	if env.Result == nil {
		return JournalEntry{}, false
	}
	// RunObserved emits one result per plan slot, even after a failure.
	// Joining by ID alone would let a later occurrence erase an earlier write.
	items := env.Result.Items
	ops := make([]JournalOp, 0, len(env.Plan.Operations))
	var byID map[string][]int
	for i, op := range env.Plan.Operations {
		if byID == nil && i < len(items) && items[i].OpID == op.ID {
			ops = append(ops, journalOp(op, items[i]))
			continue
		}
		// A caller can also supply a sparse or reordered result. Match the
		// remaining occurrences in order without reusing any result.
		if byID == nil {
			byID = make(map[string][]int)
			for j := i; j < len(items); j++ {
				id := items[j].OpID
				byID[id] = append(byID[id], j)
			}
		}
		var item ResultItem
		if indices := byID[op.ID]; len(indices) > 0 {
			item = items[indices[0]]
			byID[op.ID] = indices[1:]
		}
		ops = append(ops, journalOp(op, item))
	}
	runID := env.RunID
	if runID == "" {
		runID = NewRunID(now)
	}
	return JournalEntry{
		SchemaVersion: JournalSchemaVersion,
		RunID:         runID,
		Undoes:        env.Undoes,
		Library:       "user",
		Operation:     env.Operation,
		Mode:          env.Mode,
		Timestamp:     now.UTC(),
		OK:            env.OK,
		Summary:       env.Result.Summary,
		Ops:           ops,
	}, true
}

// journalOp joins one planned op with its result item: the post-write key, the
// status, and the inverse the write captured.
func journalOp(op Op, item ResultItem) JournalOp {
	key := op.Key
	// Creates do not know their key at plan time. Run adopts the key
	// returned by Apply into ResultItem.Key; use that applied key in the
	// journal so undo targets the object that was actually created. If the
	// route could not confirm a Zotero key (for example, a connector
	// correlation ID), keep it empty rather than recording the item type.
	if IsCreateKind(op.Kind) {
		key = item.Key
	} else if item.Key != "" {
		key = item.Key
	}
	var reason any
	if detail, ok := item.Reason.(map[string]any); ok && detail["committed"] == true {
		reason = detail
	}
	// The inverse is only meaningful for a write that landed. Apply has
	// finished by now, so the op's recorder holds what that write did.
	var revert []Change
	if item.Status == "applied" && op.Revert != nil {
		revert = op.Revert()
	}
	// Record what the write did, not what was planned: an inverse op skips what
	// the live item no longer holds, and undoing that undo from the plan would
	// re-apply a change nobody made, over the user's own edit. nil means the
	// whole plan landed (see Op.Effective).
	changes := op.Changes
	if item.Status == "applied" && op.Effective != nil {
		if landed := op.Effective(); landed != nil {
			changes = landed
		}
	}
	return JournalOp{
		ID:          op.ID,
		Key:         key,
		Kind:        op.Kind,
		Status:      item.Status,
		Destructive: op.Destructive,
		Changes:     changes,
		Revert:      revert,
		Reason:      reason,
		Detail:      op.Detail,
	}
}

// OpLanded reports whether an outcome requires a journal record: an applied op,
// or a committed or uncertain write that recovery must not silently discard.
func OpLanded(item ResultItem) bool {
	if item.Status == "applied" {
		return true
	}
	detail, ok := item.Reason.(map[string]any)
	return ok && detail["committed"] == true
}

// BuildJournalCheckpoint builds the op-level record appended right after one
// op's write landed, before the run ends. It returns ok=false for an outcome
// that left nothing behind.
func BuildJournalCheckpoint(runID, operation, mode string, op Op, item ResultItem, now time.Time) (JournalEntry, bool) {
	if !OpLanded(item) {
		return JournalEntry{}, false
	}
	return JournalEntry{
		SchemaVersion: JournalSchemaVersion,
		RunID:         runID,
		Undoes:        op.Undoes,
		Library:       "user",
		Operation:     operation,
		Mode:          mode,
		Timestamp:     now.UTC(),
		Ops:           []JournalOp{journalOp(op, item)},
		Partial:       true,
	}, true
}

// NewRunID mints a journal run identifier: a UTC second timestamp plus a random
// suffix. Exported so `workflow run` can mint one transaction-level id shared
// by every step entry.
func NewRunID(now time.Time) string {
	var b [4]byte
	suffix := ""
	if _, err := journalRandRead(b[:]); err == nil {
		suffix = hex.EncodeToString(b[:])
	} else {
		// crypto/rand should not fail, but if it does we must not mint a
		// deterministic constant — two concurrentwriters in the same UTC
		// second would collide on "0000". Incorporate process and
		// time uniqueness so the fallback cannot collide across processes.
		suffix = fmt.Sprintf("%08x-%d", os.Getpid(), time.Now().UnixNano())
	}
	return now.UTC().Format("20060102T150405Z") + "-" + suffix
}

// WriteEntry appends the entry as one JSON line to <dir>/journal.jsonl, creating
// the directory if needed.
func WriteEntry(dir string, e JournalEntry) error {
	if dir == "" {
		return fmt.Errorf("empty journal directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating journal dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("securing journal dir: %w", err)
	}
	line, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("encoding journal entry: %w", err)
	}
	journalPath := filepath.Join(dir, JournalFileName)
	// Repair a crash-torn final record before appending: without this the new
	// JSON line joins the unterminated fragment on one line and the whole
	// journal becomes unreadable. Callers hold the installation writer lock
	// (ADR-0005), so no concurrent append can race this read-repair-write.
	if err := quarantineTornJournalTail(journalPath); err != nil {
		return err
	}
	f, err := os.OpenFile(journalPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("opening journal: %w", err)
	}
	if err := os.Chmod(journalPath, 0o600); err != nil {
		_ = f.Close()
		return fmt.Errorf("securing journal: %w", err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return fmt.Errorf("writing journal entry: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("syncing journal entry: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("closing journal entry: %w", err)
	}
	return nil
}

// quarantineTornJournalTail inspects the journal before the next append and
// repairs a crash-torn final record: bytes after the last newline that do not
// decode as a journal entry are preserved in a sibling sidecar for diagnosis
// and the journal is truncated back to its last complete record, so the valid
// prefix and the next append stay newline-delimited and readable. A tail that
// does decode (only its terminator was lost) is terminated in place instead,
// preserving the recorded run. A newline-terminated journal needs no repair.
func quarantineTornJournalTail(journalPath string) error {
	f, err := os.OpenFile(journalPath, os.O_RDWR, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("inspecting journal: %w", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return fmt.Errorf("statting journal: %w", err)
	}
	size := st.Size()
	if size == 0 {
		return nil
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], size-1); err != nil {
		return fmt.Errorf("reading journal tail: %w", err)
	}
	if last[0] == '\n' {
		return nil
	}

	// Find only the final line. The journal can contain many years of runs;
	// reading it all for each append would make writes grow with its history.
	var chunk [4096]byte
	prefixLen := int64(0)
	for end := size; end > 0; {
		start := max(int64(0), end-int64(len(chunk)))
		part := chunk[:end-start]
		if _, err := f.ReadAt(part, start); err != nil {
			return fmt.Errorf("reading journal tail: %w", err)
		}
		if i := bytes.LastIndexByte(part, '\n'); i >= 0 {
			prefixLen = start + int64(i) + 1
			break
		}
		end = start
	}
	torn := make([]byte, size-prefixLen)
	if _, err := f.ReadAt(torn, prefixLen); err != nil {
		return fmt.Errorf("reading journal tail: %w", err)
	}
	var probe JournalEntry
	if json.Unmarshal(torn, &probe) == nil && probe.RunID != "" {
		if _, err := f.WriteAt([]byte{'\n'}, size); err != nil {
			return fmt.Errorf("terminating journal record: %w", err)
		}
		if err := f.Sync(); err != nil {
			return fmt.Errorf("syncing journal record: %w", err)
		}
		return nil
	}
	sidecar, err := os.CreateTemp(filepath.Dir(journalPath), JournalFileName+".torn-*")
	if err != nil {
		return fmt.Errorf("quarantining torn journal record: %w", err)
	}
	// Until the journal is truncated the torn record is still in place and the
	// next append repeats the whole quarantine, so a failed attempt must not
	// leave one more copy behind each time.
	truncated := false
	defer func() {
		if !truncated {
			_ = os.Remove(sidecar.Name())
		}
	}()
	if err := sidecar.Chmod(0o600); err != nil {
		_ = sidecar.Close()
		return fmt.Errorf("securing torn journal record: %w", err)
	}
	if _, err := sidecar.Write(torn); err != nil {
		_ = sidecar.Close()
		return fmt.Errorf("quarantining torn journal record: %w", err)
	}
	if err := sidecar.Sync(); err != nil {
		_ = sidecar.Close()
		return fmt.Errorf("syncing torn journal record: %w", err)
	}
	if err := sidecar.Close(); err != nil {
		return fmt.Errorf("closing torn journal record: %w", err)
	}
	if err := journalTruncate(f, prefixLen); err != nil {
		return fmt.Errorf("truncating torn journal record: %w", err)
	}
	// The record is gone from the journal, so the sidecar is its only copy and
	// stays even if the sync below fails.
	truncated = true
	if err := f.Sync(); err != nil {
		return fmt.Errorf("syncing repaired journal: %w", err)
	}
	return nil
}

// journalTruncate is a seam so tests can fail the truncate that ends a
// quarantine.
var journalTruncate = func(f *os.File, size int64) error { return f.Truncate(size) }

// ListEntries reads every recorded run, newest first. A missing journal is not
// an error: it returns an empty slice.
//
// Writers append JSON records while readers remain concurrent. If the final,
// unterminated record cannot be decoded after bounded retries, it is treated as
// an in-progress or crash-torn append and omitted; preceding valid records are
// returned with an IncompleteJournalError. Any malformed completed record, or
// malformed record followed by another record, is corruption and returns an
// error without entries.
func ListEntries(dir string) ([]JournalEntry, error) {
	path := filepath.Join(dir, JournalFileName)
	for attempt := range journalListReadAttempts {
		snapshot, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, nil
			}
			return nil, err
		}

		entries, finalDecodeFailure, finalIncomplete, err := parseJournalSnapshot(snapshot)
		if err == nil {
			return newestFirst(foldPartialRuns(entries)), nil
		}
		if !finalDecodeFailure {
			return nil, err
		}
		if attempt+1 < journalListReadAttempts {
			journalListRetryBackoff()
			continue
		}
		if finalIncomplete {
			return newestFirst(foldPartialRuns(entries)), &IncompleteJournalError{Path: path, Err: err}
		}
		return nil, err
	}
	panic("unreachable")
}

const journalListReadAttempts = 3

var journalListRetryBackoff = func() {
	time.Sleep(5 * time.Millisecond)
}

// parseJournalSnapshot distinguishes a potentially in-progress final record
// from corruption in every earlier record. It ignores empty lines and uses
// the default JSON decoder, so older readers ignore new optional fields.
func parseJournalSnapshot(snapshot []byte) ([]JournalEntry, bool, bool, error) {
	lines := bytes.Split(snapshot, []byte{'\n'})
	lastNonEmpty := -1
	for i, line := range lines {
		if len(line) != 0 {
			lastNonEmpty = i
		}
	}
	finalIncomplete := len(snapshot) != 0 && snapshot[len(snapshot)-1] != '\n'

	entries := make([]JournalEntry, 0, len(lines))
	for i, line := range lines {
		if len(line) == 0 {
			continue
		}
		var entry JournalEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			parseErr := fmt.Errorf("parsing journal entry: %w", err)
			if i == lastNonEmpty {
				return entries, true, finalIncomplete, parseErr
			}
			return nil, false, false, parseErr
		}
		entries = append(entries, entry)
	}
	return entries, false, false, nil
}

// A final record supersedes checkpoint outcomes, but it cannot erase
// contradictory library evidence from those checkpoints.
func compareFinalJournalEvidence(final *JournalEntry, checkpoint JournalEntry) {
	if len(checkpoint.Ops) == 0 {
		return // The undo reservation is not a write outcome.
	}
	if !final.LibraryIdentityMixed {
		if !checkpoint.LibraryIdentityMixed && final.LibraryIdentity == checkpoint.LibraryIdentity {
			return
		}
		for i := range final.Ops {
			if final.Ops[i].LibraryIdentity == "" {
				final.Ops[i].LibraryIdentity = final.LibraryIdentity
			}
		}
		final.LibraryIdentityMixed = true
		final.LibraryIdentity = ""
	}
	for _, earlier := range checkpoint.Ops {
		identity := earlier.LibraryIdentity
		if identity == "" && !checkpoint.LibraryIdentityMixed {
			identity = checkpoint.LibraryIdentity
		}
		for i := range final.Ops {
			op := &final.Ops[i]
			if op.ID == earlier.ID && op.LibraryIdentity != identity {
				op.LibraryIdentity = ""
				break
			}
		}
	}
}

// foldPartialRuns collapses the op-level records of each run (see
// JournalEntry.Partial). A run that wrote its final record keeps only that
// record. A run with op-level records and no final record was cut short, so its
// records merge, in file order, into one entry at the first record's position:
// Partial stays true, OK is false and the summary counts what landed.
func foldPartialRuns(entries []JournalEntry) []JournalEntry {
	finished := make(map[string]int)
	for i, entry := range entries {
		if !entry.Partial {
			finished[entry.RunID] = i
		}
	}
	for _, entry := range entries {
		if i, ok := finished[entry.RunID]; entry.Partial && ok {
			compareFinalJournalEvidence(&entries[i], entry)
		}
	}
	merged := make(map[string]int)
	out := make([]JournalEntry, 0, len(entries))
	for _, entry := range entries {
		_, hasFinal := finished[entry.RunID]
		switch {
		case !entry.Partial:
			out = append(out, entry)
		case hasFinal:
		default:
			// Older checkpoints carry their evidence on the record, not the op.
			for i := range entry.Ops {
				if entry.Ops[i].LibraryIdentity == "" && !entry.LibraryIdentityMixed {
					entry.Ops[i].LibraryIdentity = entry.LibraryIdentity
				}
			}
			at, seen := merged[entry.RunID]
			if !seen {
				entry.OK = false
				entry.Summary = ResultSummary{}
				entry.Ops = append([]JournalOp(nil), entry.Ops...)
				merged[entry.RunID] = len(out)
				out = append(out, entry)
				at = len(out) - 1
			} else {
				run := &out[at]
				switch {
				case len(run.Ops) == 0:
					run.LibraryIdentity = entry.LibraryIdentity
					run.LibraryIdentityMixed = entry.LibraryIdentityMixed
				case len(entry.Ops) > 0 && (run.LibraryIdentityMixed || entry.LibraryIdentityMixed || run.LibraryIdentity != entry.LibraryIdentity):
					run.LibraryIdentity = ""
					run.LibraryIdentityMixed = true
				}
				if entry.Timestamp.After(run.Timestamp) {
					run.Timestamp = entry.Timestamp
				}
				if run.StartedAt == nil || (entry.StartedAt != nil && entry.StartedAt.Before(*run.StartedAt)) {
					run.StartedAt = entry.StartedAt
				}
				run.Ops = append(run.Ops, entry.Ops...)
			}
			recount := &out[at]
			for _, op := range entry.Ops {
				recount.Summary.Attempted++
				switch op.Status {
				case "applied":
					recount.Summary.Applied++
				case "conflict":
					recount.Summary.Conflicts++
				case "failed":
					recount.Summary.Failed++
				}
			}
		}
	}
	return out
}

func newestFirst(entries []JournalEntry) []JournalEntry {
	for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
		entries[i], entries[j] = entries[j], entries[i]
	}
	return entries
}

// ReadEntry returns the recorded run with the given id, or an error if absent.
// When the journal has an incomplete final record, a matching complete entry is
// still safe to return; an absent run is ambiguous and returns that error.
func ReadEntry(dir, runID string) (JournalEntry, error) {
	entries, err := ListEntries(dir)
	var incomplete *IncompleteJournalError
	if err != nil && !errors.As(err, &incomplete) {
		return JournalEntry{}, err
	}
	for _, e := range entries {
		if e.RunID == runID {
			return e, nil
		}
	}
	if incomplete != nil {
		return JournalEntry{}, incomplete
	}
	return JournalEntry{}, &JournalEntryNotFoundError{RunID: runID}
}
