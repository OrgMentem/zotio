// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// cli surface for the mutation run-journal — the
// recorder hook wired on the real Execute() path, plus `journal list`/`show`.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/connector"
	"zotio/internal/mutation"
)

// mutationJournalRecorder, when non-nil, records applied mutation runs. It is
// set only on the real CLI entry (Execute), so unit tests that drive
// subcommands directly never write to the filesystem.
var mutationJournalRecorder func(env *mutation.Envelope) error

// mutationOutcomeRecorder, when non-nil, appends the op-level journal record of
// one op that already landed, from runMutation's per-op callback. It is what
// keeps a run killed between ops undoable: the run's own entry is written once,
// after the last op.
var mutationOutcomeRecorder func(runID, operation, mode string, op mutation.Op, item mutation.ResultItem) error

// mirrorPermanentDelete, when non-nil, reaps a just-purged item from the local
// mirror and writes its ADR-0007 deletion marker. runMutation calls it per op
// so the marker exists as soon as the delete landed; the final write-through
// repeats the (idempotent) reap and reports any failure.
var mirrorPermanentDelete func(key string)

// The clients use the flags key while a request is in flight. Recorder hooks
// use the run ID, including after the engine has returned.
var journalRunsByFlags sync.Map  // *rootFlags -> *journalWriteTarget
var journalWriteTargets sync.Map // run ID -> *journalWriteTarget

type journalUndoScopeKey struct{}

type journalUndoScope struct {
	dir      string
	reserved bool
}

type journalEvidence struct {
	identity    string
	seen, mixed bool
	connector   bool
	child       string
}

func (e *journalEvidence) add(id string) {
	if !e.seen {
		e.identity = id
		e.seen = true
	} else if e.identity != id {
		e.identity = ""
		e.mixed = true
	}
}

type journalWriteTarget struct {
	started time.Time
	undo    *journalUndoScope
	mu      sync.Mutex
	current journalEvidence
	all     journalEvidence
	ops     map[string]journalEvidence
}

func bindJournalWriteTarget(ctx context.Context, flags *rootFlags, runID string, ops []mutation.Op) (string, func()) {
	if runID == "" {
		runID = mutation.NewRunID(time.Now())
	}
	t := &journalWriteTarget{ops: make(map[string]journalEvidence, len(ops))}
	if ctx != nil {
		t.undo, _ = ctx.Value(journalUndoScopeKey{}).(*journalUndoScope)
	}
	// Apply finishes before the checkpoint recorder runs. A batch-mate
	// may report a shipped write without sending a new request.
	originals := make([]func() (string, any, error), len(ops))
	for i := range ops {
		op := &ops[i]
		if op.Apply == nil {
			continue
		}
		apply := op.Apply
		originals[i] = apply
		op.Apply = func() (string, any, error) {
			dispatched := op.Dispatched != nil && op.Dispatched()
			t.mu.Lock()
			if t.started.IsZero() {
				t.started = time.Now().UTC()
			}
			t.current = journalEvidence{}
			t.mu.Unlock()
			status, reason, err := apply()
			t.mu.Lock()
			evidence := t.current
			if !evidence.seen && !t.all.mixed && dispatched {
				evidence = t.all
			}
			if status == "applied" && err == nil {
				evidence.child = journalCreatedChild(op.Kind, reason)
			}
			t.ops[op.ID] = evidence
			t.mu.Unlock()
			return status, reason, err
		}
	}
	journalWriteTargets.Store(runID, t)
	previous, nested := journalRunsByFlags.Swap(flags, t)
	return runID, func() {
		if nested {
			journalRunsByFlags.Store(flags, previous)
		} else {
			journalRunsByFlags.Delete(flags)
		}
		journalWriteTargets.Delete(runID)
		for i, original := range originals {
			if original != nil {
				ops[i].Apply = original
			}
		}
	}
}

func recordedJournalTarget(runID string) *journalWriteTarget {
	target, _ := journalWriteTargets.Load(runID)
	t, _ := target.(*journalWriteTarget)
	return t
}

func (f *rootFlags) noteJournalWrite(identity string, connector bool) {
	target, ok := journalRunsByFlags.Load(f)
	if !ok {
		return
	}
	t := target.(*journalWriteTarget)
	t.mu.Lock()
	t.current.add(identity)
	t.all.add(identity)
	t.current.connector = t.current.connector || connector
	t.all.connector = t.all.connector || connector
	t.mu.Unlock()
}

func (f *rootFlags) observeJournalWebWrites(c *client.Client) {
	if f.zoteroApply() && (mutationJournalRecorder != nil || mutationOutcomeRecorder != nil) {
		c.OnWriteRequest = func(req *http.Request) {
			f.noteJournalWrite(client.LibraryIdentity(req.URL), false)
		}
	}
}

type journalConnectorTransport struct {
	base  http.RoundTripper
	flags *rootFlags
}

func (t journalConnectorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		switch req.URL.Path {
		case "/connector/saveItems", "/connector/saveAttachment", "/connector/saveStandaloneAttachment",
			"/connector/saveAttachmentFromResolver", "/connector/import", "/connector/updateSession":
			t.flags.noteJournalWrite("", true)
		}
	}
	if t.base == nil {
		return http.DefaultTransport.RoundTrip(req)
	}
	return t.base.RoundTrip(req)
}

func (f *rootFlags) observeJournalConnectorWrites(c *connector.Client) {
	if f.zoteroApply() && (mutationJournalRecorder != nil || mutationOutcomeRecorder != nil) {
		c.HTTP.Transport = journalConnectorTransport{base: c.HTTP.Transport, flags: f}
	}
}

func journalLibraryFromBase(base string) string {
	parsed, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return client.LibraryIdentity(parsed)
}

func (t *journalWriteTarget) stamp(entry *mutation.JournalEntry) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var evidence journalEvidence
	if !t.started.IsZero() {
		entry.StartedAt = &t.started
	}
	for i := range entry.Ops {
		op := &entry.Ops[i]
		if !mutation.OpLanded(mutation.ResultItem{Status: op.Status, Reason: op.Reason}) {
			continue
		}
		record := t.ops[op.ID]
		op.LibraryIdentity = record.identity
		op.Connector = record.connector
		op.CreatedChild = record.child
		evidence.add(record.identity)
		evidence.mixed = evidence.mixed || record.mixed
	}
	entry.LibraryIdentityMixed = evidence.mixed || t.all.mixed
	if !entry.LibraryIdentityMixed {
		entry.LibraryIdentity = evidence.identity
	}
}

func journalCreatedChild(kind string, reason any) string {
	detail, _ := reason.(map[string]any)
	switch kind {
	case "import_create":
		child, _ := detail["attachment_key"].(string)
		if upload, ok := detail["attachment_result"].(map[string]any); ok {
			if upload["upload"] == storedUploadUploaded {
				return child
			}
		} else if detail["attachment_created"] == true || detail["via"] == "connector" {
			return child
		}
	case "import_attach", "attachment_upload", "attachment_link":
		if child, _ := detail["attachment_key"].(string); kind == "import_attach" && child != "" {
			return child
		}
		if kind == "attachment_link" || detail["upload"] == storedUploadUploaded {
			child, _ := detail["item_key"].(string)
			return child
		}
	}
	return ""
}

func (t *journalWriteTarget) journalDir() (string, error) {
	if t != nil && t.undo != nil {
		return t.undo.dir, nil
	}
	return journalDir()
}

// journalDir is the per-install directory holding the append-only run journal,
// alongside the synced store.
func journalDir() (string, error) {
	return journalDirFor(activeGroupIDLocked())
}

func journalDirFor(gid string) (string, error) {
	name := "journal"
	if gid != "" {
		name = "journal-group-" + gid
	}
	dbPath, err := defaultDBPathFor(gid, "zotio")
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(dbPath), name), nil
}

func personalJournalDir() (string, error) {
	dbPath, err := defaultDBPath("zotio")
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(dbPath), "journal"), nil
}

func currentJournalLibrary() string {
	return currentJournalLibraryFor(activeGroupIDLocked())
}

func currentJournalLibraryFor(gid string) string {
	if gid != "" {
		return "group:" + gid
	}
	return "user"
}

func normalizedJournalLibrary(library string) string {
	if library == "" {
		return "user"
	}
	return library
}

func normalizeJournalEntry(entry mutation.JournalEntry) mutation.JournalEntry {
	entry.Library = normalizedJournalLibrary(entry.Library)
	return entry
}

func normalizeJournalEntries(entries []mutation.JournalEntry) {
	for i := range entries {
		entries[i] = normalizeJournalEntry(entries[i])
	}
}

func humanJournalLibrary(library string) string {
	library = normalizedJournalLibrary(library)
	if library == "user" {
		return "user"
	}
	if groupID, ok := strings.CutPrefix(library, "group:"); ok {
		return "group " + groupID
	}
	return library
}

func journalEntryLookupErr(err error) error {
	var incomplete *mutation.IncompleteJournalError
	if errors.As(err, &incomplete) {
		return degradedErr(fmt.Errorf("journal may omit the requested run: %w", incomplete))
	}
	var notFound *mutation.JournalEntryNotFoundError
	if errors.As(err, &notFound) {
		return notFoundErr(err)
	}
	return err
}

func journalLookupErrorPriority(err error) int {
	var notFound *mutation.JournalEntryNotFoundError
	if errors.As(err, &notFound) {
		return 1
	}
	var incomplete *mutation.IncompleteJournalError
	if errors.As(err, &incomplete) {
		return 2
	}
	return 3
}

func preferredJournalLookupErr(first, second error) error {
	if journalLookupErrorPriority(second) > journalLookupErrorPriority(first) {
		return second
	}
	return first
}

func readJournalEntryForUndo(runID string) (mutation.JournalEntry, string, error) {
	dir, err := journalDir()
	if err != nil {
		return mutation.JournalEntry{}, "", err
	}
	entry, groupErr := mutation.ReadEntry(dir, runID)
	if groupErr == nil {
		return normalizeJournalEntry(entry), dir, nil
	}
	if activeGroupIDLocked() == "" {
		return mutation.JournalEntry{}, "", groupErr
	}
	legacyDir, err := personalJournalDir()
	if err != nil {
		return mutation.JournalEntry{}, "", err
	}
	legacyEntry, legacyErr := mutation.ReadEntry(legacyDir, runID)
	if legacyErr == nil {
		return normalizeJournalEntry(legacyEntry), legacyDir, nil
	}
	return mutation.JournalEntry{}, "", preferredJournalLookupErr(groupErr, legacyErr)
}

func ensureJournalLibraryMatches(entry mutation.JournalEntry) error {
	entryLibrary := normalizedJournalLibrary(entry.Library)
	currentLibrary := currentJournalLibrary()
	if entryLibrary == currentLibrary {
		return nil
	}
	return fmt.Errorf("journal library mismatch for run %s: entry belongs to %s, current scope is %s", entry.RunID, humanJournalLibrary(entryLibrary), humanJournalLibrary(currentLibrary))
}

func journalWriteClientIdentity(c *client.Client) string {
	if c.ResolveWriteBase != nil {
		return ""
	}
	return journalLibraryFromBase(c.BaseURL)
}

func journalUndoWriteClient(flags *rootFlags, entry mutation.JournalEntry) (*client.Client, error) {
	c, err := flags.newWriteClient()
	if err != nil {
		return nil, preconditionErr(fmt.Errorf("cannot resolve the current write target for run %s (%s): %w", entry.RunID, entry.LibraryIdentity, err))
	}
	id := journalWriteClientIdentity(c)
	if id == "" {
		return nil, preconditionErr(fmt.Errorf("cannot resolve the current write target for run %s; configure the write target for %s", entry.RunID, entry.LibraryIdentity))
	}
	if id != entry.LibraryIdentity {
		return nil, usageErr(fmt.Errorf("journal library mismatch for run %s: recorded %s, current target %s; run the undo against the library the run wrote to", entry.RunID, entry.LibraryIdentity, id))
	}
	return c, nil
}

func journalUndoMixedClient(flags *rootFlags, entry mutation.JournalEntry, inverse []mutation.Op) (*client.Client, error) {
	identities := make(map[string]string, len(entry.Ops))
	for _, op := range entry.Ops {
		identities[op.ID] = op.LibraryIdentity
	}
	var missing []string
	for _, inv := range inverse {
		id := strings.TrimPrefix(inv.ID, "undo:")
		if identities[id] == "" {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return nil, preconditionErr(fmt.Errorf("run %s has mixed library evidence; operations without a verified library: %s", entry.RunID, strings.Join(missing, ", ")))
	}
	if len(inverse) == 0 {
		return nil, nil
	}
	c, err := flags.newWriteClient()
	if err != nil {
		return nil, preconditionErr(fmt.Errorf("cannot resolve the current write target for run %s: %w", entry.RunID, err))
	}
	current := journalWriteClientIdentity(c)
	if current == "" {
		return nil, preconditionErr(fmt.Errorf("cannot resolve the current write target for run %s", entry.RunID))
	}
	var different []string
	for _, inv := range inverse {
		id := strings.TrimPrefix(inv.ID, "undo:")
		if target := identities[id]; target != current {
			different = append(different, fmt.Sprintf("%s (%s)", id, target))
		}
	}
	if len(different) > 0 {
		return nil, preconditionErr(fmt.Errorf("run %s has mixed library evidence; these operations do not match %s: %s", entry.RunID, current, strings.Join(different, ", ")))
	}
	return c, nil
}

func resultHasCommittedWrite(result *mutation.Result) bool {
	if result == nil {
		return false
	}
	for _, item := range result.Items {
		detail, ok := item.Reason.(map[string]any)
		if ok && detail["committed"] == true {
			return true
		}
	}
	return false
}

// recordMutationJournal appends an entry for any run that applied a change or
// committed a write whose final identity could not be confirmed. It reports
// the resulting run ID through the envelope so callers can inspect or undo the
// write without guessing from timestamps.
func recordMutationJournal(env *mutation.Envelope) error {
	if env == nil || env.Result == nil {
		return nil
	}
	hasWrite := env.Result.Summary.Applied > 0 || resultHasCommittedWrite(env.Result)
	target := recordedJournalTarget(env.RunID)
	if !hasWrite && (target == nil || target.undo == nil || !target.undo.reserved) {
		env.Undoes = ""
		// Nothing was written, so there is no run to record — but leave a journal
		// object rather than null so one extraction path (`.journal.run_id`) works
		// across every outcome of a command instead of throwing on no-ops.
		env.Journal = map[string]any{"run_id": nil}
		return nil
	}
	entry, ok := mutation.BuildJournalEntry(*env, time.Now())
	if !ok {
		return nil
	}
	if !hasWrite {
		// A completed undo with no landed or uncertain writes releases its
		// reservation. Keep the final record so folding suppresses the partial
		// reservation, but do not claim that it reversed the original run.
		entry.Undoes = ""
		env.Undoes = ""
	}
	entry.WorkflowRunID = activeWorkflowRunID
	entry.Library = currentJournalLibrary()
	target.stamp(&entry)
	dir, err := target.journalDir()
	if err != nil {
		return err
	}
	if err := mutation.WriteEntry(dir, entry); err != nil {
		return err
	}
	journal := map[string]any{"run_id": entry.RunID}
	if entry.Undoes != "" {
		journal["undoes"] = entry.Undoes
	}
	if entry.WorkflowRunID != "" {
		journal["workflow_run_id"] = entry.WorkflowRunID
	}
	env.Journal = journal
	return nil
}

// recordMutationOutcome appends the op-level journal record for one landed op.
func recordMutationOutcome(runID, operation, mode string, op mutation.Op, item mutation.ResultItem) error {
	entry, ok := mutation.BuildJournalCheckpoint(runID, operation, mode, op, item, time.Now())
	if !ok {
		return nil
	}
	entry.WorkflowRunID = activeWorkflowRunID
	entry.Library = currentJournalLibrary()
	target := recordedJournalTarget(entry.RunID)
	target.stamp(&entry)
	dir, err := target.journalDir()
	if err != nil {
		return err
	}
	return mutation.WriteEntry(dir, entry)
}

func newJournalCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:         "journal",
		Short:       "Inspect the mutation run journal; workflow run --yes steps share an ID filterable with list --workflow",
		Annotations: map[string]string{"mcp:read-only": "true"},
	}
	cmd.AddCommand(newJournalListCmd(flags))
	cmd.AddCommand(newJournalShowCmd(flags))
	cmd.AddCommand(newJournalUndoCmd(flags))
	return cmd
}

func newJournalListCmd(flags *rootFlags) *cobra.Command {
	var workflowRunID string
	var limit int
	cmd := &cobra.Command{
		Use:         "list",
		Short:       "List recorded mutation runs, newest first",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateLimitFlag("--limit", limit); err != nil {
				return err
			}
			dir, err := journalDir()
			if err != nil {
				return err
			}
			entries, err := mutation.ListEntries(dir)
			var incomplete *mutation.IncompleteJournalError
			if err != nil && !errors.As(err, &incomplete) {
				return fmt.Errorf("reading journal: %w", err)
			}
			normalizeJournalEntries(entries)
			if entries == nil {
				entries = make([]mutation.JournalEntry, 0)
			}
			if workflowRunID != "" {
				filtered := entries[:0]
				for _, entry := range entries {
					if entry.WorkflowRunID == workflowRunID {
						filtered = append(filtered, entry)
					}
				}
				entries = filtered
			}
			if limit > 0 && len(entries) > limit {
				entries = entries[:limit]
			}
			if flags.asJSON {
				var rows any = entries
				if flags.compact && flags.selectFields == "" {
					rows = journalCompactRows(entries)
				}
				data, err := json.Marshal(rows)
				if err != nil {
					return err
				}
				filtered, err := applyFieldFlags(json.RawMessage(data), flags)
				if err != nil {
					return err
				}
				prov := DataProvenance{Source: "local", ResourceType: "journal"}
				wrapped, err := wrapWithProvenance(filtered, prov)
				if err != nil {
					return err
				}
				if !flags.quiet {
					if err := printOutput(cmd.OutOrStdout(), wrapped, true); err != nil {
						return err
					}
				}
				if incomplete != nil {
					return degradedErr(fmt.Errorf("journal list is incomplete; some runs may be omitted: %w", incomplete))
				}
				return nil
			}
			out := cmd.OutOrStdout()
			if len(entries) == 0 {
				fmt.Fprintln(out, "No mutation runs found.")
			} else {
				for _, e := range entries {
					ok := "ok"
					if !e.OK {
						ok = "incomplete"
					}
					fmt.Fprintf(out, "%s  %s  %-10s  %-24s  applied=%d  %s",
						e.RunID, e.Timestamp.Format("2006-01-02 15:04"), humanJournalLibrary(e.Library), e.Operation, e.Summary.Applied, ok)
					if e.LibraryIdentity != "" {
						fmt.Fprintf(out, "  library_identity=%s", e.LibraryIdentity)
					}
					if e.WorkflowRunID != "" {
						fmt.Fprintf(out, "  workflow=%s", e.WorkflowRunID)
					}
					fmt.Fprintln(out)
				}
			}
			if incomplete != nil {
				return degradedErr(fmt.Errorf("journal list is incomplete; some runs may be omitted: %w", incomplete))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&workflowRunID, "workflow", "", "Filter entries by workflow run ID")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum number of runs to return, newest first (0 = no limit)")
	return cmd
}

// journalCompactRows drops the bulky per-op detail from each run so --compact
// lists stay small; `journal show <run-id>` returns the ops.
func journalCompactRows(entries []mutation.JournalEntry) []map[string]any {
	rows := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		data, err := json.Marshal(entry)
		if err != nil {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal(data, &row); err != nil {
			continue
		}
		delete(row, "ops")
		rows = append(rows, row)
	}
	return rows
}

func newJournalShowCmd(flags *rootFlags) *cobra.Command {
	return &cobra.Command{
		Use:         "show <run-id>",
		Short:       "Show the operations recorded for one mutation run",
		Args:        cobra.ExactArgs(1),
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := journalDir()
			if err != nil {
				return err
			}
			entry, err := mutation.ReadEntry(dir, args[0])
			if err != nil {
				return journalEntryLookupErr(err)
			}
			entry = normalizeJournalEntry(entry)
			if flags.asJSON {
				data, err := json.Marshal(entry)
				if err != nil {
					return err
				}
				return printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Run %s · %s · %s · %s · applied=%d", entry.RunID, entry.Timestamp.Format("2006-01-02 15:04:05"), humanJournalLibrary(entry.Library), entry.Operation, entry.Summary.Applied)
			if entry.LibraryIdentity != "" {
				fmt.Fprintf(out, " · library_identity=%s", entry.LibraryIdentity)
			}
			if entry.WorkflowRunID != "" {
				fmt.Fprintf(out, " · workflow=%s", entry.WorkflowRunID)
			}
			fmt.Fprintln(out)
			for _, op := range entry.Ops {
				fmt.Fprintf(out, "  [%s] %s %s", op.Status, op.Kind, op.Key)
				if op.Destructive {
					fmt.Fprint(out, " (destructive)")
				}
				if len(op.Detail) > 0 {
					if detail, err := json.Marshal(op.Detail); err == nil {
						fmt.Fprintf(out, " %s", detail)
					}
				}
				fmt.Fprintln(out)
			}
			return nil
		},
	}
}

// refuseRecordedUndo checks the whole journal, including interrupted undo runs.
// The installation writer lock keeps the check and the reservation serialized.
func refuseRecordedUndo(dir, runID string, preview bool) error {
	entries, err := mutation.ListEntries(dir)
	var incomplete *mutation.IncompleteJournalError
	// Let a preview inspect the readable prefix. Apply must prove that
	// the torn tail does not conceal a reservation before it can write.
	if err != nil && (!preview || !errors.As(err, &incomplete)) {
		return journalEntryLookupErr(err)
	}
	for _, entry := range entries {
		if entry.Undoes == runID {
			return preconditionErr(fmt.Errorf("run %s already has recorded undo run %s; inspect that run before recovery", runID, entry.RunID))
		}
	}
	return nil
}

// journalUndoWriteEntry is a seam so tests can fail the reservation write.
var journalUndoWriteEntry = mutation.WriteEntry

// reserveJournalUndo writes the link before the first inverse request. Even a
// crash before its outcome arrives must prevent a later replay over new edits.
func reserveJournalUndo(dir, runID, undoes, libraryIdentity string) error {
	return journalUndoWriteEntry(dir, mutation.JournalEntry{
		SchemaVersion: mutation.JournalSchemaVersion,
		RunID:         runID, Undoes: undoes, Operation: "journal.undo",
		Library: currentJournalLibrary(), Mode: "apply", Timestamp: time.Now().UTC(),
		LibraryIdentity: libraryIdentity,
		Partial:         true,
	})
}

// newJournalUndoCmd reverses recorded membership changes, captured fields and
// reversible item lifecycle changes. It refuses a run with an earlier undo.
// Preview-first like every mutation: pass --yes to apply.
func newJournalUndoCmd(flags *rootFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "undo <run-id>",
		Short: "Reverse a recorded run's reversible changes (tags, collections, captured fields, created items)",
		Long: `Reverses what one journal entry recorded, as one new run that is itself journaled.
Without --yes it only previews the reversal; add --yes to apply it.
A run with an earlier recorded undo cannot be undone again. This also protects
interrupted undo runs: inspect the earlier undo before you recover its writes.
Undo checks the current library against the recorded identity of each change it reverses.
If the entry has no library identity, confirm the target account before you undo it.
Undo leaves a created item live if it has children that do not belong to the run.

What it reverses:
  - tag and collection additions and removals: each one is inverted
  - field changes whose previous value the run captured while it wrote (an
    enrichment's DOI or abstract, a line it appended to Extra): the field is
    restored, and a field you edited since is left as it is
  - created items (items create, import): the recorded items are moved to the
    Zotero trash, which is not a permanent delete; restore them from the trash
  - trashed items (items delete) are restored from the trash, and restored
    items (items restore) are trashed again

What it refuses, and reports in "refused": field overwrites with no captured
previous value, merges, permanent deletes, renames that replace one tag or collection
with another, and creates whose Zotero key was not recorded. A refusal changes
nothing, so review the entry with "journal show <run-id>" before you rely on a
full reversal.

Take the run-id from "journal list". A workflow ID is not a run-id: undo each
entry it lists.`,
		Example: `  zotio journal undo 20260901T101500Z-1a2b3c4d          # preview: lists the tag changes and the items it would trash
  zotio journal undo 20260901T101500Z-1a2b3c4d --yes    # apply the reversal`,
		Args:        cobra.ExactArgs(1),
		Annotations: map[string]string{"mcp:read-only": "false"},
		RunE: func(cmd *cobra.Command, args []string) error {
			entry, dir, err := readJournalEntryForUndo(args[0])
			if err != nil {
				return journalEntryLookupErr(err)
			}
			apply := resolveMutationMode(flags).Apply
			if err := refuseRecordedUndo(dir, entry.RunID, !apply); err != nil {
				return err
			}
			var writeClient *client.Client
			if entry.LibraryIdentity != "" {
				writeClient, err = journalUndoWriteClient(flags, entry)
				if err != nil {
					return err
				}
			}
			if err := ensureJournalLibraryMatches(entry); err != nil {
				return err
			}
			inverse, refused := mutation.InverseOps(entry)
			if entry.LibraryIdentityMixed {
				writeClient, err = journalUndoMixedClient(flags, entry, inverse)
				if err != nil {
					return err
				}
			} else if entry.LibraryIdentity == "" && !flags.quiet {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: run %s has no library identity: it predates identity recording or the write route could not verify the target. Confirm the target account before you undo it.\n", entry.RunID)
			}

			var children *journalChildOwnership
			for _, inv := range inverse {
				if inv.Kind == "undo.item_create" {
					children = newJournalChildOwnership(entry, writeClient)
					break
				}
			}
			if writeClient == nil && (children != nil || (apply && len(inverse) > 0)) {
				writeClient, err = flags.newWriteClient()
				if err != nil && apply {
					return err
				}
			}

			undoRunID := mutation.NewRunID(time.Now())
			scope := &journalUndoScope{dir: dir}
			var reservationErr error
			reserve := func() error {
				if !scope.reserved && reservationErr == nil && mutationJournalRecorder != nil {
					reservationErr = reserveJournalUndo(dir, undoRunID, entry.RunID, journalWriteClientIdentity(writeClient))
					scope.reserved = reservationErr == nil
				}
				return reservationErr
			}
			var redirectErr *client.LibraryRedirectError
			ops := make([]mutation.Op, 0, len(inverse))
			var childConflicts []mutation.ResultItem
			var childrenNotChecked []mutation.ResultItem
			for _, inv := range inverse {
				path := replacePathParam("/items/{itemKey}", "itemKey", inv.Key)
				changes := inv.Changes
				op := mutation.Op{ID: inv.ID, Key: inv.Key, Kind: inv.Kind, Changes: changes, Reconciles: true, Undoes: entry.RunID}
				if !apply && inv.Kind == "undo.item_create" {
					unchecked := mutation.ResultItem{OpID: inv.ID, Key: inv.Key, Status: "children_not_checked"}
					if writeClient == nil {
						childrenNotChecked = append(childrenNotChecked, unchecked)
					} else {
						_, blocking, err := inspectUndoTrash(writeClient, path, inv.Key, children)
						var detail map[string]any
						switch {
						case errors.Is(err, errUndoChildCoverage):
							detail = undoChildCoverageConflict(err)
						case err != nil:
							childrenNotChecked = append(childrenNotChecked, unchecked)
						case len(blocking) > 0:
							detail = undoChildConflict(inv.Key, blocking)
						}
						if detail != nil {
							childConflicts = append(childConflicts, mutation.ResultItem{
								OpID: inv.ID, Key: inv.Key, Status: "conflict", Reason: detail,
							})
						}
					}
				}
				// An inverse skips whatever the live item no longer holds, so
				// the mirror must replay and record only what the PATCH sent.
				var effective []mutation.Change
				op.Effective = func() []mutation.Change { return effective }
				op.Apply = func() (status string, detail any, err error) {
					defer func() {
						if err != nil && !client.IsAmbiguousWriteError(err) {
							var redirect *client.LibraryRedirectError
							if errors.As(err, &redirect) {
								redirectErr = redirect
							}
						}
					}()
					if writeClient == nil {
						return "failed", "no write client", errors.New("no write client")
					}
					switch inv.Kind {
					case "undo.item_create":
						return applyUndoTrash(writeClient, path, inv.Key, children, reserve)
					case "undo.item_restore":
						return applyUndoTrash(writeClient, path, inv.Key, nil, reserve)
					case "undo.item_trash":
						return applyUndoRestore(writeClient, path, reserve)
					}
					status, detail, landed, err := applyUndoMembership(writeClient, path, changes, reserve)
					effective = landed
					return status, detail, err
				}
				ops = append(ops, op)
			}

			ctx := context.WithValue(cmd.Context(), journalUndoScopeKey{}, scope)
			env, runErr := runMutation(ctx, flags, "journal.undo", ops, func(o *mutation.Options) {
				o.RunID = undoRunID
			})
			attachUndoRefusals(&env, refused)
			if redirectErr != nil && errors.Is(runErr, mutation.ErrIncomplete) && env.Result.Summary.Applied == 0 {
				runErr = apiErr(redirectErr)
			}
			if len(childrenNotChecked) > 0 && runErr == nil {
				journal, _ := env.Journal.(map[string]any)
				if journal == nil {
					journal = make(map[string]any)
				}
				journal["children_not_checked"] = childrenNotChecked
				env.Journal = journal
				env.Warnings = append(env.Warnings, fmt.Sprintf("cannot check children in this preview for %d item(s); apply will check again", len(childrenNotChecked)))
			}
			if len(childConflicts) > 0 && runErr == nil {
				journal, _ := env.Journal.(map[string]any)
				if journal == nil {
					journal = make(map[string]any)
				}
				journal["conflicts"] = childConflicts
				env.Journal = journal
				for _, conflict := range childConflicts {
					env.Warnings = append(env.Warnings, conflict.Reason.(map[string]any)["message"].(string))
				}
				env.OK = false
				env.Error = &mutation.Error{Code: "conflict", Message: "cannot verify that all children of the created items belong to this run"}
				runErr = env.Error
			}
			if !env.OK && runErr == nil {
				// attachUndoRefusals forced ok=false because nothing in this run was
				// reversible. Surface that on the exit code too — a caller that only
				// checks the process result (not the JSON body) must not see a clean
				// exit from a run that undid nothing.
				runErr = degradedErr(fmt.Errorf("journal.undo: %d op(s) refused; nothing was reversible", len(refused)))
			}

			if len(inverse) == 0 && !flags.asJSON {
				// Same JSON/agent gate as newJournalListCmd's list/show output: JSON
				// callers fall through to the full envelope below like every other
				// path, and only the interactive branch keeps the terse sentence
				// instead of the generic zero-op plan summary renderMutation would
				// otherwise print.
				fmt.Fprintf(cmd.OutOrStdout(), "Nothing reversible in run %s (%d op(s) refused).\n", entry.RunID, len(refused))
				for _, w := range env.Warnings {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", w)
				}
				return runErr
			}

			return renderMutationResult(cmd, flags, env, runErr, nil)
		},
	}
}

// attachUndoRefusals surfaces mutation.InverseOps' refusals in the envelope
// instead of only a human-readable stderr line, so a JSON/agent caller can see
// which recorded ops were skipped and why. mutation.ReversalRefusal already
// carries op id/key/kind/reason and is JSON-tagged for exactly this, so it is
// attached to env.Journal verbatim; a human-readable rendering of the same
// facts goes to env.Warnings, which renderMutation already prints on stderr
// for interactive callers and folds into the JSON envelope otherwise.
func attachUndoRefusals(env *mutation.Envelope, refused []mutation.ReversalRefusal) {
	if len(refused) == 0 {
		return
	}
	for _, r := range refused {
		env.Warnings = append(env.Warnings, fmt.Sprintf("skip %s %s (op %s): %s", r.Kind, r.Key, r.OpID, r.Reason))
	}
	// Merge, never replace: recordMutationJournal has already put this undo run's
	// own run_id here, and a caller needs it to trace or reverse the undo. A bare
	// assignment dropped it whenever a run mixed reversible ops with refusals.
	journal, _ := env.Journal.(map[string]any)
	if journal == nil {
		journal = map[string]any{}
	}
	journal["refused"] = refused
	env.Journal = journal
	// ok normally means "every attempted op succeeded" (see mutation.Run), which
	// still holds when refusals are mixed with successful reversals — the run
	// did everything it safely could, and the refusals remain visible above for
	// a caller who checks them. But when NO op was even planned (every recorded
	// op was refused), a bare ok=true reads as "successfully reversed" to a
	// caller that only checks that one field. Force it false so a fully-refused
	// run can never be mistaken for a fully-reversed no-op.
	if len(env.Plan.Operations) == 0 {
		env.OK = false
	}
}

// Allow for the clock difference between the connector and the journal.
const journalConnectorChildClockSkew = 2 * time.Minute

type journalChildOwnership struct {
	created    map[string]bool
	connector  map[string]bool
	start, end time.Time
}

func newJournalChildOwnership(entry mutation.JournalEntry, c *client.Client) *journalChildOwnership {
	owned := &journalChildOwnership{
		created: make(map[string]bool), connector: make(map[string]bool),
		start: entry.Timestamp.Add(-journalConnectorChildClockSkew),
		end:   entry.Timestamp.Add(journalConnectorChildClockSkew),
	}
	if entry.StartedAt != nil {
		owned.start = entry.StartedAt.Add(-journalConnectorChildClockSkew)
	}
	identity := ""
	if entry.LibraryIdentityMixed {
		identity = journalWriteClientIdentity(c)
	}
	for _, op := range entry.Ops {
		if op.Status != "applied" || (entry.LibraryIdentityMixed && op.LibraryIdentity != identity) {
			continue
		}
		if mutation.IsCreateKind(op.Kind) && op.Key != "" {
			owned.created[op.Key] = true
			detail, _ := op.Reason.(map[string]any)
			owned.connector[op.Key] = op.Connector || detail["via"] == "connector"
		}
		child := op.CreatedChild
		if child == "" {
			child = journalCreatedChild(op.Kind, op.Reason)
		}
		if child != "" {
			owned.created[child] = true
		}
	}
	return owned
}

type undoChildData struct {
	Key       string `json:"key"`
	ItemType  string `json:"itemType"`
	DateAdded string `json:"dateAdded"`
	Deleted   any    `json:"deleted"`
}

type undoItemState struct {
	undoChildData
	Data undoChildData `json:"data"`
	Meta struct {
		NumChildren *int `json:"numChildren"`
	} `json:"meta"`
}

func (owned *journalChildOwnership) contains(parent, key string, child undoItemState) bool {
	if owned.created[key] {
		return true
	}
	itemType, addedAt := child.Data.ItemType, child.Data.DateAdded
	if itemType == "" {
		itemType = child.ItemType
	}
	if addedAt == "" {
		addedAt = child.DateAdded
	}
	if !owned.connector[parent] || itemType != "attachment" {
		return false
	}
	added, err := parseZoteroTime(addedAt)
	return err == nil && !added.Before(owned.start) && !added.After(owned.end)
}

var errUndoChildCoverage = errors.New("incomplete children scan")
var errUndoChildUnavailable = errors.New("children read failed")

// Inspect the parent and each child page on the plane that would receive the
// inverse. A nil ownership check is only used when reversing an item restore.
func inspectUndoTrash(c *client.Client, path, key string, owned *journalChildOwnership) (int, []string, error) {
	body, version, err := c.GetFromWriteBaseWithVersion(path, nil)
	if err != nil {
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return 0, nil, nil
		}
		return 0, nil, err
	}
	if version <= 0 {
		return 0, nil, fmt.Errorf("reading item version for %s: response did not include a version", key)
	}
	if owned == nil {
		return version, nil, nil
	}
	var parent undoItemState
	if err := json.Unmarshal(body, &parent); err != nil {
		return 0, nil, fmt.Errorf("reading item %s: %w", key, err)
	}
	itemType := parent.Data.ItemType
	if itemType == "" {
		itemType = parent.ItemType
	}
	if itemType == "note" || itemType == "annotation" || (parent.Meta.NumChildren != nil && *parent.Meta.NumChildren == 0) {
		return version, nil, nil
	}
	var blocking []string
	const pageSize = 100
	params := map[string]string{"limit": strconv.Itoa(pageSize)}
	var seen map[string]struct{}
	expected := -1
	for start := 0; ; start += pageSize {
		params["start"] = strconv.Itoa(start)
		body, _, totalHeader, err := c.GetFromWriteBaseWithVersionAndHeader(path+"/children", params, "Total-Results")
		if err != nil {
			return 0, nil, fmt.Errorf("%w for %s: %w", errUndoChildUnavailable, key, err)
		}
		page, err := decodeListPage[undoItemState](body, "children of "+key)
		if err != nil {
			return 0, nil, fmt.Errorf("%w for %s: %w", errUndoChildCoverage, key, err)
		}
		total, err := strconv.Atoi(totalHeader)
		if err != nil || total < 0 || (expected >= 0 && expected != total) {
			return 0, nil, fmt.Errorf("%w for %s: missing, invalid, or changing Total-Results", errUndoChildCoverage, key)
		}
		expected = total
		end := start + len(page)
		if len(page) > pageSize || end > expected || (len(page) < pageSize && end < expected) {
			return 0, nil, fmt.Errorf("%w for %s: got %d of %d child rows", errUndoChildCoverage, key, end, expected)
		}
		if seen == nil && len(page) > 0 {
			seen = make(map[string]struct{}, len(page))
		}
		for _, child := range page {
			childKey := child.Key
			if childKey == "" {
				childKey = child.Data.Key
			}
			if childKey == "" {
				return 0, nil, fmt.Errorf("%w for %s: response contains a child without a key", errUndoChildCoverage, key)
			}
			if _, duplicate := seen[childKey]; duplicate {
				return 0, nil, fmt.Errorf("%w for %s: repeated child %s", errUndoChildCoverage, key, childKey)
			}
			seen[childKey] = struct{}{}
			if deletedFlagTruthy(child.Data.Deleted) || deletedFlagTruthy(child.Deleted) {
				continue
			}
			if !owned.contains(key, childKey, child) {
				blocking = append(blocking, childKey)
			}
		}
		if end == expected {
			return version, blocking, nil
		}
	}
}

func undoChildConflict(parent string, children []string) map[string]any {
	return map[string]any{
		"code":       "foreign_children",
		"child_keys": children,
		"message":    fmt.Sprintf("item %s has children this run did not create: %s", parent, strings.Join(children, ", ")),
	}
}

func undoChildCoverageConflict(err error) map[string]any {
	return map[string]any{"code": "children_incomplete", "message": err.Error()}
}

func patchJournalUndo(c *client.Client, path string, body map[string]any, version int, reserve func() error) (string, any, error) {
	if reserve != nil {
		if err := reserve(); err != nil {
			return "failed", err.Error(), preconditionErr(err)
		}
	}
	return patchWithVersionGuard(c, path, body, version)
}

func applyUndoTrash(c *client.Client, path, key string, owned *journalChildOwnership, reserve func() error) (string, any, error) {
	version, blocking, err := inspectUndoTrash(c, path, key, owned)
	if err != nil {
		var redirect *client.LibraryRedirectError
		if !errors.As(err, &redirect) && (errors.Is(err, errUndoChildCoverage) || errors.Is(err, errUndoChildUnavailable)) {
			return "conflict", undoChildCoverageConflict(err), nil
		}
		return "failed", err.Error(), err
	}
	if version == 0 {
		return "no_op", map[string]any{
			"code": "already_trashed", "message": "item is already gone from the write plane",
		}, nil
	}
	if len(blocking) > 0 {
		return "conflict", undoChildConflict(key, blocking), nil
	}
	status, detail, err := patchJournalUndo(c, path, map[string]any{"deleted": 1}, version, reserve)
	if err != nil {
		return status, detail, err
	}
	if detail == nil {
		detail = map[string]any{"deleted": true}
	}
	return status, detail, nil
}

// applyUndoRestore takes an item out of the trash, guarded by a version read
// from the write plane. An item that is gone or no longer trashed is a no-op.
func applyUndoRestore(c *client.Client, path string, reserve func() error) (string, any, error) {
	body, version, err := c.GetFromWriteBaseWithVersion(path, nil)
	if err != nil {
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return "no_op", map[string]any{
				"code":    "item_gone",
				"message": "item no longer exists on the write plane; nothing to restore",
			}, nil
		}
		return "failed", err.Error(), err
	}
	if version <= 0 {
		err := fmt.Errorf("reading item version: response did not include a version")
		return "failed", err.Error(), err
	}
	if !itemIsTrashed(body) {
		return "no_op", map[string]any{
			"code":    "already_restored",
			"message": "item is already restored (not in the trash)",
		}, nil
	}
	status, detail, err := patchJournalUndo(c, path, map[string]any{"deleted": 0}, version, reserve)
	if err != nil {
		return status, detail, err
	}
	if detail == nil {
		detail = map[string]any{"deleted": false}
	}
	return status, detail, nil
}

// itemIsTrashed reports whether an item response marks the item as trashed,
// with the flag at the top level or under data.
func itemIsTrashed(body json.RawMessage) bool {
	var item struct {
		Deleted any `json:"deleted"`
		Data    struct {
			Deleted any `json:"deleted"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &item) != nil {
		return true
	}
	return deletedFlagTruthy(item.Deleted) || deletedFlagTruthy(item.Data.Deleted)
}

// deletedFlagTruthy reads Zotero's deleted flag, which is absent, a bool or a
// number depending on the plane and the item state.
func deletedFlagTruthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case float64:
		return t != 0
	}
	return false
}

// applyUndoMembership re-reads the item and applies the inverse changes in a
// single version-checked PATCH: tag and collection membership, the field
// restores and Extra-line removals an op recorded at write time. The state
// being inverted and the precondition guarding it both come from the plane
// the PATCH lands on, so the read cannot describe a different library than the
// write.
//
// Every inverse is conditional on the live item, so an edit made after the
// run survives: a tag is dropped only while present, a field is restored only
// while it still holds the value the run wrote, and an Extra line is removed
// only while present. A line that is gone leaves Extra untouched and never
// fails the undo.
//
// The returned changes are the part of changes the PATCH actually carried.
// The mirror replays and records those, not the plan: replaying a skipped
// field restore would overwrite the user's later edit in the mirror and pin it
// there with a pending-write marker.
func applyUndoMembership(c *client.Client, path string, changes []mutation.Change, reserve func() error) (string, any, []mutation.Change, error) {
	data, version, err := c.GetFromWriteBaseWithVersion(path, nil)
	if err != nil {
		return "failed", err.Error(), nil, err
	}
	tags, err := itemDataTags(data)
	if err != nil {
		return "failed", err.Error(), nil, err
	}
	colls, err := itemCollections(data)
	if err != nil {
		return "failed", err.Error(), nil, err
	}
	_, live := enrichItemFields(data)

	nextTags := copyItemTags(tags)
	nextColls := append([]string(nil), colls...)
	nextExtra := stringFromMap(live, "extra")
	tagsChanged, collsChanged, extraChanged := false, false, false
	restoredFields := map[string]any{}
	effective := make([]mutation.Change, 0, len(changes))
	for _, ch := range changes {
		switch ch.Field {
		case "tags":
			took := mutation.Change{Field: ch.Field, TagType: ch.TagType}
			if name, ok := ch.Add.(string); ok && name != "" && !itemHasTag(nextTags, name) {
				tag := map[string]any{"tag": name}
				if ch.TagType != 0 {
					tag["type"] = ch.TagType
				}
				nextTags = append(nextTags, tag)
				tagsChanged = true
				took.Add = name
			}
			if name, ok := ch.Remove.(string); ok && name != "" {
				if filtered, removed := undoDropTag(nextTags, name, ch.TagType); removed {
					nextTags, tagsChanged = filtered, true
					took.Remove = name
				}
			}
			if took.Add != nil || took.Remove != nil {
				effective = append(effective, took)
			}
		case "collections":
			took := mutation.Change{Field: ch.Field}
			if name, ok := ch.Add.(string); ok && name != "" && !undoContains(nextColls, name) {
				nextColls = append(nextColls, name)
				collsChanged = true
				took.Add = name
			}
			if name, ok := ch.Remove.(string); ok && name != "" {
				if filtered, removed := undoDropString(nextColls, name); removed {
					nextColls, collsChanged = filtered, true
					took.Remove = name
				}
			}
			if took.Add != nil || took.Remove != nil {
				effective = append(effective, took)
			}
		case extraLineField:
			line, ok := ch.Remove.(string)
			if !ok || line == "" {
				return "failed", "cannot undo an Extra line change without the recorded line", nil, fmt.Errorf("invalid %q change", ch.Field)
			}
			if next, removed := removeExtraLine(nextExtra, line); removed {
				nextExtra, extraChanged = next, true
				effective = append(effective, ch)
			}
		default:
			// A recorded field restore: Remove is the value the run wrote and
			// Add the value it replaced. Anything else cannot be inverted.
			written, wroteOK := ch.Remove.(string)
			prior, priorOK := ch.Add.(string)
			if !wroteOK || !priorOK {
				return "failed", fmt.Sprintf("cannot undo change on field %q", ch.Field), nil, fmt.Errorf("irreversible field %q", ch.Field)
			}
			if stringFromMap(live, ch.Field) == written && written != prior {
				restoredFields[ch.Field] = prior
				effective = append(effective, ch)
			}
		}
	}
	if !tagsChanged && !collsChanged && !extraChanged && len(restoredFields) == 0 {
		return "no_op", "already in reversed state", nil, nil
	}

	body := map[string]any{}
	for field, prior := range restoredFields {
		body[field] = prior
	}
	if tagsChanged {
		body["tags"] = nextTags
	}
	if collsChanged {
		body["collections"] = nextColls
	}
	if extraChanged {
		body["extra"] = nextExtra
	}
	// Fail closed rather than dispatch an unguarded PATCH: Zotero rejects a
	// key-based write with no precondition, and a server that accepted one
	// would let this reversal silently clobber a concurrent edit.
	status, detail, err := patchJournalUndo(c, path, body, version, reserve)
	return status, detail, effective, err
}

func undoContains(items []string, want string) bool {
	for _, s := range items {
		if s == want {
			return true
		}
	}
	return false
}

// undoDropString removes the FIRST occurrence of drop. An undo reverses one
// recorded addition, so it must not delete a duplicate membership that the
// recorded mutation never created.
func undoDropString(items []string, drop string) ([]string, bool) {
	out := make([]string, 0, len(items))
	removed := false
	for _, s := range items {
		if !removed && s == drop {
			removed = true
			continue
		}
		out = append(out, s)
	}
	return out, removed
}

func undoDropTag(tags []map[string]any, name string, tagType int) ([]map[string]any, bool) {
	out := make([]map[string]any, 0, len(tags))
	removed := false
	for _, tagObj := range tags {
		tagName, _ := tagObj["tag"].(string)
		if tagName == name && itemTagType(tagObj) == tagType {
			removed = true
			continue
		}
		out = append(out, copyItemTag(tagObj))
	}
	return out, removed
}
