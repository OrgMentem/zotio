// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Vault sync materializes one Markdown note per item into a PKM vault, keyed on
// the Better BibTeX / native citation key, with zotero:// backlinks (item
// select + per-annotation open-pdf). Re-runs are idempotent: only the managed
// frontmatter keys and fenced annotations block are updated; user prose and any
// other frontmatter keys are preserved verbatim. Reads the local store (run
// `sync` first); the stdout note-template generator remains for one-off scripting.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"zotio/internal/cliutil"
	"zotio/internal/config"
	"zotio/internal/mutation"
	"zotio/internal/store"
)

const (
	vaultAnnBegin = "<!-- zotio:annotations (auto-generated; edits here are overwritten on sync) -->"
	vaultAnnEnd   = "<!-- /zotio:annotations -->"

	// Managed-content fences (title/abstract) are swapped wholesale each sync;
	// the notes fence delimits the user-owned region that push sends to a Zotero
	// child note. Markers are matched as whole trimmed lines; keep them stable
	// because they are persisted inside user files.
	vaultTitleBegin    = "<!-- zotio:title -->"
	vaultTitleEnd      = "<!-- /zotio:title -->"
	vaultAbstractBegin = "<!-- zotio:abstract -->"
	vaultAbstractEnd   = "<!-- /zotio:abstract -->"
	vaultNotesBegin    = "<!-- zotio:notes-begin -->"
	vaultNotesEnd      = "<!-- zotio:notes-end -->"

	// Some Windows editors start a file with a byte order mark.
	utf8BOM = "\ufeff"
)

// vaultMeta is the per-item data rendered into a note.
type vaultMeta struct {
	Key             string
	CiteKey         string
	Title           string
	Authors         []string
	Year            string
	ItemType        string
	DOI             string
	URL             string
	Abstract        string
	Collections     []string
	Library         string // API library segment, e.g. "users/99999" or "groups/123".
	CollectionNames []string
	Tags            []string // manual and automatic Zotero tags, de-duplicated and sorted.
	Venue           string   // publicationTitle, else bookTitle, else proceedingsTitle.
	// Related holds ready-to-render links for dc:relation neighbours (both
	// directions): a wikilink to the neighbour's note when it is in the same
	// vault run, a zotero://select link otherwise. Sorted and de-duplicated.
	Related []string
}

// fmEntry is one frontmatter key and its rendered line(s). A managed entry with
// no lines owns its key without rendering it: merge removes an existing line.
type fmEntry struct {
	key   string
	lines []string
}

type vaultSyncResult struct {
	Key     string `json:"key"`
	CiteKey string `json:"citekey,omitempty"`
	File    string `json:"file"`
	Status  string `json:"status"` // created | updated | unchanged | would_create | would_update | failed | file_busy
	Note    string `json:"note,omitempty"`
}

func newVaultCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "vault",
		Short: "Sync the library into an Obsidian/Logseq Markdown vault",
	}
	cmd.AddCommand(newVaultSyncCmd(flags))
	cmd.AddCommand(newVaultPushCmd(flags))
	cmd.AddCommand(newVaultConflictsCmd(flags))
	cmd.AddCommand(newVaultResolveCmd(flags))
	cmd.AddCommand(newVaultPullCmd(flags))
	cmd.AddCommand(newVaultAuditCmd(flags))
	return cmd
}

func newVaultSyncCmd(flags *rootFlags) *cobra.Command {
	var (
		flagOut        string
		flagFormat     string
		flagCollection string
		flagTag        string
		flagItemType   string
		flagLimit      int
		flagScope      string
	)

	cmd := &cobra.Command{
		Use:   "sync [--vault <dir>]",
		Short: "Create/update one Markdown note per item in a vault (idempotent)",
		Long: `Materialize literature notes into an Obsidian or Logseq vault from the local
store (run 'sync' first). Notes are named from the citation key, carry zotero://
backlinks, and embed current annotations in a managed block.

Re-running is idempotent and non-destructive: only the managed frontmatter keys
and the fenced annotations block change; your prose and other frontmatter keys
are preserved.

Previews by default, showing create/update/unchanged without writing. Pass --yes
to write; --dry-run always wins over --yes. Each note that would be created or
updated counts as one change against --max-changes.

--collection, --tag and --item-type combine (collection AND tag AND type).
--scope selects one cohort through the shared grammar instead
(collection:KEY, tag:NAME, item:KEY, query:TEXT, saved-search:KEY), and joins
arms with AND to intersect them (collection:KEY AND tag:NAME). --scope is
refused alongside a filter that means a different cohort: --item-type has no
--scope arm, and --collection or --tag must match the scope or be one of its
AND arms.`,
		Example: `  zotio vault sync                 # uses [vault] root/notes_dir from config
  zotio vault sync --vault ~/vault/refs --yes
  zotio vault sync --vault ~/vault/refs --collection ABCD2345 --dry-run
  zotio vault sync --vault ~/vault/refs --scope query:transformer --dry-run`,
		Annotations: map[string]string{"mcp:read-only": "false"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			if err := validateLimitFlag("--limit", flagLimit); err != nil {
				return err
			}
			if err := refuseEmptySelectors(cmd, "collection", "tag", "item-type", "scope"); err != nil {
				return err
			}
			if flagCollection != "" {
				if err := validateKeyArg("collection", flagCollection); err != nil {
					return err
				}
			}
			outDir := strings.TrimSpace(flagOut)
			format := strings.ToLower(strings.TrimSpace(flagFormat))
			// Fall back to [vault] config so --vault/--format are optional once
			// configured; explicit flags always win.
			if vc := vaultConfig(flags); vc != nil {
				if outDir == "" {
					resolved, err := vaultResolveOut(vc)
					if err != nil {
						return err
					}
					outDir = resolved
				}
				if !cmd.Flags().Changed("format") && strings.TrimSpace(vc.Format) != "" {
					format = strings.ToLower(strings.TrimSpace(vc.Format))
				}
			}
			if format == "" {
				format = "obsidian"
			}
			if format != "obsidian" && format != "logseq" {
				return usageErr(fmt.Errorf("invalid format %q: must be obsidian or logseq", format))
			}
			if outDir == "" {
				return usageErr(fmt.Errorf("no vault directory: pass --vault <dir> or set [vault].root in config"))
			}
			flagOut = outDir

			// --collection and --tag lower to scope expressions, so a run that sets
			// both spellings must mean one cohort. --item-type has no arm in the
			// grammar at all: a cohort cannot express "and of this type", and
			// intersecting it with --scope here would give --scope a meaning in this
			// one command that it has nowhere else. Refuse instead; the three
			// filters keep combining exactly as before whenever --scope is absent.
			effectiveScope, err := reconcileScopeFlags(flagScope,
				scopeSugarFor("collection", "collection", flagCollection),
				scopeSugarFor("tag", "tag", flagTag),
				scopeSugarFlag{name: "item-type", set: strings.TrimSpace(flagItemType) != ""},
			)
			if err != nil {
				return err
			}

			// .Apply is true only under --yes without --dry-run, so preview
			// defaults to true and --dry-run always beats --yes.
			preview := !resolveMutationMode(flags).Apply
			run := func() error {
				return executeVaultSync(cmd, flags, outDir, format, flagCollection, flagTag, flagItemType, effectiveScope, flagLimit, preview)
			}
			if preview {
				return run()
			}
			return withVaultWriterLock(cmd, outDir, "syncing vault", func() error {
				if vaultSyncAfterLock != nil {
					vaultSyncAfterLock()
				}
				return run()
			})
		},
	}

	cmd.Flags().StringVar(&flagOut, "vault", "", "Vault directory (overrides [vault].root + notes_dir from config)")
	cmd.Flags().StringVar(&flagFormat, "format", "obsidian", "Note format: obsidian or logseq")
	// --collection and --tag predate --scope and stay supported; they lower to
	// --scope collection:KEY / tag:NAME (see reconcileScopeFlags). --item-type has
	// no scope spelling, so it is only usable without --scope.
	cmd.Flags().StringVar(&flagCollection, "collection", "", "Only sync items in this collection key")
	cmd.Flags().StringVar(&flagTag, "tag", "", "Only sync items with this tag")
	cmd.Flags().StringVar(&flagItemType, "item-type", "", "Only sync items of this type")
	cmd.Flags().IntVar(&flagLimit, "limit", 0, "Maximum items to sync (0 = all)")
	cmd.Flags().StringVar(&flagScope, "scope", scopeFlagDefaultUnset, scopeFlagUsageDefaultLibrary)

	return cmd
}

// vaultSyncAfterLock is a test seam used to establish a writer has acquired
// its output-directory lock before its vault scan begins.
var vaultSyncAfterLock func()

func withVaultWriterLock(cmd *cobra.Command, outDir, operation string, fn func() error) error {
	lockPath, canonicalOut, err := outputWriterLockPath(outDir)
	if err != nil {
		return fmt.Errorf("resolving vault output path: %w", err)
	}
	return withPathWriterLock(cmd, lockPath, fmt.Sprintf("%s %q", operation, canonicalOut), fn)
}

// executeVaultSync always classifies every note in preview mode first (no
// writes, no mkdir) so --max-changes can refuse an oversized run before it
// touches the filesystem. When preview is false it then re-runs the same
// items in apply mode, reusing the filenames the first pass already resolved.
func executeVaultSync(cmd *cobra.Command, flags *rootFlags, outDir, format, collection, tag, itemType, scopeExpr string, limit int, preview bool) error {
	rawDB, err := openStoreForRead(cmd.Context(), "zotio")
	if err != nil {
		return fmt.Errorf("opening database: %w", err)
	}
	if rawDB == nil {
		return preconditionErr(fmt.Errorf("no local data. Run '%s' first", syncCommandFor("zotio sync")))
	}
	defer rawDB.Close()

	sel, err := resolveScopeSelection(cmd, flags, "vault sync", localQueryStore{rawDB}, scopeExpr)
	if err != nil {
		return err
	}

	query := store.ItemQuery{
		ItemType:   itemType,
		Tag:        tag,
		Collection: collection,
		TopOnly:    true,
		Sort:       "title",
		Direction:  "asc",
		Limit:      limit,
	}
	// A cohort is a key set, so it is applied after the query returns. The SQL
	// LIMIT has to come off for that: it would cut rows before the cohort filter
	// and sync fewer notes than the cohort holds.
	if sel.restricted() {
		query.Limit = 0
	}
	items, err := rawDB.QueryItemsContext(cmd.Context(), query)
	if err != nil {
		return fmt.Errorf("querying items: %w", err)
	}
	if collection != "" && len(items) == 0 {
		// As --scope collection:KEY does: an empty collection is an empty
		// cohort, a mistyped key is an error.
		if err := verifyMirrorCollectionExists(cmd.Context(), rawDB, collection); err != nil {
			return err
		}
	}
	if sel.restricted() {
		scoped := make([]json.RawMessage, 0, len(items))
		for _, raw := range items {
			if sel.allows(vaultItemMeta(raw).Key) {
				scoped = append(scoped, raw)
			}
		}
		// Cap where the SQL LIMIT used to cap: before the literature filter, so
		// --limit keeps meaning "consider this many items", not "write this many
		// notes".
		if limit > 0 && len(scoped) > limit {
			scoped = scoped[:limit]
		}
		items = scoped
	}

	// Select literature items first, then batch-load annotations for all of
	// them in one query, and create the vault dir once instead of inside the
	// per-note loop.
	metas := make([]vaultMeta, 0, len(items))
	keys := make([]string, 0, len(items))
	// Notes are bound to the library whose data the mirror holds: an explicit
	// --group or Web base, else the library the mirrored rows name. The API
	// key's owner names the Web write account, not that library. "" means a
	// personal library whose ID nothing here proves.
	libraryID, warning, err := flags.readLibraryIdentityWithMirror(localQueryStore{rawDB})
	if err != nil {
		return err
	}
	if warning != "" {
		fmt.Fprintln(cmd.ErrOrStderr(), "warning: "+warning)
	}
	collNames := loadCollectionNames(rawDB)
	for _, raw := range items {
		meta := vaultItemMeta(raw)
		if !isRegularLiteratureItem(meta.ItemType) {
			continue
		}
		meta.Library = libraryID
		meta.CollectionNames = resolveCollectionNames(meta.Collections, collNames)
		metas = append(metas, meta)
		keys = append(keys, meta.Key)
	}

	annByKey, err := rawDB.AnnotationsForItems(keys)
	if err != nil {
		return fmt.Errorf("querying annotations: %w", err)
	}

	// Index this library's managed notes by Zotero key so a re-sync updates
	// the same file even when the citation key changed, and new notes avoid
	// colliding with an existing managed or foreign file. A note of another
	// library with the same item key is never reused. scanVaultIndex
	// tolerates a missing outDir, so this is safe to run before any write.
	idx, err := scanVaultIndex(outDir, libraryID)
	if err != nil {
		return err
	}
	claimed := make(map[string]bool, len(metas))
	filenames := make([]string, len(metas))
	refusals := make([]string, len(metas))
	adopted := make([]bool, len(metas))
	anns := make([][]annotationSummary, len(metas))
	noteByKey := make(map[string]string, len(metas))
	for i, meta := range metas {
		anns[i] = annotationSummariesSorted(annByKey[meta.Key])
		filenames[i], refusals[i] = resolveNoteFilename(meta, outDir, idx, claimed)
		adopted[i] = idx.adopted[filenames[i]]
		if refusals[i] == "" {
			noteByKey[meta.Key] = filenames[i]
		}
	}

	// Related links need every note name in the run, so they are projected only
	// after all filenames are resolved.
	relations, err := loadVaultRelations(cmd.Context(), rawDB, libraryID, vaultLibraryIDFor("", flags))
	if err != nil {
		return err
	}
	for i := range metas {
		metas[i].Related = vaultRelatedLinks(libraryID, metas[i].Key, relations.local[metas[i].Key], relations.external[metas[i].Key], noteByKey)
	}

	results := make([]vaultSyncResult, 0, len(metas))
	writes := 0
	for i, meta := range metas {
		if refusals[i] != "" {
			results = append(results, vaultSyncResult{Key: meta.Key, CiteKey: meta.CiteKey, File: filenames[i], Status: "skipped", Note: refusals[i]})
			continue
		}
		res, werr := syncVaultNote(meta, anns[i], format, outDir, filenames[i], true /* preview: classify only, never write */)
		if werr != nil {
			return werr
		}
		if res.Status == "created" || res.Status == "updated" {
			writes++
		}
		results = append(results, vaultAdoptionNote(res, meta, adopted[i]))
	}

	// One synthetic op per note write; CheckGates only inspects Changes
	// and Destructive, so ID/Key/Kind carry no runtime meaning here. A preview
	// evaluates the same gate so it predicts what apply refuses.
	ops := make([]mutation.Op, writes)
	for i := range ops {
		ops[i] = mutation.Op{Kind: "vault_note_write", Changes: []mutation.Change{{Field: "note"}}}
	}
	if gateErr := vaultGateFailure(cmd, flags, "vault_sync", ops); gateErr != nil {
		return gateErr
	}

	if preview {
		for i := range results {
			switch results[i].Status {
			case "created":
				results[i].Status = "would_create"
			case "updated":
				results[i].Status = "would_update"
			}
		}
	} else {
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return fmt.Errorf("creating vault dir: %w", err)
		}

		results = results[:0]
		for i, meta := range metas {
			if refusals[i] != "" {
				results = append(results, vaultSyncResult{Key: meta.Key, CiteKey: meta.CiteKey, File: filenames[i], Status: "skipped", Note: refusals[i]})
				continue
			}
			res, werr := syncVaultNote(meta, anns[i], format, outDir, filenames[i], false)
			if werr != nil {
				res = vaultSyncResult{Key: meta.Key, CiteKey: meta.CiteKey, File: filenames[i], Status: "failed", Note: werr.Error()}
			}
			results = append(results, vaultAdoptionNote(res, meta, adopted[i]))
		}
	}

	return printVaultSyncReport(cmd, results, outDir, format, flags)
}

// vaultAdoptionNote tells the user that sync bound a note that recorded no
// library to this run's library. That is safe only because no note in the
// vault names another library; the next sync records the binding.
func vaultAdoptionNote(res vaultSyncResult, meta vaultMeta, adopted bool) vaultSyncResult {
	// Only a note that sync writes gets bound.
	if !adopted || meta.Library == "" || res.Status != "updated" {
		return res
	}
	note := "note recorded no library; bound to " + meta.Library
	if res.Note != "" {
		note = res.Note + "; " + note
	}
	res.Note = note
	return res
}

// syncVaultNote writes (or previews) a single item's note and reports the
// resulting status. A genuine read error is no longer swallowed; writes go
// through an atomic temp-file + rename that refuses to clobber a concurrent
// Obsidian/iCloud edit, re-merging once before reporting file_busy.
func syncVaultNote(meta vaultMeta, anns []annotationSummary, format, outDir, filename string, preview bool) (vaultSyncResult, error) {
	annBlock := renderAnnotationBlockIn(meta.Library, anns)
	path := filepath.Join(outDir, filename)
	existing, readErr := readVaultFile(path)
	if readErr != nil {
		return vaultSyncResult{Key: meta.Key, CiteKey: meta.CiteKey, File: filename, Status: "failed", Note: readErr.Error()}, nil
	}
	if why := vaultMergeRefusal(existing, meta); why != "" {
		return vaultSyncResult{Key: meta.Key, CiteKey: meta.CiteKey, File: filename, Status: "skipped", Note: why}, nil
	}

	content, boundary := buildVaultNote(existing, meta, annBlock, format)
	result := vaultSyncResult{Key: meta.Key, CiteKey: meta.CiteKey, File: filename, Status: noteStatus(existing, content)}
	if boundary {
		result.Note = "needs_notes_boundary: add a single '## Notes' heading or notes markers to enable note sync"
	}

	if result.Status == "unchanged" {
		return result, nil
	}
	// atomicReplace refuses a symlink and other non-regular targets; check
	// here so the preview reports what the apply would.
	if _, err := checkAtomicOutputTarget(path); err != nil {
		result.Status, result.Note = "failed", err.Error()
		return result, nil
	}
	if preview {
		return result, nil
	}

	if err := atomicReplace(path, existing, []byte(content)); err != nil {
		if !errors.Is(err, errVaultFileBusy) {
			return vaultSyncResult{}, fmt.Errorf("writing %s: %w", path, err)
		}
		// The file changed under us (Obsidian/iCloud). Re-read, re-merge once.
		existing2, rErr := readVaultFile(path)
		if rErr == nil {
			if why := vaultMergeRefusal(existing2, meta); why != "" {
				result.Status, result.Note = "skipped", why
				return result, nil
			}
			content2, boundary2 := buildVaultNote(existing2, meta, annBlock, format)
			err2 := atomicReplace(path, existing2, []byte(content2))
			if err2 == nil {
				result.Status = noteStatus(existing2, content2)
				if boundary2 {
					result.Note = "needs_notes_boundary: add a single '## Notes' heading or notes markers to enable note sync"
				}
				return result, nil
			}
			if !errors.Is(err2, errVaultFileBusy) {
				return vaultSyncResult{}, fmt.Errorf("writing %s: %w", path, err2)
			}
		}
		result.Status = "file_busy"
		result.Note = "file changed during sync; left unmodified"
	}
	return result, nil
}

// vaultMergeRefusal checks, at the moment of the merge, that an existing note is
// still this item's note in this library. The index chose the file earlier; a
// note that names another item or another library is never rewritten.
func vaultMergeRefusal(existing []byte, meta vaultMeta) string {
	if len(existing) == 0 {
		return ""
	}
	id := parseVaultNoteIdentity(string(existing))
	_, _, _, annOK := annotationBlockSpan(string(existing))
	switch {
	case id.key == "":
		return ""
	case id.key != meta.Key:
		return "note now belongs to item " + id.key + "; left unmodified"
	case id.recordedLibrary() != "" && vaultLibrariesDiffer(id.recordedLibrary(), meta.Library):
		return "note belongs to library " + vaultLibraryLabel(id.recordedLibrary()) + ", not " + vaultLibraryLabel(meta.Library) + "; left unmodified"
	case !annOK:
		return "damaged annotation markers: need one begin line followed by one end line, both outside the notes markers; left unmodified"
	}
	return ""
}

// noteStatus classifies the outcome of (re)building a note's content.
func noteStatus(existing []byte, content string) string {
	if len(existing) == 0 {
		return "created"
	}
	if content == string(existing) {
		return "unchanged"
	}
	return "updated"
}

// buildVaultNote renders a fresh note (no existing file) or merges managed
// regions into an existing one, returning the content and whether the user notes
// region could not be unambiguously established (needs_notes_boundary).
func buildVaultNote(existing []byte, meta vaultMeta, annBlock, format string) (string, bool) {
	if len(existing) == 0 {
		return renderVaultNote(meta, annBlock, format), false
	}
	return mergeVaultNote(string(existing), meta, annBlock, format)
}

// readVaultFile returns nil,nil when the file does not exist, and a real error
// for any other failure (permission, IO, a directory at the path).
func readVaultFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return data, nil
}

var errVaultFileBusy = errors.New("vault file changed during sync")

// atomicReplace writes and prepares newContent before its final byte comparison.
// The comparison narrows the window in which an uncooperative Obsidian/iCloud
// writer can be clobbered, but rename cannot provide a cross-application CAS.
var vaultBeforeFinalCompare func()

func atomicReplace(path string, expected, newContent []byte) error {
	// Rename replaces a symlink's own inode instead of writing through it, so
	// a note kept as a link would silently become a regular file. Refuse it
	// like export does.
	if _, err := checkAtomicOutputTarget(path); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if fi, statErr := os.Stat(path); statErr == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".zpp-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(newContent); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return err
	}
	if vaultBeforeFinalCompare != nil {
		vaultBeforeFinalCompare()
	}
	// This is deliberately the last possible check before rename. Another process
	// can still replace the path after it, because the filesystem has no portable
	// compare-and-swap rename.
	if _, err := checkAtomicOutputTarget(path); err != nil {
		return err
	}
	cur, err := readVaultFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(cur, expected) {
		return errVaultFileBusy
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return vaultSyncDir(filepath.Dir(path))
}

// vaultSyncDir is a seam so tests can observe directory-sync failures.
var vaultSyncDir = syncDirectory

// syncDirectory flushes a directory entry change (rename) to stable storage.
// Windows cannot open or sync directories, so it is a no-op there.
func syncDirectory(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return err
	}
	return d.Close()
}

// vaultIndex maps a Zotero item key to the basename of this library's existing
// managed note (and the reverse) so re-syncs update the same file and new notes
// avoid collisions. Notes of other libraries are absent from both maps: their
// files only block their names. byFile is keyed by vaultNameKey.
type vaultIndex struct {
	byKey  map[string]string
	byFile map[string]string
	// unscoped maps an item key to the note that records it with no library in
	// a vault that also holds another library's notes. Sync reports the item
	// instead of binding that note or writing a second note beside it.
	unscoped map[string]string
	// unscopedWhy is the scope's refusal text for each unscoped note.
	unscopedWhy map[string]string
	// adopted names the notes bound to this library only because the vault
	// holds no other library's notes.
	adopted map[string]bool
}

// scanVaultIndex indexes the managed notes in outDir that belong to active, the
// library of the run ("" for the personal library while its user ID is not
// cached).
func scanVaultIndex(outDir, active string) (vaultIndex, error) {
	idx := vaultIndex{
		byKey:       map[string]string{},
		byFile:      map[string]string{},
		unscoped:    map[string]string{},
		unscopedWhy: map[string]string{},
		adopted:     map[string]bool{},
	}
	type indexedNote struct {
		name string
		id   vaultNoteIdentity
	}
	var notes []indexedNote
	var noteErr error
	walk, err := walkVaultNotes(outDir, false, func(f vaultWalkFile) error {
		if !f.top {
			return nil
		}
		if f.err != nil {
			noteErr = fmt.Errorf("reading vault note %s: %w", f.path, f.err)
			return noteErr
		}
		// The identity falls back to the item key embedded in the zotero://
		// select link so older managed notes are updated in place instead of
		// duplicated as "foreign" files.
		if f.id.key != "" {
			notes = append(notes, indexedNote{name: filepath.Base(f.path), id: f.id})
		}
		return nil
	})
	switch {
	case noteErr != nil:
		return idx, noteErr
	case errors.Is(err, fs.ErrNotExist):
		return idx, nil
	case err != nil:
		return idx, fmt.Errorf("reading vault dir %s: %w", outDir, err)
	}
	// Notes sync writes live in the vault root, but whether the vault holds one
	// library is decided over the whole vault, nested folders included.
	scope := walk.scope(active)
	for _, n := range notes {
		switch scope.owner(n.id) {
		case vaultNoteForeign:
			continue
		case vaultNoteUnscoped:
			if _, dup := idx.unscoped[n.id.key]; !dup {
				idx.unscoped[n.id.key] = n.name
				idx.unscopedWhy[n.id.key] = scope.refusal(n.id)
			}
			continue
		case vaultNoteAdopted:
			idx.adopted[n.name] = true
		}
		idx.byFile[vaultNameKey(n.name)] = n.id.key
		if _, dup := idx.byKey[n.id.key]; !dup {
			idx.byKey[n.id.key] = n.name // ReadDir is sorted: first file wins, deterministically
		}
	}
	return idx, nil
}

// frontmatterKeyValue returns the unquoted value of a top-level frontmatter key.
func frontmatterKeyValue(content, key string) string {
	fmLines, _, has := splitObsidianFrontmatter(content)
	if !has {
		return ""
	}
	prefix := key + ":"
	for _, ln := range fmLines {
		if strings.HasPrefix(ln, prefix) {
			return strings.Trim(strings.TrimSpace(ln[len(prefix):]), `"'`)
		}
	}
	return ""
}

// vaultNoteKeyValue reads a managed identity value from either Obsidian
// frontmatter or the contiguous Logseq property block at the beginning of a note.
// Logseq spells the managed underscore-separated keys with hyphens.
func vaultNoteKeyValue(content, key string) string {
	content = strings.TrimPrefix(content, utf8BOM)
	if value := frontmatterKeyValue(content, key); value != "" {
		return value
	}

	logseqKey := strings.ReplaceAll(key, "_", "-")
	for _, line := range strings.Split(content, "\n") {
		propertyKey, ok := logseqProp(line)
		if !ok {
			break
		}
		if propertyKey == logseqKey {
			return strings.Trim(strings.TrimSpace(line[len(propertyKey)+len("::"):]), `"'`)
		}
	}
	return ""
}

// keyFromZoteroSelect extracts the item key from a zotero://select/.../items/<KEY>
// link (ignoring any trailing query/fragment), or "" when absent.
func keyFromZoteroSelect(link string) string {
	const marker = "/items/"
	i := strings.LastIndex(link, marker)
	if i < 0 {
		return ""
	}
	key := link[i+len(marker):]
	if j := strings.IndexAny(key, "?#/\"' "); j >= 0 {
		key = key[:j]
	}
	return key
}

// resolveNoteFilename picks the target filename for an item: this library's
// existing managed note for its key when present, otherwise the citation-key
// filename, disambiguated when that name is taken by a different item, another
// library's note, or a foreign file. It returns a refusal instead when the only
// note for the key records no library in a vault shared with another library.
func resolveNoteFilename(meta vaultMeta, outDir string, idx vaultIndex, claimed map[string]bool) (string, string) {
	if fn, ok := idx.byKey[meta.Key]; ok {
		claimed[vaultNameKey(fn)] = true
		return fn, ""
	}
	if fn, ok := idx.unscoped[meta.Key]; ok {
		return fn, idx.unscopedWhy[meta.Key]
	}
	fn := vaultFilename(meta)
	if !filenameTaken(fn, meta.Key, outDir, idx, claimed) {
		claimed[vaultNameKey(fn)] = true
		return fn, ""
	}
	// Another library can hold the same citekey and key, so "<citekey>--<KEY>"
	// can be taken as well; a counter then keeps the name unique.
	base := sanitizeVaultFilename(strings.TrimSuffix(fn, ".md") + "--" + meta.Key)
	fn = base + ".md"
	for n := 2; filenameTaken(fn, meta.Key, outDir, idx, claimed); n++ {
		fn = base + "-" + strconv.Itoa(n) + ".md"
	}
	claimed[vaultNameKey(fn)] = true
	return fn, ""
}

// vaultNameKey folds a note filename the way a case-insensitive,
// normalization-insensitive filesystem (macOS, Windows) compares names.
func vaultNameKey(fn string) string {
	return cases.Fold().String(norm.NFC.String(fn))
}

func filenameTaken(fn, key, outDir string, idx vaultIndex, claimed map[string]bool) bool {
	name := vaultNameKey(fn)
	if claimed[name] {
		return true
	}
	if owner, ok := idx.byFile[name]; ok {
		return owner != key
	}
	if _, err := os.Stat(filepath.Join(outDir, fn)); err == nil {
		return true // an unmanaged file or another library's note holds this name
	}
	return false
}

// vaultLibraryIDFor returns the API library segment for identity frontmatter
// ("groups/<id>" or "users/<id>") of group gid, or of the personal library for
// "", resolved locally with no network call. Empty when the personal user ID
// has not been cached yet.
func vaultLibraryIDFor(gid string, flags *rootFlags) string {
	if gid != "" {
		return "groups/" + gid
	}
	if flags != nil {
		if cfg, err := config.Load(flags.configPath); err == nil && cfg.UserID != "" {
			return "users/" + cfg.UserID
		}
	}
	return ""
}

// --- managed/user content blocks ---

func managedTitleBlock(meta vaultMeta) string {
	title := sanitizeManagedFenceMarkers(singleLine(meta.Title))
	if title == "" {
		title = sanitizeManagedFenceMarkers(meta.CiteKey)
	}
	return vaultTitleBegin + "\n# " + title + "\n" + vaultTitleEnd
}

func managedAbstractBlock(meta vaultMeta) string {
	// Strip managed fence marker substrings from Zotero-derived text before
	// embedding it inside a replaceable managed region.
	abstract := sanitizeManagedFenceMarkers(meta.Abstract)
	if abstract == "" {
		abstract = "(no abstract)"
	}
	var b strings.Builder
	b.WriteString(vaultAbstractBegin)
	b.WriteString("\n> [!abstract]\n")
	for _, ln := range strings.Split(normalizeNewlines(abstract), "\n") {
		b.WriteString("> " + ln + "\n")
	}
	b.WriteString(vaultAbstractEnd)
	return b.String()
}

// sanitizeManagedFenceMarkers neutralizes all managed-region markers before
// rendering Zotero-controlled strings into vault notes.
func sanitizeManagedFenceMarkers(s string) string {
	replacer := strings.NewReplacer(
		vaultTitleBegin, "[zotio title marker removed]",
		vaultTitleEnd, "[zotio title marker removed]",
		vaultAbstractBegin, "[zotio abstract marker removed]",
		vaultAbstractEnd, "[zotio abstract marker removed]",
		vaultAnnBegin, "[zotio annotations marker removed]",
		vaultAnnEnd, "[zotio annotations marker removed]",
		vaultNotesBegin, "[zotio notes marker removed]",
		vaultNotesEnd, "[zotio notes marker removed]",
		vaultStatePrefix, "[zotio state marker removed] ",
	)
	return replacer.Replace(s)
}

func emptyNotesRegion() string {
	return vaultNotesBegin + "\n\n" + vaultNotesEnd
}

// replaceFencedIfPresent swaps the content between begin..end markers for
// replacement, returning whether the fence was found. Unlike replaceManagedBlock
// it never injects a missing fence — legacy notes that predate a managed fence
// are left untouched rather than retrofitted.
func replaceFencedIfPresent(body, begin, end, replacement string) (string, bool) {
	start := strings.Index(body, begin)
	if start < 0 {
		return body, false
	}
	rel := strings.Index(body[start:], end)
	if rel < 0 {
		return body, false
	}
	endAbs := start + rel + len(end)
	return body[:start] + replacement + body[endAbs:], true
}

func wholeLineCount(s, marker string) int {
	n := 0
	for _, ln := range strings.Split(s, "\n") {
		if strings.TrimSpace(ln) == marker {
			n++
		}
	}
	return n
}

// ensureNotesRegion guarantees a single, well-formed user notes region. A
// well-formed existing region is left exactly as the user wrote it. A legacy
// note is migrated only when it has exactly one unambiguous "## Notes" heading;
// anything ambiguous (duplicate/partial markers, zero or multiple headings) is
// left untouched and reported via the boolean (needs_notes_boundary).
func ensureNotesRegion(body string) (string, bool) {
	begin := wholeLineCount(body, vaultNotesBegin)
	end := wholeLineCount(body, vaultNotesEnd)
	if begin == 1 && end == 1 {
		if strings.Index(body, vaultNotesBegin) < strings.Index(body, vaultNotesEnd) {
			return body, false
		}
		return body, true
	}
	if begin != 0 || end != 0 {
		return body, true
	}
	lines := strings.Split(body, "\n")
	notesAt, count := -1, 0
	for i, ln := range lines {
		if strings.TrimSpace(ln) == "## Notes" {
			count++
			notesAt = i
		}
	}
	if count != 1 {
		return body, true
	}
	head := lines[:notesAt+1]
	inner := strings.Trim(strings.Join(lines[notesAt+1:], "\n"), "\n")
	region := []string{vaultNotesBegin}
	if inner != "" {
		region = append(region, inner)
	}
	region = append(region, vaultNotesEnd)
	return strings.Join(append(head, region...), "\n") + "\n", false
}

// --- metadata extraction ---

func vaultItemMeta(raw json.RawMessage) vaultMeta {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return vaultMeta{}
	}
	data, ok := obj["data"].(map[string]any)
	if !ok {
		data = obj
	}
	key := zoteroString(obj, "key")
	if key == "" {
		key = zoteroString(data, "key")
	}
	extra, _ := stringValue(data["extra"])
	// Route citekey resolution through the one shared parser. Reading only the
	// spaced Extra spelling here lost the key for every Zotero-pinned library,
	// and a note filename is derived from the citekey (vaultFilename), so the
	// loss was not a blank field: notes fell back to the raw item key, which
	// renames every note and collides items that share a fallback.
	citekey := resolveCiteKey(jsonStringFieldFromMap(obj, "citationKey"), extra)
	title, _ := stringValue(data["title"])
	doi, _ := stringValue(data["DOI"])
	url, _ := stringValue(data["url"])
	abstract, _ := stringValue(data["abstractNote"])
	itemType, _ := stringValue(data["itemType"])
	date, _ := stringValue(data["date"])

	return vaultMeta{
		Key:         key,
		CiteKey:     citekey,
		Title:       title,
		Authors:     noteAuthors(data["creators"]),
		Year:        yearFromDate(date),
		ItemType:    itemType,
		DOI:         doi,
		URL:         url,
		Abstract:    strings.TrimSpace(abstract),
		Collections: stringSliceFromAny(data["collections"]),
		Tags:        vaultTagNames(data["tags"]),
		Venue:       vaultVenue(data),
	}
}

func stringSliceFromAny(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		if s, ok := e.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// vaultTagNames returns the distinct tag names of an item's tags array (manual
// and automatic alike), sorted so the rendered key is stable across syncs.
func vaultTagNames(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	seen := make(map[string]bool, len(arr))
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		var name string
		switch t := e.(type) {
		case map[string]any:
			name, _ = stringValue(t["tag"])
		case string:
			name = t
		}
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// vaultVenue is the container title: publicationTitle, else bookTitle, else
// proceedingsTitle. Publisher-like fields are not a venue.
func vaultVenue(data map[string]any) string {
	for _, k := range []string{"publicationTitle", "bookTitle", "proceedingsTitle"} {
		if v, _ := stringValue(data[k]); strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// vaultRelations holds the dc:relation edges of one run's library. local maps
// an item key to related item keys of the same library, in both directions.
// external maps an item key to the verbatim URIs of related items in other
// libraries; it holds the outgoing edge only, because the other library's item
// has no note in this run and its key means nothing here.
type vaultRelations struct {
	local    map[string]map[string]bool
	external map[string]map[string]bool
}

// loadVaultRelations indexes every dc:relation edge in the local mirror in one
// pass: an edge A -> B relates B to A as well when B is in A's library. A
// target in another library is never read as a local key, even when an item
// here has the same key. It reuses the relation URI parsing of `items related`
// but not its per-item query, which would rescan the mirror once per note.
//
// library is the library of the mirrored data (users/<id> or groups/<id>), or
// "" when nothing proves it; each row's own library member then decides, and a
// row without one is the personal library with an unknown ID (users/0), which
// every personal URI matches. keyOwner, the user ID bound to the API key, is
// used only against that wildcard and only in one direction: a users/<id>
// target with another ID is foreign. It never makes a target local, and it
// never selects, binds, or skips a note, because the key names the Web write
// account, not the library the mirror holds.
func loadVaultRelations(ctx context.Context, db *store.Store, library, keyOwner string) (vaultRelations, error) {
	rel := vaultRelations{local: map[string]map[string]bool{}, external: map[string]map[string]bool{}}
	rows, err := db.QueryContext(ctx, `
SELECT
	r.id AS source_key,
	COALESCE(CAST(rel.value AS TEXT), '') AS relation_value,
	COALESCE(rel.type, '') AS relation_type,
	json_object('library', json_extract(r.data, '$.library')) AS source_library
FROM resources r, json_each(r.data, '$.data.relations') AS rel
WHERE r.resource_type='items' AND rel.key='dc:relation'
ORDER BY r.id`)
	if err != nil {
		return rel, fmt.Errorf("querying item relations: %w", err)
	}
	defer rows.Close()

	link := func(edges map[string]map[string]bool, from, to string) {
		if edges[from] == nil {
			edges[from] = make(map[string]bool)
		}
		edges[from][to] = true
	}
	for rows.Next() {
		var sourceKey, value, valueType, sourceLibrary string
		if err := rows.Scan(&sourceKey, &value, &valueType, &sourceLibrary); err != nil {
			return rel, fmt.Errorf("reading item relations: %w", err)
		}
		rowLibrary := library
		if rowLibrary == "" {
			rowLibrary = itemRelationLibrary(json.RawMessage(sourceLibrary), "")
		}
		for _, uri := range relationURIsFromSQL(value, valueType) {
			ref, ok := parseZoteroItemURI(uri)
			if !ok {
				continue
			}
			if !vaultRelationLocal(ref, rowLibrary, keyOwner) {
				link(rel.external, sourceKey, strings.TrimSpace(uri))
				continue
			}
			if ref.Key == sourceKey {
				continue
			}
			link(rel.local, sourceKey, ref.Key)
			link(rel.local, ref.Key, sourceKey)
		}
	}
	if err := rows.Err(); err != nil {
		return rel, fmt.Errorf("reading item relations: %w", err)
	}
	return rel, nil
}

// vaultRelationLocal reports whether a relation target is an item of library.
// Under the unknown-personal wildcard users/0, a known keyOwner rules out a
// target that names another personal ID; it cannot rule one in.
func vaultRelationLocal(ref zoteroItemRef, library, keyOwner string) bool {
	if !ref.In(library) {
		return false
	}
	if library != "users/0" || keyOwner == "" || ref.Library == "users/0" || strings.HasPrefix(ref.Library, "users/local/") {
		return true
	}
	return !strings.HasPrefix(ref.Library, "users/") || ref.Library == keyOwner
}

// vaultRelatedLinks renders the related items of one note: a wikilink to the
// neighbour's note when it is part of this run, a zotero://select link into
// this library otherwise, and the verbatim relation URI for an item of another
// library. A note name that cannot be written inside [[...]] also falls back to
// the select link. The result is sorted; keys are already unique.
func vaultRelatedLinks(library, self string, keys, external map[string]bool, noteByKey map[string]string) []string {
	links := make([]string, 0, len(keys)+len(external))
	for key := range keys {
		if key == "" || key == self {
			continue
		}
		if fn, ok := noteByKey[key]; ok {
			if name := strings.TrimSuffix(fn, ".md"); !strings.ContainsAny(name, "[]|#^") {
				links = append(links, "[["+name+"]]")
				continue
			}
		}
		links = append(links, zoteroSelectLinkIn(library, key))
	}
	for uri := range external {
		links = append(links, uri)
	}
	sort.Strings(links)
	return links
}

// isRegularLiteratureItem excludes attachments, annotations, and standalone
// notes, which do not get their own literature note.
func isRegularLiteratureItem(itemType string) bool {
	switch itemType {
	case "attachment", "annotation", "note", "":
		return false
	default:
		return true
	}
}

// annotationSummariesSorted converts stored annotation payloads into summaries
// sorted by page then date added. The caller batch-loads annotation rows and
// passes the rows for each item here.
func annotationSummariesSorted(rows []json.RawMessage) []annotationSummary {
	items := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		var o map[string]any
		if json.Unmarshal(r, &o) == nil {
			items = append(items, o)
		}
	}
	anns := annotationSummariesFromItems(items)
	sort.SliceStable(anns, func(i, j int) bool {
		pi, pj := annotationPageNum(anns[i].Page), annotationPageNum(anns[j].Page)
		if pi != pj {
			return pi < pj
		}
		return anns[i].DateAdded < anns[j].DateAdded
	})
	return anns
}

func annotationPageNum(page string) int {
	page = strings.TrimSpace(page)
	if page == "" {
		return 1 << 30 // sort unpaged annotations last
	}
	n, err := strconv.Atoi(page)
	if err != nil {
		return 1 << 30
	}
	return n
}

// --- zotero:// backlinks ---

func zoteroLibrarySegmentFor(gid string) string {
	if gid != "" {
		return "groups/" + gid
	}
	return "library"
}

// zoteroOpenPDFLink is the zotero://open-pdf link of an annotation in library.
// Deep-link components are rendered into Markdown, so keys are escaped.
func zoteroOpenPDFLink(library, parentKey, annKey string) string {
	gid, isGroup := strings.CutPrefix(library, "groups/")
	if !isGroup {
		gid = ""
	}
	return "zotero://open-pdf/" + zoteroLibrarySegmentFor(gid) + "/items/" + url.PathEscape(parentKey) + "?annotation=" + url.QueryEscape(annKey)
}

// --- annotation block (format-agnostic) ---

// renderAnnotationBlockIn renders anns with links into library, which names a
// group as "groups/<id>"; any other value is the personal library.
func renderAnnotationBlockIn(library string, anns []annotationSummary) string {
	var b strings.Builder
	b.WriteString(vaultAnnBegin)
	b.WriteByte('\n')
	if len(anns) == 0 {
		b.WriteString("_No annotations._\n")
	} else {
		for _, a := range anns {
			b.WriteString(renderAnnotationLine(library, a))
		}
	}
	b.WriteString(vaultAnnEnd)
	return b.String()
}

func renderAnnotationLine(library string, a annotationSummary) string {
	// Annotation content is Zotero-derived text rendered inside a managed region;
	// neutralize markers. Flatten first: joining lines can complete a marker.
	flatten := func(s string) string {
		return strings.TrimSpace(sanitizeManagedFenceMarkers(singleLine(s)))
	}
	text := flatten(a.Text)
	comment := flatten(a.Comment)
	main := text
	if main == "" {
		main = comment
		comment = ""
	}
	if main == "" {
		main = "(annotation)"
	}

	var b strings.Builder
	b.WriteString("- ")
	b.WriteString(main)
	if a.ParentItem != "" && a.Key != "" {
		label := "link"
		if a.Page != "" {
			label = "p. " + a.Page
		}
		b.WriteString(" ([" + label + "](" + zoteroOpenPDFLink(library, a.ParentItem, a.Key) + "))")
	}
	b.WriteByte('\n')
	if comment != "" {
		b.WriteString("  - Note: " + comment + "\n")
	}
	return b.String()
}

// --- managed frontmatter ---

func managedObsidianFrontmatter(meta vaultMeta) []fmEntry {
	// Quote every scalar Zotero metadata value rendered into YAML frontmatter.
	entries := []fmEntry{
		{"title", []string{"title: " + yamlStrictScalar(meta.Title)}},
		{"authors", obsidianAuthorsEntry(meta.Authors)},
		{"year", []string{"year: " + yamlScalar(meta.Year)}},
		{"itemType", []string{"itemType: " + yamlScalar(meta.ItemType)}},
		{"DOI", []string{"DOI: " + yamlScalar(meta.DOI)}},
		{"url", []string{"url: " + yamlScalar(meta.URL)}},
		{"citekey", []string{"citekey: " + yamlScalar(meta.CiteKey)}},
		{"zotero_key", []string{"zotero_key: " + yamlScalar(meta.Key)}},
		{"zotero", []string{"zotero: " + yamlScalar(zoteroSelectLinkIn(meta.Library, meta.Key))}},
		{"collections", obsidianListEntry("collections", meta.Collections)},
		{"collection_names", obsidianStrictListEntry("collection_names", meta.CollectionNames)},
		{"zotero_tags", obsidianStrictListEntry("zotero_tags", meta.Tags)},
		{"venue", obsidianVenueLines(meta.Venue)},
		{"related", obsidianListEntry("related", meta.Related)},
	}
	// zotero_key is the stable identity for re-sync lookup; zotero_library scopes
	// it and is the write target. Library is omitted when the personal user ID has
	// not been cached yet.
	if meta.Library != "" {
		entries = append(entries, fmEntry{"zotero_library", []string{"zotero_library: " + yamlScalar(meta.Library)}})
	}
	return sanitizeEntries(entries)
}

// sanitizeEntries neutralizes managed markers in rendered Zotero metadata: push
// searches the whole note for them, properties included.
func sanitizeEntries(entries []fmEntry) []fmEntry {
	for _, e := range entries {
		for i, ln := range e.lines {
			e.lines[i] = sanitizeManagedFenceMarkers(ln)
		}
	}
	return entries
}

func managedLogseqProps(meta vaultMeta) []fmEntry {
	// Logseq properties are line-oriented, so collapse Zotero-derived values
	// before rendering.
	props := []fmEntry{
		{"title", []string{"title:: " + logseqPropScalar(meta.Title)}},
		{"authors", []string{"authors:: " + logseqPropScalar(strings.Join(wikilinkAuthors(meta.Authors), ", "))}},
		{"year", []string{"year:: " + logseqPropScalar(meta.Year)}},
		{"item-type", []string{"item-type:: " + logseqPropScalar(meta.ItemType)}},
		{"doi", []string{"doi:: " + logseqPropScalar(meta.DOI)}},
		{"url", []string{"url:: " + logseqPropScalar(meta.URL)}},
		{"citekey", []string{"citekey:: " + logseqPropScalar(meta.CiteKey)}},
		{"zotero-key", []string{"zotero-key:: " + logseqPropScalar(meta.Key)}},
		{"zotero", []string{"zotero:: " + logseqPropScalar(zoteroSelectLinkIn(meta.Library, meta.Key))}},
		{"collection-names", []string{"collection-names:: " + logseqPropScalar(strings.Join(meta.CollectionNames, ", "))}},
		{"zotero-tags", []string{"zotero-tags:: " + logseqPropScalar(strings.Join(meta.Tags, ", "))}},
		{"venue", logseqVenueLines(meta.Venue)},
		{"related", []string{"related:: " + logseqPropScalar(strings.Join(meta.Related, ", "))}},
	}
	if meta.Library != "" {
		props = append(props, fmEntry{"zotero-library", []string{"zotero-library:: " + logseqPropScalar(meta.Library)}})
	}
	return sanitizeEntries(props)
}

// vaultConfig returns the [vault] config section, or nil when unset.
func vaultConfig(flags *rootFlags) *config.VaultConfig {
	cfg, err := config.Load(flags.configPath)
	if err != nil {
		return nil
	}
	return cfg.Vault
}

// vaultResolveOut builds the output dir from [vault].root (+ notes_dir), with ~
// expansion. Empty when root is unset.
func vaultResolveOut(vc *config.VaultConfig) (string, error) {
	root, err := expandHome(strings.TrimSpace(vc.Root))
	if err != nil {
		return "", fmt.Errorf("resolving [vault].root: %w", err)
	}
	if root == "" {
		return "", nil
	}
	if nd := strings.TrimSpace(vc.NotesDir); nd != "" {
		return filepath.Join(root, nd), nil
	}
	return root, nil
}

// expandHome expands a leading "~" to the user's home directory. A "~" that
// cannot be expanded is an error, never the literal path: "~/notes" left as
// is would write the vault under a directory named "~" in the working
// directory.
func expandHome(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	home, err := cliutil.HomeDir()
	if err != nil {
		return "", fmt.Errorf("expanding %q: %w", p, err)
	}
	return filepath.Join(home, strings.TrimPrefix(p, "~")), nil
}

// loadCollectionNames maps collection key -> display name from the local store.
func loadCollectionNames(db *store.Store) map[string]string {
	rows, err := db.List("collections", -1)
	if err != nil {
		return nil
	}
	m := make(map[string]string, len(rows))
	for _, r := range rows {
		var o map[string]any
		if json.Unmarshal(r, &o) != nil {
			continue
		}
		key := zoteroString(o, "key")
		name := ""
		if data, ok := o["data"].(map[string]any); ok {
			name, _ = stringValue(data["name"])
		}
		if key != "" && name != "" {
			m[key] = name
		}
	}
	return m
}

// resolveCollectionNames maps collection keys to names, falling back to the key
// when the collection is not synced locally.
func resolveCollectionNames(keys []string, names map[string]string) []string {
	if len(keys) == 0 {
		return nil
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if n := names[k]; n != "" {
			out = append(out, n)
		} else {
			out = append(out, k)
		}
	}
	return out
}

func obsidianAuthorsEntry(authors []string) []string {
	if len(authors) == 0 {
		return []string{"authors: []"}
	}
	lines := []string{"authors:"}
	for _, a := range authors {
		lines = append(lines, "  - "+strconv.Quote("[["+a+"]]"))
	}
	return lines
}

func obsidianListEntry(key string, vals []string) []string {
	if len(vals) == 0 {
		return []string{key + ": []"}
	}
	lines := []string{key + ":"}
	for _, v := range vals {
		lines = append(lines, "  - "+yamlScalar(v))
	}
	return lines
}

// obsidianVenueLines is nil for an item with no venue: a managed entry with no
// lines is dropped from the note on merge (see fmEntry), so a venue removed in
// Zotero does not linger as a stale value.
func obsidianVenueLines(venue string) []string {
	if venue == "" {
		return nil
	}
	return []string{"venue: " + yamlStrictScalar(venue)}
}

func logseqVenueLines(venue string) []string {
	if venue == "" {
		return nil
	}
	return []string{"venue:: " + logseqPropScalar(venue)}
}

// obsidianStrictListEntry renders a YAML list of free-text strings that must
// round-trip as strings (see yamlStrictScalar).
func obsidianStrictListEntry(key string, vals []string) []string {
	if len(vals) == 0 {
		return []string{key + ": []"}
	}
	lines := []string{key + ":"}
	for _, v := range vals {
		lines = append(lines, "  - "+yamlStrictScalar(v))
	}
	return lines
}

// yamlScalar renders a YAML plain scalar, double-quoting when the value would
// otherwise be ambiguous (contains ':', quotes, brackets, leading/trailing
// space, control characters, a leading block indicator, etc.).
func yamlScalar(s string) string {
	if s == "" {
		return `""`
	}
	// A leading "- ", "? " or "," is a YAML indicator, as is a lone "-" or "?".
	if strings.ContainsAny(s, ":#\"'[]{}|>*&!%@`") || strings.HasPrefix(s, " ") || strings.HasSuffix(s, " ") ||
		strings.HasPrefix(s, "- ") || strings.HasPrefix(s, "? ") || strings.HasPrefix(s, ",") || s == "-" || s == "?" ||
		strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return strconv.Quote(s)
	}
	return s
}

// yamlStrictScalar is yamlScalar for free-text values a YAML parser would
// otherwise retype: a tag "2020" or "true" must stay a string in frontmatter,
// not become a number or boolean. Every YAML 1.1/1.2 numeric form starts with
// a sign, a digit, or '.', so a value starting with any of those is quoted
// (signed numbers, dates, hex/octal/binary, exponents, .inf/.nan), as are
// values with a YAML indicator or control bytes.
func yamlStrictScalar(s string) string {
	if q := yamlScalar(s); q != s {
		return q
	}
	switch strings.ToLower(s) {
	case "true", "false", "yes", "no", "on", "off", "y", "n", "null":
		return strconv.Quote(s)
	}
	if strings.ContainsRune("+-?,.~=0123456789", rune(s[0])) {
		return strconv.Quote(s)
	}
	return s
}

// logseqPropScalar keeps Logseq property values on one physical line so metadata
// cannot inject sibling properties.
func logseqPropScalar(s string) string {
	return strings.TrimSpace(singleLine(s))
}

// normalizeNewlines rewrites CRLF and a lone CR, both line breaks in Markdown,
// as LF, so that line-by-line rendering sees every line.
func normalizeNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// singleLine keeps library text inside the one output line it is rendered on.
func singleLine(s string) string {
	return strings.ReplaceAll(normalizeNewlines(s), "\n", " ")
}

// --- note rendering (new files) ---

func renderVaultNote(meta vaultMeta, annBlock, format string) string {
	if format == "logseq" {
		return renderLogseqNote(meta, annBlock)
	}
	return renderObsidianNote(meta, annBlock)
}

func renderObsidianNote(meta vaultMeta, annBlock string) string {
	var b strings.Builder
	b.WriteString("---\n")
	for _, e := range managedObsidianFrontmatter(meta) {
		for _, ln := range e.lines {
			b.WriteString(ln)
			b.WriteByte('\n')
		}
	}
	b.WriteString("---\n\n")
	b.WriteString(managedTitleBlock(meta))
	b.WriteString("\n\n")
	b.WriteString(managedAbstractBlock(meta))
	b.WriteString("\n\n## Annotations\n\n")
	b.WriteString(annBlock)
	b.WriteString("\n\n## Notes\n")
	b.WriteString(emptyNotesRegion())
	b.WriteString("\n")
	return b.String()
}

func renderLogseqNote(meta vaultMeta, annBlock string) string {
	var b strings.Builder
	for _, e := range managedLogseqProps(meta) {
		for _, ln := range e.lines {
			b.WriteString(ln)
			b.WriteByte('\n')
		}
	}
	b.WriteString("\n## Annotations\n")
	b.WriteString(annBlock)
	b.WriteString("\n\n## Notes\n")
	b.WriteString(emptyNotesRegion())
	b.WriteString("\n")
	return b.String()
}

// --- idempotent merge (existing files) ---

// mergeVaultNote merges with the byte order mark removed and LF line endings,
// then restores what the note had: the mark would hide the first property, and
// lines written with LF would mix into a CRLF note.
func mergeVaultNote(existing string, meta vaultMeta, annBlock, format string) (string, bool) {
	text, hasBOM := strings.CutPrefix(existing, utf8BOM)
	first, _, multiline := strings.Cut(text, "\n")
	crlf := multiline && strings.HasSuffix(first, "\r")
	if crlf {
		text = strings.ReplaceAll(text, "\r\n", "\n")
	}
	var merged string
	var boundary bool
	if format == "logseq" {
		merged, boundary = mergeLogseqNote(text, managedLogseqProps(meta), annBlock)
	} else {
		merged, boundary = mergeObsidianNote(text, meta, managedObsidianFrontmatter(meta), annBlock)
	}
	if crlf {
		merged = strings.ReplaceAll(merged, "\n", "\r\n")
	}
	if hasBOM {
		merged = utf8BOM + merged
	}
	return merged, boundary
}

func mergeObsidianNote(existing string, meta vaultMeta, managed []fmEntry, annBlock string) (string, bool) {
	fmLines, body, has := splitObsidianFrontmatter(existing)
	var entries []fmEntry
	if has {
		entries = parseFrontmatterEntries(fmLines)
	} else {
		body = existing
	}
	merged := mergeFrontmatterEntries(entries, managed)

	// Swap managed-content fences in place when present; legacy notes that
	// predate these fences are left untouched (no retrofit). Establish the user
	// notes region before the annotation swap so an append (foreign note with no
	// annotation fence) lands after the region, never inside it.
	body, _ = replaceFencedIfPresent(body, vaultTitleBegin, vaultTitleEnd, managedTitleBlock(meta))
	body, _ = replaceFencedIfPresent(body, vaultAbstractBegin, vaultAbstractEnd, managedAbstractBlock(meta))
	body, boundary := ensureNotesRegion(body)
	body = replaceManagedBlock(body, annBlock)

	var b strings.Builder
	b.WriteString("---\n")
	for _, e := range merged {
		for _, ln := range e.lines {
			b.WriteString(ln)
			b.WriteByte('\n')
		}
	}
	b.WriteString("---\n\n")
	b.WriteString(strings.TrimLeft(body, "\n"))
	return b.String(), boundary
}

func mergeLogseqNote(existing string, managed []fmEntry, annBlock string) (string, bool) {
	lines := strings.Split(existing, "\n")
	managedByKey := make(map[string]fmEntry, len(managed))
	order := make([]string, 0, len(managed))
	for _, m := range managed {
		managedByKey[m.key] = m
		order = append(order, m.key)
	}
	emitted := make(map[string]bool, len(managed))

	var out []string
	i := 0
	for i < len(lines) {
		key, ok := logseqProp(lines[i])
		if !ok {
			break
		}
		if m, isManaged := managedByKey[key]; isManaged {
			out = append(out, m.lines...)
			emitted[key] = true
		} else {
			out = append(out, lines[i])
		}
		i++
	}
	for _, k := range order {
		if !emitted[k] {
			out = append(out, managedByKey[k].lines...)
		}
	}
	body := strings.Join(lines[i:], "\n")
	body, boundary := ensureNotesRegion(body)
	body = replaceManagedBlock(body, annBlock)
	return strings.Join(out, "\n") + "\n" + body, boundary
}

// annotationBlockSpan locates the managed annotations block by its marker
// lines. found is false when the note has neither marker. ok is false unless
// the markers are absent or one well-ordered pair that encloses no notes marker:
// otherwise no byte range is safe to replace, or to append a second block beside.
func annotationBlockSpan(s string) (start, end int, found, ok bool) {
	begins, ends, offset := 0, 0, 0
	for _, ln := range strings.SplitAfter(s, "\n") {
		switch strings.TrimSpace(ln) {
		case vaultAnnBegin:
			begins++
			start = offset + strings.Index(ln, vaultAnnBegin)
		case vaultAnnEnd:
			ends++
			end = offset + strings.Index(ln, vaultAnnEnd) + len(vaultAnnEnd)
		}
		offset += len(ln)
	}
	if begins == 0 && ends == 0 {
		// A marker that shares its line with other text is damaged too: a
		// second block beside it would leave the old one stale.
		return 0, 0, false, !strings.Contains(s, vaultAnnBegin) && !strings.Contains(s, vaultAnnEnd)
	}
	if begins != 1 || ends != 1 || end < start ||
		wholeLineCount(s[start:end], vaultNotesBegin)+wholeLineCount(s[start:end], vaultNotesEnd) > 0 {
		return 0, 0, false, false
	}
	return start, end, true, true
}

// replaceManagedBlock swaps the fenced annotations block for annBlock, or
// appends a new one (with heading) when the note has none. A body with damaged
// markers is returned unchanged.
func replaceManagedBlock(body, annBlock string) string {
	start, end, found, ok := annotationBlockSpan(body)
	switch {
	case !ok:
		return body
	case found:
		return body[:start] + annBlock + body[end:]
	}
	trimmed := strings.TrimRight(body, "\n")
	if trimmed == "" {
		return "## Annotations\n\n" + annBlock + "\n"
	}
	return trimmed + "\n\n## Annotations\n\n" + annBlock + "\n"
}

func splitObsidianFrontmatter(s string) (fmLines []string, body string, has bool) {
	lines := strings.Split(s, "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], " \t\r") != "---" {
		return nil, s, false
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], " \t\r") == "---" {
			body = strings.Join(lines[i+1:], "\n")
			return lines[1:i], strings.TrimPrefix(body, "\n"), true
		}
	}
	return nil, s, false
}

func parseFrontmatterEntries(fmLines []string) []fmEntry {
	var entries []fmEntry
	for _, ln := range fmLines {
		if key, ok := yamlTopKey(ln); ok {
			entries = append(entries, fmEntry{key: key, lines: []string{ln}})
		} else if len(entries) > 0 {
			entries[len(entries)-1].lines = append(entries[len(entries)-1].lines, ln)
		} else {
			entries = append(entries, fmEntry{key: "", lines: []string{ln}})
		}
	}
	return entries
}

func mergeFrontmatterEntries(existing, managed []fmEntry) []fmEntry {
	managedByKey := make(map[string]fmEntry, len(managed))
	order := make([]string, 0, len(managed))
	for _, m := range managed {
		managedByKey[m.key] = m
		order = append(order, m.key)
	}
	emitted := make(map[string]bool, len(managed))

	var result []fmEntry
	for _, e := range existing {
		if m, ok := managedByKey[e.key]; ok && e.key != "" {
			m.lines = append(slices.Clip(m.lines), userLines(e.lines)...)
			result = append(result, m)
			emitted[e.key] = true
		} else {
			result = append(result, e)
		}
	}
	for _, k := range order {
		if !emitted[k] {
			result = append(result, managedByKey[k])
		}
	}
	return result
}

// userLines returns the lines of a replaced managed entry that are the user's:
// the comment and blank lines that trail its value, and unindented comments
// inside it.
func userLines(lines []string) []string {
	tail := len(lines)
	for tail > 1 {
		if t := strings.TrimSpace(lines[tail-1]); t != "" && t[0] != '#' {
			break
		}
		tail--
	}
	var kept []string
	for i := 1; i < len(lines); i++ {
		if i >= tail || strings.HasPrefix(lines[i], "#") {
			kept = append(kept, lines[i])
		}
	}
	return kept
}

// yamlTopKey returns the unquoted key of a top-level mapping line. It must see
// every key a user can add (spaces, non-ASCII letters, dots, quotes): a line it
// does not recognize belongs to the entry above, and is replaced with it when
// that entry is managed.
func yamlTopKey(line string) (string, bool) {
	if line == "" {
		return "", false
	}
	switch line[0] {
	case ' ', '\t', '\r', '#':
		return "", false
	case '-':
		// "- x" is a list item; "-x: y" is a key.
		if len(line) == 1 || strings.IndexByte(" \t\r", line[1]) >= 0 {
			return "", false
		}
	case '"', '\'':
		return yamlQuotedKey(line)
	}
	sep := -1
	for i := 0; i < len(line); i++ {
		if line[i] == ':' && (i+1 == len(line) || strings.IndexByte(" \t\r", line[i+1]) >= 0) {
			sep = i
			break
		}
	}
	// "key:value" is not YAML, but it still names the property the user meant.
	if sep < 0 {
		sep = strings.IndexByte(line, ':')
	}
	if sep <= 0 {
		return "", false
	}
	return strings.TrimRight(line[:sep], " \t"), true
}

// yamlQuotedKey reads a key that starts with a quote. Escapes are left as
// written: no managed key needs one.
func yamlQuotedKey(line string) (string, bool) {
	quote := line[0]
	for i := 1; i < len(line); i++ {
		switch {
		case quote == '"' && line[i] == '\\':
			i++
		case line[i] != quote:
		case quote == '\'' && i+1 < len(line) && line[i+1] == '\'':
			i++
		default:
			return line[1:i], strings.HasPrefix(strings.TrimLeft(line[i+1:], " \t"), ":")
		}
	}
	return "", false
}

// logseqProp returns the key of a "key:: value" property line. An editor that
// trims trailing spaces leaves an empty property as "key::". A key holds no
// whitespace, which keeps block text such as "- a:: b" out of the properties.
func logseqProp(line string) (string, bool) {
	key, value, ok := strings.Cut(line, "::")
	if !ok || key == "" || strings.ContainsFunc(key, unicode.IsSpace) {
		return "", false
	}
	if value != "" && strings.IndexByte(" \t\r", value[0]) < 0 {
		return "", false
	}
	return key, true
}

func vaultFilename(meta vaultMeta) string {
	base := meta.CiteKey
	if base == "" {
		base = meta.Key
	}
	return sanitizeVaultFilename(base) + ".md"
}

func sanitizeVaultFilename(s string) string {
	mapped := strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|', '\n', '\t', '\r':
			return '-'
		}
		if r < 0x20 {
			return '-'
		}
		return r
	}, s)
	mapped = truncateVaultFilename(strings.Trim(mapped, " .-"), 120)
	if mapped == "" {
		return "untitled"
	}
	return mapped
}

// truncateVaultFilename shortens a sanitized name to at most limit bytes on a
// UTF-8 rune boundary, not a byte boundary: cutting a multibyte rune would
// yield an invalid filename for non-ASCII citation keys. The cut end is trimmed
// like a sanitized name; a name cut to nothing becomes "untitled".
func truncateVaultFilename(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	i := limit
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	if s = strings.Trim(s[:i], " .-"); s == "" {
		return "untitled"
	}
	return s
}

func printVaultSyncReport(cmd *cobra.Command, results []vaultSyncResult, outDir, format string, flags *rootFlags) error {
	counts := map[string]int{}
	issues := 0
	for _, r := range results {
		counts[r.Status]++
		switch r.Status {
		case "created", "updated", "unchanged", "would_create", "would_update":
		default:
			issues++ // file_busy, failed
		}
	}

	// Recomputed from flags (not threaded in) so this stays the single call
	// site printing the report; it must agree with the preview the caller
	// already gated writes on.
	preview := !resolveMutationMode(flags).Apply

	if flags.asJSON {
		report := map[string]any{
			"out":     outDir,
			"format":  format,
			"dry_run": flags.dryRun,
			"preview": preview,
			"counts":  counts,
			"issues":  issues,
			"results": results,
		}
		data, err := json.Marshal(report)
		if err != nil {
			return err
		}
		if err := printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags); err != nil {
			return err
		}
	} else {

		out := cmd.OutOrStdout()
		verb := "Synced"
		if preview {
			verb = "Would sync"
		}
		fmt.Fprintf(out, "%s %d note(s) to %s [%s]: %s\n", verb, len(results), outDir, format, summarizeCounts(counts))
		for _, r := range results {
			if r.Status == "unchanged" && r.Note == "" {
				continue
			}
			line := fmt.Sprintf("  [%s] %s", r.Status, sanitizeForTerminal(r.File))
			if r.Note != "" {
				line += " — " + sanitizeErrorForTerminal(r.Note)
			}
			fmt.Fprintln(out, line)
		}
	}
	if issues > 0 {
		err := fmt.Errorf("vault sync: %d issue(s); results incomplete", issues)
		if counts["created"]+counts["updated"] > 0 {
			return markRendered(degradedErr(err))
		}
		return markRendered(err)
	}
	return nil
}
