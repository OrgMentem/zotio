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
	"os"
	"path/filepath"
	"slices"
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
// mirror and, for a delete that sync's read plane has not seen yet, writes its
// ADR-0007 deletion marker. localPlane marks a delete the read plane applied.
// runMutation calls it per op so the marker exists as soon as the delete
// landed; the final write-through repeats the (idempotent) reap and reports any
// failure.
var mirrorPermanentDelete func(key string, localPlane bool)

// The clients use the flags key while a request is in flight. Recorder hooks
// use the run ID, including after the engine has returned.
var journalRunsByFlags sync.Map  // *rootFlags -> *journalWriteTarget
var journalWriteTargets sync.Map // run ID -> *journalWriteTarget

type journalUndoScopeKey struct{}

type journalUndoScope struct {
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
			f.noteJournalWrite(writeIdentity(c, req.URL), false)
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

// journalDir is the per-install directory holding the append-only run journal,
// alongside the synced store.
func journalDir() (string, error) {
	return journalDirFor(activeGroupIDLocked())
}

func journalDirFor(gid string) (string, error) {
	name := "journal"
	switch {
	case demoActive():
		// The sample library's database sits beside the real one, so the
		// journal needs its own name to keep the real runs out of demo mode.
		name = "journal-demo"
	case gid != "":
		name = "journal-group-" + gid
	}
	dbPath, err := defaultDBPathFor(gid, "zotio")
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(dbPath), name), nil
}

// groupJournalDirs lists the existing journals of a group, one per spelling of
// its ID (222, 0222).
func groupJournalDirs(group string) ([]string, error) {
	id := canonicalGroupID(group)
	if id == "" || demoActive() {
		return nil, nil
	}
	own, err := journalDirFor(group)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Dir(own))
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, entry := range entries {
		if spelled, ok := strings.CutPrefix(entry.Name(), "journal-group-"); ok && isAllDigits(spelled) && canonicalGroupID(spelled) == id {
			dirs = append(dirs, filepath.Join(filepath.Dir(own), entry.Name()))
		}
	}
	return dirs, nil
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

// journalPersonalInspection says how to read a run of the personal journal
// while the base URL names a group.
const journalPersonalInspection = "to inspect it, set ZOTERO_BASE_URL to http://localhost:23119/api/users/0, select no group, and run 'zotio journal show %s' (it reads only the local journal); then check its items in Zotero and reverse the changes there by hand"

// journalUnknownLibraryErr refuses a run of the personal journal that records
// no library: matching keys in the group would not prove that it wrote there.
func journalUnknownLibraryErr(runID, group string) error {
	return usageErr(fmt.Errorf("journal library mismatch for run %s: it is in the personal (user) journal and records no library, so zotio cannot tell whether it wrote to group %s; "+journalPersonalInspection, runID, group, runID))
}

// journalEntryForGroup returns what a group may see of a run of the personal
// journal: the run, or only the operations of a mixed run that provably wrote
// to the group. Undo reads the whole run instead.
func journalEntryForGroup(entry mutation.JournalEntry, group string) (mutation.JournalEntry, bool) {
	if !journalEntryInGroup(entry, group) {
		return mutation.JournalEntry{}, false
	}
	if !entry.LibraryIdentityMixed {
		return entry, true
	}
	ops := make([]mutation.JournalOp, 0, len(entry.Ops))
	var summary mutation.ResultSummary
	for _, op := range entry.Ops {
		if journalIdentityGroup(op.LibraryIdentity) != canonicalGroupID(group) {
			continue
		}
		ops = append(ops, op)
		summary.Attempted++
		switch op.Status {
		case "applied":
			summary.Applied++
		case "conflict":
			summary.Conflicts++
		case "failed":
			summary.Failed++
		}
	}
	entry.Ops, entry.Summary = ops, summary
	return entry, true
}

// readJournalEntryForShow finds a run of the active library. A group also
// finds its runs in the personal journal (see journalEntryForGroup), and in the
// journals of other spellings of its ID, where undo looks for earlier undos.
func readJournalEntryForShow(runID string) (mutation.JournalEntry, error) {
	entry, dir, err := readJournalEntryForUndo(runID)
	if err != nil {
		aliases, dirsErr := groupJournalDirs(activeGroupIDLocked())
		if dirsErr != nil {
			return entry, err
		}
		for _, alias := range aliases {
			found, aliasErr := mutation.ReadEntry(alias, runID)
			if aliasErr == nil {
				return normalizeJournalEntry(found), nil
			}
			err = preferredJournalLookupErr(err, aliasErr)
		}
		return entry, err
	}
	own, err := journalDir()
	if err != nil {
		return entry, err
	}
	if dir == own {
		return entry, nil
	}
	group := activeGroupIDLocked()
	if visible, ok := journalEntryForGroup(entry, group); ok {
		return visible, nil
	}
	if journalEntryLibraryUnknown(entry) {
		return mutation.JournalEntry{}, journalUnknownLibraryErr(runID, group)
	}
	return mutation.JournalEntry{}, &mutation.JournalEntryNotFoundError{RunID: runID}
}

// listJournalEntries lists the runs of the active library, newest first. For a
// group it adds the group's runs from the personal journal. unknown holds the
// runs there that may be the group's but do not say so. incomplete reports a
// journal that could not be read whole.
func listJournalEntries(flags *rootFlags) (entries, unknown []mutation.JournalEntry, incomplete, err error) {
	dir, err := journalDir()
	if err != nil {
		return nil, nil, nil, err
	}
	entries, err = mutation.ListEntries(dir)
	var torn *mutation.IncompleteJournalError
	if err != nil && !errors.As(err, &torn) {
		return nil, nil, nil, fmt.Errorf("reading journal: %w", err)
	}
	incomplete = err
	group := activeGroupIDLocked()
	personalDir, err := journalDirFor("")
	if err != nil {
		return nil, nil, nil, err
	}
	if group == "" || personalDir == dir {
		return entries, nil, incomplete, nil
	}
	personal, err := mutation.ListEntries(personalDir)
	if err != nil {
		incomplete = errors.Join(incomplete, fmt.Errorf("the personal journal, which can hold earlier runs of this group: %w", err))
	}
	named := flags.baseURLNamesGroup(group)
	undone := make(map[string]bool)
	for _, entry := range personal {
		if entry.Undoes != "" {
			undone[entry.Undoes] = true
		}
	}
	merged := make([]mutation.JournalEntry, 0, len(entries))
	for _, entry := range personal {
		if visible, ok := journalEntryForGroup(entry, group); ok {
			for len(entries) > 0 && !entries[0].Timestamp.Before(entry.Timestamp) {
				merged, entries = append(merged, entries[0]), entries[1:]
			}
			merged = append(merged, visible)
		} else if named && entry.Undoes == "" && !undone[entry.RunID] && journalEntryLibraryUnknown(entry) {
			unknown = append(unknown, entry)
		}
	}
	return append(merged, entries...), unknown, incomplete, nil
}

// journalUnknownRunsNotice names earlier runs that a group's list leaves out
// because they record no library, or returns "" when there are none.
func journalUnknownRunsNotice(entries []mutation.JournalEntry, group string) string {
	if len(entries) == 0 {
		return ""
	}
	const shown = 5
	ids := make([]string, 0, shown)
	for _, entry := range entries[:min(len(entries), shown)] {
		ids = append(ids, entry.RunID)
	}
	more := ""
	if len(entries) > shown {
		more = fmt.Sprintf(" and %d older", len(entries)-shown)
	}
	return fmt.Sprintf("the personal journal holds %d earlier run(s) that record no library and can belong to group %s: %s%s. Show and undo refuse them for the group; "+journalPersonalInspection,
		len(entries), group, strings.Join(ids, ", "), more, "<run-id>")
}

func filterJournalWorkflow(entries []mutation.JournalEntry, workflowRunID string) []mutation.JournalEntry {
	if workflowRunID == "" {
		return entries
	}
	return slices.DeleteFunc(entries, func(entry mutation.JournalEntry) bool { return entry.WorkflowRunID != workflowRunID })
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
	legacyDir, err := journalDirFor("")
	if err != nil {
		return mutation.JournalEntry{}, "", err
	}
	legacyEntry, legacyErr := mutation.ReadEntry(legacyDir, runID)
	if legacyErr == nil {
		return normalizeJournalEntry(legacyEntry), legacyDir, nil
	}
	return mutation.JournalEntry{}, "", preferredJournalLookupErr(groupErr, legacyErr)
}

// journalEntryInGroup reports whether a run provably wrote to group. Earlier
// versions recorded a run that reached a group through the base URL as "user",
// in the personal journal; its write identities still name the group. A mixed
// run counts when any of its operations does: undo checks each one it reverses.
func journalEntryInGroup(entry mutation.JournalEntry, group string) bool {
	group = canonicalGroupID(group)
	if group == "" {
		return false
	}
	if id, ok := strings.CutPrefix(entry.Library, "group:"); ok {
		return canonicalGroupID(id) == group
	}
	if entry.LibraryIdentity != "" {
		return journalIdentityGroup(entry.LibraryIdentity) == group
	}
	if !entry.LibraryIdentityMixed {
		return false
	}
	for _, op := range entry.Ops {
		if journalIdentityGroup(op.LibraryIdentity) == group {
			return true
		}
	}
	return false
}

// journalIdentityGroup is the canonical group a write identity names:
// groups/<id>, or local:<server>/groups/<id> for a write through the desktop.
func journalIdentityGroup(identity string) string {
	parts := strings.Split(identity, "/")
	if len(parts) < 2 || parts[len(parts)-2] != "groups" {
		return ""
	}
	return canonicalGroupID(parts[len(parts)-1])
}

// journalEntryLibraryUnknown reports whether nothing in a run of the personal
// journal says which library it reached. A connector save has no identity
// either, but it only reaches the personal library.
func journalEntryLibraryUnknown(entry mutation.JournalEntry) bool {
	if normalizedJournalLibrary(entry.Library) != "user" || entry.LibraryIdentity != "" || entry.LibraryIdentityMixed {
		return false
	}
	for _, op := range entry.Ops {
		if op.LibraryIdentity != "" || op.Connector {
			return false
		}
	}
	return true
}

// ensureJournalLibraryMatches refuses an undo of a run of another library. A
// group accepts a run of the personal journal only when its recorded identity
// names the group. The current base URL proves nothing about an earlier run.
func ensureJournalLibraryMatches(entry mutation.JournalEntry) error {
	entryLibrary := normalizedJournalLibrary(entry.Library)
	currentLibrary := currentJournalLibrary()
	if entryLibrary == currentLibrary {
		return nil
	}
	if group := activeGroupIDLocked(); group != "" {
		if journalEntryInGroup(entry, group) {
			return nil
		}
		if journalEntryLibraryUnknown(entry) {
			return journalUnknownLibraryErr(entry.RunID, group)
		}
	}
	return fmt.Errorf("journal library mismatch for run %s: entry belongs to %s, current scope is %s", entry.RunID, humanJournalLibrary(entryLibrary), humanJournalLibrary(currentLibrary))
}

func journalWriteClientIdentity(c *client.Client) string {
	if c.ResolveWriteBase != nil {
		return ""
	}
	base, err := url.Parse(c.BaseURL)
	if err != nil {
		return ""
	}
	return writeIdentity(c, base)
}

func journalUndoWriteClient(flags *rootFlags, entry mutation.JournalEntry) (*client.Client, error) {
	if err := checkUndoRoute(flags, entry.RunID, entry.LibraryIdentity); err != nil {
		return nil, err
	}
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

// journalUndoMixedClient requires every reversed operation to have written to
// the current target. hideOthers counts the operations that did not instead of
// naming them.
func journalUndoMixedClient(flags *rootFlags, entry mutation.JournalEntry, inverse []mutation.Op, hideOthers bool) (*client.Client, error) {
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
	if len(missing) > 0 && hideOthers {
		return nil, preconditionErr(fmt.Errorf("run %s has mixed library evidence: %d operation(s) record no library, so none is undone", entry.RunID, len(missing)))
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
	if len(different) > 0 && hideOthers {
		return nil, preconditionErr(fmt.Errorf("run %s has mixed library evidence: %d operation(s) wrote to a library other than %s, so none is undone", entry.RunID, len(different), current))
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
	dir, err := journalDir()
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
	dir, err := journalDir()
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
			entries, unknown, incomplete, err := listJournalEntries(flags)
			if err != nil {
				return err
			}
			normalizeJournalEntries(entries)
			if entries == nil {
				entries = make([]mutation.JournalEntry, 0)
			}
			entries = filterJournalWorkflow(entries, workflowRunID)
			notice := journalUnknownRunsNotice(filterJournalWorkflow(unknown, workflowRunID), activeGroupIDLocked())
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
				if notice != "" {
					prov.MetaExtra = map[string]any{"warnings": []string{notice}}
				}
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
			switch {
			case flags.quiet:
			case len(entries) == 0:
				fmt.Fprintln(out, "No mutation runs found.")
			default:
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
			if notice != "" && !flags.quiet {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", notice)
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
			entry, err := readJournalEntryForShow(args[0])
			if err != nil {
				return journalEntryLookupErr(err)
			}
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
	var batch bool
	cmd := &cobra.Command{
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
  - tag renames: each item gets back the tags the rename changed
  - field changes whose previous value the run captured while it wrote (an
    enrichment's DOI or abstract, a line it appended to Extra): the field is
    restored, and a field you edited since is left as it is
  - created items (items create, import; not import pdf): the recorded items are
    moved to the Zotero trash, which is not a permanent delete; restore them from
    the trash. An item Zotero has not synced to the Web API yet stays live
  - trashed items (items delete) are restored from the trash, and restored
    items (items restore) are trashed again

What it refuses, and reports in "refused": field overwrites with no captured
previous value, merges, permanent deletes, creator renames, and creates whose Zotero key was not recorded. A refusal changes
nothing, so review the entry with "journal show <run-id>" before you rely on a
full reversal.

Take the run-id from "journal list". A workflow ID is not a run-id: undo each
entry it lists.`,
		Example: `  zotio journal undo 20260901T101500Z-1a2b3c4d          # preview: lists the tag changes and the items it would trash
  zotio journal undo 20260901T101500Z-1a2b3c4d --yes    # apply the reversal
  zotio journal undo 20260901T101500Z-1a2b3c4d --yes --batch  # trash a large import's items 50 per request`,
		Args:        cobra.ExactArgs(1),
		Annotations: map[string]string{"mcp:read-only": "false"},
		RunE: func(cmd *cobra.Command, args []string) error {
			// Checked before the entry is read or a route resolved, so a preview
			// cannot succeed for a flag set the apply refuses (ADR 0008).
			if batch {
				if flags.maxFailures > 0 {
					return usageErr(fmt.Errorf("--max-failures cannot be honoured with --batch: up to %d items travel in one request, so a failure cannot stop the items sent alongside it; drop one of the two flags", zoteroBatchWriteMax))
				}
				if cmd.Flags().Changed("continue-on-error") && !flags.continueOnError {
					return usageErr(fmt.Errorf("--continue-on-error=false cannot be honoured with --batch: up to %d items travel in one request, so the run cannot stop before the items already sent; drop one of the two flags", zoteroBatchWriteMax))
				}
			}
			entry, dir, err := readJournalEntryForUndo(args[0])
			if err != nil {
				return journalEntryLookupErr(err)
			}
			apply := resolveMutationMode(flags).Apply
			if err := refuseRecordedUndo(dir, entry.RunID, !apply); err != nil {
				return err
			}
			// The undo belongs to the active library's journal, also when the run
			// is a group's in the personal one. Earlier versions recorded such an
			// undo beside the run, and --group 0222 has its own journal beside
			// --group 222, so any of them can hold one.
			undoDir, err := journalDir()
			if err != nil {
				return err
			}
			groupDirs, err := groupJournalDirs(activeGroupIDLocked())
			if err != nil {
				return err
			}
			for _, other := range groupDirs {
				if other == dir {
					continue
				}
				if err := refuseRecordedUndo(other, entry.RunID, !apply); err != nil {
					return err
				}
			}
			// A group's undo of a run in the personal journal checks all of the
			// run, but reports only the operations that are the group's.
			hideOthers := dir != undoDir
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
			if hideOthers {
				visible, _ := journalEntryForGroup(entry, activeGroupIDLocked())
				_, refused = mutation.InverseOps(visible)
			}
			if entry.LibraryIdentityMixed {
				writeClient, err = journalUndoMixedClient(flags, entry, inverse, hideOthers)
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

			if children != nil && writeClient != nil {
				children.notesErr = checkNoteAccess(cmd.Context(), writeClient, flags)
			}

			if apply && !flags.continueOnError && children != nil && children.notesErr != nil {
				blocked, err := createsThatMayHoldNotes(writeClient, inverse)
				if err != nil {
					return classifyAPIError(err, flags)
				}
				if len(blocked) > 0 {
					return fmt.Errorf("nothing was undone, because %s may have notes this run did not create: %w; --continue-on-error undoes the run's other items now, after which this run cannot be undone again",
						strings.Join(blocked, ", "), children.notesErr)
				}
			}
			if apply && !flags.continueOnError {
				missing, err := unsyncedCreates(writeClient, inverse, children)
				if err != nil {
					return classifyAPIError(err, flags)
				}
				if len(missing) > 0 {
					return fmt.Errorf("nothing was undone: %s: %w; --continue-on-error undoes the run's other items now, after which this run cannot be undone again",
						strings.Join(missing, ", "), errUndoNotOnWritePlane)
				}
			}

			undoRunID := mutation.NewRunID(time.Now())
			scope := &journalUndoScope{}
			var reservationErr error
			reserve := func() error {
				if !scope.reserved && reservationErr == nil && mutationJournalRecorder != nil {
					reservationErr = reserveJournalUndo(undoDir, undoRunID, entry.RunID, journalWriteClientIdentity(writeClient))
					scope.reserved = reservationErr == nil
				}
				return reservationErr
			}
			var redirectErr *client.LibraryRedirectError
			// With --batch, trash and restore inverses read and write up to 50
			// items per request. Membership and field inverses, and any repeat
			// of a key already in the batch, keep the per-item path.
			var batchWriter *undoBatchWriter
			if batch {
				batchWriter = &undoBatchWriter{c: writeClient, reserve: reserve, keys: make(map[string]bool)}
			}
			ops := make([]mutation.Op, 0, len(inverse))
			var childConflicts []mutation.ResultItem
			var childrenNotChecked []mutation.ResultItem
			for _, inv := range inverse {
				path := replacePathParam("/items/{itemKey}", "itemKey", inv.Key)
				changes := inv.Changes
				op := mutation.Op{ID: inv.ID, Key: inv.Key, Kind: inv.Kind, Changes: changes, Reconciles: true, Undoes: entry.RunID}
				var batched *undoBatchChunk
				var batchIndex int
				if batchWriter != nil {
					switch inv.Kind {
					case "undo.item_create":
						batched, batchIndex = batchWriter.add(undoBatchOp{key: inv.Key, trash: true, owned: children})
					case "undo.item_restore":
						batched, batchIndex = batchWriter.add(undoBatchOp{key: inv.Key, trash: true})
					case "undo.item_trash":
						batched, batchIndex = batchWriter.add(undoBatchOp{key: inv.Key})
					}
				}
				if batched != nil {
					op.Dispatched = func() bool { return batchWriter.dispatched(batched, batchIndex) }
				}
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
						case errors.Is(err, errUndoNotOnWritePlane):
							detail = undoNotSyncedConflict(inv.Key)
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
					if batched != nil {
						return batchWriter.outcome(batched, batchIndex)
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
				if batch {
					// A rejected object travelled with its batch-mates and
					// cannot un-send them (ADR 0008).
					o.ContinueOnError = true
				}
			})
			attachUndoRefusals(&env, refused)
			env.Warnings = append(env.Warnings, hiddenAfterUndo(writeClient, env)...)
			if redirectErr != nil && errors.Is(runErr, mutation.ErrIncomplete) && env.Result.Summary.Applied == 0 {
				runErr = apiErr(redirectErr)
			}
			if batchWriter != nil && redirectErr == nil {
				runErr = batchRunErr(runErr, batchWriter.err, flags)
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
				env.Error = &mutation.Error{Code: "conflict", Message: undoChildConflictSummary(childConflicts)}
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
	cmd.Flags().BoolVar(&batch, "batch", false, "Trash or restore up to 50 items per request instead of one request per item. "+
		"Much faster when undoing a large import, but every item in a request reaches Zotero together, "+
		"so the undo always continues past a failure: --max-failures and --continue-on-error=false "+
		"are rejected rather than ignored. Each item still reports its own status and its own conflict, "+
		"and a created item with children the run did not create still stays.")
	return cmd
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
	// notesErr is why notes may be missing from the children the write plane
	// lists; an item that could hold one is then not trashed.
	notesErr error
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
		if (op.Status != "applied" && !mutation.ConfirmedCreate(op)) || (entry.LibraryIdentityMixed && op.LibraryIdentity != identity) {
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

// unsyncedCreate reports whether key, absent from the write plane, may still be
// a live item: the run created it through the desktop connector, and this
// machine mirrors it or keeps no mirror. A Web create was on the write plane,
// so its absence there means it is gone.
func (owned *journalChildOwnership) unsyncedCreate(key string) bool {
	if owned == nil || !owned.connector[key] {
		return false
	}
	switch classifyWritePlaneAbsence(key) {
	case absenceMirroredOnly:
		return true
	case absenceUnknown:
		// With no mirror at all nothing here says that the item is gone.
		db, err := openExistingStoreForWrite(context.Background(), "zotio")
		if db != nil {
			_ = db.Close()
		}
		return err == nil && db == nil && mirrorWriteThrough != nil
	}
	return false
}

type undoChildData struct {
	Key         string `json:"key"`
	ItemType    string `json:"itemType"`
	LinkMode    string `json:"linkMode"`
	ContentType string `json:"contentType"`
	DateAdded   string `json:"dateAdded"`
	Deleted     any    `json:"deleted"`
	ParentItem  any    `json:"parentItem"` // a key, or false for none
}

type undoItemState struct {
	undoChildData
	Data undoChildData `json:"data"`
	Meta struct {
		// A count, absent where the server keeps none, or false when the key
		// cannot read notes.
		NumChildren any `json:"numChildren"`
	} `json:"meta"`
}

// childless reports whether the server counted no children. A missing or
// withheld count is not evidence of none.
func (s undoItemState) childless() bool {
	n, ok := s.Meta.NumChildren.(float64)
	return ok && n == 0
}

func (s undoItemState) trashed() bool {
	return deletedFlagTruthy(s.Deleted) || deletedFlagTruthy(s.Data.Deleted)
}

// annotatable reports whether an attachment can have children. The Web API
// answers its /children route with HTTP 400 for anything but a PDF, an EPUB or a
// web snapshot.
func (s undoItemState) annotatable() bool {
	if s.Data.LinkMode == "linked_url" {
		return false
	}
	switch s.Data.ContentType {
	case "application/pdf", "application/epub+zip", "text/html":
		return true
	}
	return false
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

// errUndoNotOnWritePlane marks an item the run created through the desktop
// connector that this machine still mirrors while the write plane does not have
// it. Zotero may not have synced it yet, or the mirror row is stale; undo must
// not call the item gone.
var errUndoNotOnWritePlane = errors.New("created through Zotero desktop and not on the Zotero Web API: either Zotero has not synced it yet, or it was deleted since; trash it after the next Zotero sync with 'zotio items delete <key>', and if it is already gone, 'zotio sync --full' clears it from this machine")

// Inspect the parent and each child page on the plane that would receive the
// inverse. A nil ownership check is only used when reversing an item restore.
// A zero version means there is nothing to trash: the item is gone or already
// in the trash.
func inspectUndoTrash(c *client.Client, path, key string, owned *journalChildOwnership) (int, []string, error) {
	body, version, err := c.GetFromWriteBaseWithVersion(path, nil)
	if err != nil {
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			if owned.unsyncedCreate(key) {
				return 0, nil, fmt.Errorf("%s: %w", key, errUndoNotOnWritePlane)
			}
			return 0, nil, nil
		}
		return 0, nil, err
	}
	if version <= 0 {
		return 0, nil, fmt.Errorf("reading item version for %s: response did not include a version", key)
	}
	var parent undoItemState
	if err := json.Unmarshal(body, &parent); err != nil {
		return 0, nil, fmt.Errorf("reading item %s: %w", key, err)
	}
	if parent.trashed() {
		return 0, nil, nil
	}
	if owned == nil {
		return version, nil, nil
	}
	blocking, err := undoForeignChildren(c, path, key, parent, owned)
	if err != nil {
		return 0, nil, err
	}
	return version, blocking, nil
}

// undoForeignChildren pages through the parent's children on the write plane
// and returns every live child the run did not create. A live attachment the
// run did create is scanned the same way, because annotations made on it would
// go to the trash with the parent. A note or annotation, an attachment that
// cannot carry annotations, or an item that reports no children, needs no
// children read. The desktop reports no children for any attachment, so its
// count proves nothing. An attachment that no list names proves nothing either.
func undoForeignChildren(c *client.Client, path, key string, parent undoItemState, owned *journalChildOwnership) ([]string, error) {
	itemType := parent.Data.ItemType
	if itemType == "" {
		itemType = parent.ItemType
	}
	if itemType == "note" || itemType == "annotation" || (itemType == "attachment" && !parent.annotatable()) {
		return nil, nil
	}
	if owned.notesErr != nil && itemType != "attachment" {
		return nil, fmt.Errorf("%w for %s: %w", errUndoChildCoverage, key, owned.notesErr)
	}
	desktop := isLocalZoteroAPI(c.BaseURL)
	if parent.childless() && !desktop {
		return nil, nil
	}
	var blocking []string
	const pageSize = 100
	params := map[string]string{"limit": strconv.Itoa(pageSize)}
	listing := path + "/children"
	// The desktop lists no annotations under an attachment's /children. Its
	// keyed list names the attachment together with them, but leaves out an
	// attachment under a trashed item, which this undo may just have trashed.
	// The trash listing names that one together with its annotations.
	keyed := desktop && itemType == "attachment"
	listed, inTrash := false, false
	if keyed {
		listing, params["itemKey"] = "/items", key
	}
	var seen map[string]struct{}
	expected := -1
	for start := 0; ; {
		params["start"] = strconv.Itoa(start)
		body, _, totalHeader, err := c.GetFromWriteBaseWithVersionAndHeader(listing, params, "Total-Results")
		if err != nil {
			return nil, fmt.Errorf("%w for %s: %w", errUndoChildUnavailable, key, err)
		}
		page, err := decodeListPage[undoItemState](body, "children of "+key)
		if err != nil {
			return nil, fmt.Errorf("%w for %s: %w", errUndoChildCoverage, key, err)
		}
		total, err := strconv.Atoi(totalHeader)
		if err != nil || total < 0 || (expected >= 0 && expected != total) {
			return nil, fmt.Errorf("%w for %s: missing, invalid, or changing Total-Results", errUndoChildCoverage, key)
		}
		expected = total
		end := start + len(page)
		if len(page) > pageSize || end > expected || (len(page) < pageSize && end < expected) {
			return nil, fmt.Errorf("%w for %s: got %d of %d child rows", errUndoChildCoverage, key, end, expected)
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
				return nil, fmt.Errorf("%w for %s: response contains a child without a key", errUndoChildCoverage, key)
			}
			if _, duplicate := seen[childKey]; duplicate {
				return nil, fmt.Errorf("%w for %s: repeated child %s", errUndoChildCoverage, key, childKey)
			}
			seen[childKey] = struct{}{}
			if keyed && childKey == key {
				listed = true
				continue
			}
			if inTrash {
				// The listing holds the whole trash.
				if parent, _ := child.Data.ParentItem.(string); parent != key {
					continue
				}
			}
			if deletedFlagTruthy(child.Data.Deleted) || deletedFlagTruthy(child.Deleted) {
				continue
			}
			if !owned.contains(key, childKey, child) {
				blocking = append(blocking, childKey)
				continue
			}
			childType := child.Data.ItemType
			if childType == "" {
				childType = child.ItemType
			}
			if childType != "attachment" {
				continue
			}
			below, err := undoForeignChildren(c, replacePathParam("/items/{itemKey}", "itemKey", childKey), childKey, child, owned)
			if err != nil {
				return nil, err
			}
			blocking = append(blocking, below...)
		}
		if end < expected {
			start += pageSize
			continue
		}
		if !keyed || listed {
			return blocking, nil
		}
		if inTrash {
			return nil, fmt.Errorf("%w for %s: its annotations cannot be listed", errUndoChildCoverage, key)
		}
		listing, inTrash = "/items/trash", true
		start, expected, seen = 0, -1, nil
		delete(params, "itemKey")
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

// undoChildConflictSummary words the preview refusal for child conflicts. A
// verified foreign child is named as such; "cannot verify" is kept for items
// whose children could not all be read.
func undoChildConflictSummary(conflicts []mutation.ResultItem) string {
	var foreign, notSynced []string
	unverified := ""
	for _, conflict := range conflicts {
		detail, _ := conflict.Reason.(map[string]any)
		if keys, ok := detail["child_keys"].([]string); ok && detail["code"] == "foreign_children" {
			foreign = append(foreign, fmt.Sprintf("%s (children %s)", conflict.Key, strings.Join(keys, ", ")))
			continue
		}
		if detail["code"] == undoNotSyncedCode {
			notSynced = append(notSynced, conflict.Key)
			continue
		}
		if unverified == "" {
			unverified, _ = detail["message"].(string)
		}
	}
	var parts []string
	if len(foreign) > 0 {
		parts = append(parts, "created items have children this run did not create: "+strings.Join(foreign, "; "))
	}
	if len(notSynced) > 0 {
		parts = append(parts, strings.Join(notSynced, ", ")+": "+errUndoNotOnWritePlane.Error())
	}
	if unverified != "" {
		parts = append(parts, "cannot verify that all children of the created items belong to this run: "+unverified)
	}
	return strings.Join(parts, "; ")
}

func patchJournalUndo(c *client.Client, path string, body map[string]any, version int, reserve func() error) (string, any, error) {
	if reserve != nil {
		if err := reserve(); err != nil {
			return "failed", err.Error(), preconditionErr(err)
		}
	}
	return patchWithVersionGuard(c, path, body, version)
}

// undoInspectFailure maps a failed inspection before a trash write to the op's
// outcome. An unreadable or incomplete children scan is a conflict that leaves
// the item live; any other read failure, a library redirect included, fails
// the op.
func undoInspectFailure(key string, err error) (string, any, error) {
	var redirect *client.LibraryRedirectError
	if !errors.As(err, &redirect) && (errors.Is(err, errUndoChildCoverage) || errors.Is(err, errUndoChildUnavailable)) {
		return "conflict", undoChildCoverageConflict(err), nil
	}
	if errors.Is(err, errUndoNotOnWritePlane) {
		return "conflict", undoNotSyncedConflict(key), nil
	}
	return "failed", err.Error(), err
}

const undoNotSyncedCode = "not_on_write_plane"

func undoNotSyncedConflict(key string) map[string]any {
	return map[string]any{"code": undoNotSyncedCode, "message": fmt.Sprintf("%s: %v", key, errUndoNotOnWritePlane)}
}

func applyUndoTrash(c *client.Client, path, key string, owned *journalChildOwnership, reserve func() error) (string, any, error) {
	version, blocking, err := inspectUndoTrash(c, path, key, owned)
	if err != nil {
		return undoInspectFailure(key, err)
	}
	if version == 0 {
		return "no_op", undoAlreadyTrashed(), nil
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

func undoAlreadyTrashed() map[string]any {
	return map[string]any{
		"code": "already_trashed", "message": "item is already in the trash or gone from the write plane",
	}
}

// undoBatchOp is one trash or restore inverse that rides in a batched write.
type undoBatchOp struct {
	key string
	// trash sets deleted=1; false restores the item from the trash.
	trash bool
	// owned is the children check of an undone create; nil skips it.
	owned *journalChildOwnership
}

// undoBatchResult is an op's outcome decided before the write, or its slot in
// the chunk's write when it rides along (slot >= 0).
type undoBatchResult struct {
	status string
	detail any
	err    error
	slot   int
}

// undoBatchChunk holds up to zoteroBatchWriteMax ops: one list read, the
// children reads of parents that have children, and one array write.
type undoBatchChunk struct {
	ops     []undoBatchOp
	results []undoBatchResult // nil until the chunk is inspected
	updater *batchItemUpdater // nil when no op in the chunk needs a write
}

// undoBatchWriter is `journal undo --batch`: trash and restore inverses read
// and write 50 items per request instead of one read and one PATCH each.
//
// Each op runs the same checks as applyUndoTrash or applyUndoRestore, against
// the chunk's list read instead of a single-item read: a missing item is a
// no-op, a created item with children the run did not create is a conflict
// before anything is sent, and only the rest ride in the write. Each object
// carries its own read version, so a concurrent edit loses that object's
// precondition and is reported as that item's conflict (ADR 0008).
type undoBatchWriter struct {
	c       *client.Client
	reserve func() error
	chunks  []*undoBatchChunk
	// keys holds every batched key. A repeated key keeps the per-item path,
	// because two objects for one key in one write would race each other's
	// version.
	keys map[string]bool
	// err is the first request-level write failure.
	err error
}

// add places op in the open chunk and returns where it sits, or a nil chunk
// when its key is already batched.
func (w *undoBatchWriter) add(op undoBatchOp) (*undoBatchChunk, int) {
	if w.keys[op.key] {
		return nil, 0
	}
	w.keys[op.key] = true
	if n := len(w.chunks); n == 0 || len(w.chunks[n-1].ops) == zoteroBatchWriteMax {
		w.chunks = append(w.chunks, &undoBatchChunk{})
	}
	chunk := w.chunks[len(w.chunks)-1]
	chunk.ops = append(chunk.ops, op)
	return chunk, len(chunk.ops) - 1
}

// outcome reports one op's result. The engine calls it once per op, in order:
// the first op of a chunk pays for its reads, the first op that rides in the
// write reserves the undo and sends the chunk, and the rest read the result.
func (w *undoBatchWriter) outcome(chunk *undoBatchChunk, index int) (string, any, error) {
	if chunk.results == nil {
		w.inspect(chunk)
	}
	result := chunk.results[index]
	if result.slot < 0 {
		return result.status, result.detail, result.err
	}
	if w.reserve != nil {
		if err := w.reserve(); err != nil {
			return "failed", err.Error(), preconditionErr(err)
		}
	}
	status, detail, err := chunk.updater.outcome(result.slot)
	if w.err == nil {
		w.err = chunk.updater.Err()
	}
	if status == "applied" && detail == nil {
		detail = map[string]any{"deleted": chunk.ops[index].trash}
	}
	return status, detail, err
}

// dispatched reports whether the write carrying the op has left, so a
// cancelled run collects its outcome instead of calling it not attempted.
func (w *undoBatchWriter) dispatched(chunk *undoBatchChunk, index int) bool {
	return chunk.updater != nil && chunk.results[index].slot >= 0 && chunk.updater.dispatched(chunk.results[index].slot)
}

// inspect reads the chunk's items and decides each op before anything is
// written.
func (w *undoBatchWriter) inspect(chunk *undoBatchChunk) {
	chunk.results = make([]undoBatchResult, len(chunk.ops))
	keys := make([]string, len(chunk.ops))
	for i, op := range chunk.ops {
		keys[i] = op.key
	}
	rows, err := readUndoBatchItems(w.c, keys)
	if err != nil {
		for i := range chunk.results {
			chunk.results[i] = undoBatchResult{status: "failed", detail: err.Error(), err: err, slot: -1}
		}
		return
	}
	var objects []map[string]any
	for i, op := range chunk.ops {
		result := undoBatchResult{slot: -1}
		row, found := rows[op.key]
		switch {
		case op.trash && !found && op.owned.unsyncedCreate(op.key):
			result.status, result.detail = "conflict", undoNotSyncedConflict(op.key)
		case op.trash && (!found || row.state.trashed()):
			result.status, result.detail = "no_op", undoAlreadyTrashed()
		case !found:
			result.status, result.detail = "no_op", map[string]any{
				"code":    "item_gone",
				"message": "item no longer exists on the write plane; nothing to restore",
			}
		case row.version <= 0:
			result.err = fmt.Errorf("reading item version for %s: response did not include a version", op.key)
			result.status, result.detail = "failed", result.err.Error()
		case !op.trash && !row.state.trashed():
			result.status, result.detail = "no_op", map[string]any{
				"code":    "already_restored",
				"message": "item is already restored (not in the trash)",
			}
		default:
			if op.owned != nil {
				path := replacePathParam("/items/{itemKey}", "itemKey", op.key)
				blocking, err := undoForeignChildren(w.c, path, op.key, row.state, op.owned)
				if err != nil {
					result.status, result.detail, result.err = undoInspectFailure(op.key, err)
					break
				}
				if len(blocking) > 0 {
					result.status, result.detail = "conflict", undoChildConflict(op.key, blocking)
					break
				}
			}
			deleted := 0
			if op.trash {
				deleted = 1
			}
			result.slot = len(objects)
			objects = append(objects, map[string]any{"key": op.key, "version": row.version, "deleted": deleted})
		}
		chunk.results[i] = result
	}
	if len(objects) > 0 {
		chunk.updater = newBatchItemUpdater(w.c, "/items", "journal.undo", objects)
	}
}

type undoBatchRow struct {
	state   undoItemState
	version int
}

// unsyncedCreates lists the items the run created through the desktop connector
// that the write plane does not have yet. An apply asks before its first write:
// undoing the others would record the run as undone, and these items could then
// never be undone.
func unsyncedCreates(c *client.Client, inverse []mutation.Op, owned *journalChildOwnership) ([]string, error) {
	var keys []string
	for _, inv := range inverse {
		if inv.Kind == "undo.item_create" && owned.unsyncedCreate(inv.Key) {
			keys = append(keys, inv.Key)
		}
	}
	var missing []string
	for chunk := range slices.Chunk(keys, zoteroBatchWriteMax) {
		rows, err := readUndoBatchItems(c, chunk)
		if err != nil {
			return nil, err
		}
		for _, key := range chunk {
			if _, found := rows[key]; !found {
				missing = append(missing, key)
			}
		}
	}
	return missing, nil
}

// createsThatMayHoldNotes lists the created items that are live and could have a
// child note. An apply under a key that cannot read notes asks before its first
// write, for the same reason as unsyncedCreates.
func createsThatMayHoldNotes(c *client.Client, inverse []mutation.Op) ([]string, error) {
	var keys, blocked []string
	for _, inv := range inverse {
		if inv.Kind == "undo.item_create" {
			keys = append(keys, inv.Key)
		}
	}
	for chunk := range slices.Chunk(keys, zoteroBatchWriteMax) {
		rows, err := readUndoBatchItems(c, chunk)
		if err != nil {
			return nil, err
		}
		for _, key := range chunk {
			row, found := rows[key]
			if !found || row.state.trashed() {
				continue
			}
			switch row.state.Data.ItemType {
			case "note", "annotation", "attachment":
			default:
				blocked = append(blocked, key)
			}
		}
	}
	return blocked, nil
}

// hiddenAfterUndo warns about restored items that still lie under a trashed
// parent, as items restore does. It is advice: an item that cannot be read is
// left out.
func hiddenAfterUndo(c *client.Client, env mutation.Envelope) []string {
	if c == nil || env.Result == nil {
		return nil
	}
	restores := make(map[string]bool)
	for _, op := range env.Plan.Operations {
		restores[op.ID] = op.Kind == "undo.item_trash"
	}
	var keys []string
	for _, item := range env.Result.Items {
		if item.Status == "applied" && restores[item.OpID] {
			keys = append(keys, item.Key)
		}
	}
	parents := map[string]string{}
	for chunk := range slices.Chunk(keys, zoteroBatchWriteMax) {
		rows, err := readUndoBatchItems(c, chunk)
		if err != nil {
			continue
		}
		for key, row := range rows {
			if parent, _ := row.state.Data.ParentItem.(string); parent != "" {
				parents[key] = parent
			}
		}
	}
	if len(parents) == 0 {
		return nil
	}
	return stillHiddenAfterRestore(c, keys, parents)
}

// readUndoBatchItems reads up to zoteroBatchWriteMax items from the write
// plane in one request, trashed items included, exactly as a single-item read
// would see them. A key absent from the answer is gone. Total-Results must
// match the rows, so a short page can never pass for a gone item.
func readUndoBatchItems(c *client.Client, keys []string) (map[string]undoBatchRow, error) {
	body, _, totalHeader, err := c.GetFromWriteBaseWithVersionAndHeader("/items", map[string]string{
		"itemKey":        strings.Join(keys, ","),
		"includeTrashed": "1",
		"limit":          strconv.Itoa(len(keys)),
	}, "Total-Results")
	if err != nil {
		return nil, err
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("reading %d item(s): %w", len(keys), err)
	}
	if total, err := strconv.Atoi(totalHeader); err != nil || total != len(raw) {
		return nil, fmt.Errorf("reading %d item(s): got %d row(s) but Total-Results %q; the response is incomplete", len(keys), len(raw), totalHeader)
	}
	want := make(map[string]bool, len(keys))
	for _, key := range keys {
		want[key] = true
	}
	rows := make(map[string]undoBatchRow, len(raw))
	for _, item := range raw {
		var row undoBatchRow
		var head struct {
			Version any `json:"version"`
			Data    struct {
				Version any `json:"version"`
			} `json:"data"`
		}
		if err := json.Unmarshal(item, &row.state); err != nil {
			return nil, fmt.Errorf("reading %d item(s): %w", len(keys), err)
		}
		if err := json.Unmarshal(item, &head); err != nil {
			return nil, fmt.Errorf("reading %d item(s): %w", len(keys), err)
		}
		key := row.state.Key
		if key == "" {
			key = row.state.Data.Key
		}
		if !want[key] {
			return nil, fmt.Errorf("reading %d item(s): response contains item %q that was not requested", len(keys), key)
		}
		if _, duplicate := rows[key]; duplicate {
			return nil, fmt.Errorf("reading %d item(s): response repeats item %s", len(keys), key)
		}
		row.version = snapshotVersion(head.Version)
		if row.version == 0 {
			row.version = snapshotVersion(head.Data.Version)
		}
		rows[key] = row
	}
	return rows, nil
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
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			// Failing here would stop the undo after its first write, and the
			// run's remaining items could then never be undone.
			return "no_op", map[string]any{
				"code":    "item_gone",
				"message": "item no longer exists on the write plane; nothing to undo",
			}, nil, nil
		}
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
	var kept []string // what someone changed since the run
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
				} else if itemHasTag(nextTags, name) {
					kept = append(kept, fmt.Sprintf("tag %q", name))
				}
			}
			if took.Add != nil || took.Remove != nil {
				effective = append(effective, took)
			}
		case "collections":
			took := mutation.Change{Field: ch.Field}
			if name, ok := ch.Add.(string); ok && name != "" && !undoContains(nextColls, name) {
				if parent := stringFromMap(live, "parentItem"); parent != "" {
					// Zotero turns a child into a standalone item when a PATCH
					// files it, so the item moved under a parent stays there.
					return "conflict", map[string]any{
						"code":    "child_item",
						"message": fmt.Sprintf("the item is now a child of %s, and filing it into collection %s again would detach it", parent, name),
					}, nil, nil
				}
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
			} else if now := stringFromMap(live, ch.Field); now != written && now != prior {
				kept = append(kept, ch.Field)
			}
		}
	}
	if !tagsChanged && !collsChanged && !extraChanged && len(restoredFields) == 0 {
		if len(kept) > 0 {
			return "no_op", map[string]any{
				"code":    "changed_since",
				"message": "changed since the run and left as it is: " + strings.Join(kept, ", "),
				"kept":    kept,
			}, nil, nil
		}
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
