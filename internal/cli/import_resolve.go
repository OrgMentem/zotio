// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"zotio/internal/cliutil"

	"github.com/spf13/cobra"
)

// Import resolve materializes the editable scan manifest without mutating Zotero.
func newImportResolveCmd(flags *rootFlags) *cobra.Command {
	var flagLimit int

	cmd := &cobra.Command{
		Use:   "resolve <dir-or-manifest>",
		Short: "Resolve PDFs into an editable import manifest",
		Long: "Scan a directory of PDFs (or re-read an existing manifest) and write the reviewable import manifest to stdout; redirect it to a file: `zotio import resolve ~/papers > manifest.json`. " +
			"For each new DOI it fetches metadata from CrossRef, then DataCite (network). " +
			"Re-running on a manifest re-checks its create entries against the synced library (a DOI the library already holds becomes a duplicate or attach entry, matched case-insensitively), " +
			"resolves metadata that is missing or no longer matches the entry's identifier, and keeps your other edits.",
		Example: "  zotio import resolve ~/papers > manifest.json\n" +
			"  zotio import resolve manifest.json > refreshed.json",
		Args: cobra.ExactArgs(1),
		// The capability registry declares synced_store for the directory
		// route, but central preflight cannot tell a directory from a
		// manifest path, and a manifest refresh needs no mirror. The
		// directory route enforces the precondition in
		// buildImportManifestFromDir with the same envelope and exit code.
		Annotations: map[string]string{"mcp:read-only": "true", preflightAnnotationKey: preflightAnnotationSkip},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateLimitFlag("--limit", flagLimit); err != nil {
				return err
			}
			if err := requireTabularOutput(flags, cmd.CommandPath()); err != nil {
				return err
			}
			m, resolveErr := resolveImportManifest(cmd, flags, args[0], flagLimit)
			// A manifest is a durable input to import apply. If cancellation
			// leaves any source unresolved, emit no artifact rather than a
			// manifest whose missing entries look intentional.
			if ctxErr := cmd.Context().Err(); ctxErr != nil {
				return errors.Join(resolveErr, ctxErr)
			}
			if m.SchemaVersion == 0 {
				return resolveErr
			}
			if m.Truncated {
				fmt.Fprintln(cmd.ErrOrStderr(), "note: the --limit of the directory scan was reached; more PDFs exist in the directory and are not in this manifest")
			}
			writeErr := writeImportManifest(cmd.OutOrStdout(), m)
			return errors.Join(resolveErr, writeErr)
		},
	}
	cmd.Flags().IntVar(&flagLimit, "limit", 0, "Scan at most N PDFs when resolving a directory (0 = no limit)")
	return cmd
}

// Dispatch between fresh directory scans and editable manifest refreshes.
func resolveImportManifest(cmd *cobra.Command, flags *rootFlags, arg string, limit int) (importManifest, error) {
	if info, err := os.Stat(arg); err == nil && info.IsDir() {
		return buildImportManifestFromDir(cmd, flags, arg, limit)
	}

	m, err := readImportManifest(arg, cmd.InOrStdin())
	if err != nil {
		return importManifest{}, err
	}
	// A refresh keeps the matched keys and decisions and adds matches read
	// from the local mirror, so both must be the bound library's.
	library, identityWarning, err := flags.readLibraryIdentityOrMirror(cmd.Context())
	if err != nil {
		return importManifest{}, err
	}
	warnings := []string{identityWarning}
	relative := manifestLibraryRelative(m)
	// The library to stamp: the one this refresh read when nothing kept is
	// library-relative. Kept library-relative content keeps its binding
	// (none, for an unbound manifest): a refresh does not relabel it.
	stamp := library
	switch {
	case relative && m.Library == "":
		stamp = ""
		warnings = append(warnings, importManifestUnboundWarning)
	case relative:
		current, err := explicitLibraryIdentityFor(flags.configPath, flags.group)
		if err != nil {
			return importManifest{}, err
		}
		if err := checkImportManifestLibrary(m, current, "the duplicate decisions (checked against the library this command reads)"); err != nil {
			return importManifest{}, err
		}
		switch {
		case library == "":
			// New matches cannot be confirmed as the bound library's: drop
			// the binding so no later check trusts it.
			stamp = ""
			warnings = append(warnings, fmt.Sprintf("the library this refresh reads cannot be identified, so matches it adds cannot be confirmed as library %s's; the manifest is written without a library binding (%s)", m.Library, libraryIdentityUnknownHint))
		case library != m.Library:
			return importManifest{}, usageErr(fmt.Errorf("the manifest was resolved against library %s, but this refresh reads library %s from the local mirror and would add its matches; run import resolve on the PDFs again against one library", m.Library, library))
		default:
			stamp = m.Library
		}
	}
	emitLibraryWarnings(cmd, flags, warnings...)
	refreshed, err := refreshImportManifestCreates(cmd, flags, m)
	if refreshed.SchemaVersion != 0 {
		refreshed.Library = stamp
	}
	return refreshed, err
}

// emitLibraryWarnings writes non-empty library warnings to stderr unless
// --quiet: the manifest on stdout stays one JSON document, and redirecting it
// to a file does not hide them.
func emitLibraryWarnings(cmd *cobra.Command, flags *rootFlags, warnings ...string) {
	if flags != nil && flags.quiet {
		return
	}
	for _, warning := range warnings {
		if warning != "" {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", sanitizeForTerminal(warning))
		}
	}
}

// Reuse import scan classification while keeping absolute attachment paths in the manifest.
func buildImportManifestFromDir(cmd *cobra.Command, flags *rootFlags, dir string, limit int) (importManifest, error) {
	// An absent or never-synced mirror reads as an empty library, so every
	// DOI-bearing PDF would classify as a create and import apply would mint
	// duplicates of items the library already holds.
	synced, detail, err := checkSyncedStorePrecondition(cmd.Context(), flags, cmd, capabilityEntry{})
	if err != nil {
		return importManifest{}, err
	}
	if !synced {
		return importManifest{}, emitPreconditionUnmetWithRemediation(cmd.OutOrStdout(), flags, "import resolve", preconditionSyncedStore, detail,
			librarySyncRemediation(flags, commandPreconditionRemediation(cmd.Context(), flags, cmd, preconditionSyncedStore), "zotio sync --resources items"))
	}
	db, err := openStoreForRead(cmd.Context(), "zotio")
	if err != nil {
		return importManifest{}, fmt.Errorf("opening local store: %w", err)
	}
	if db == nil {
		return importManifest{}, preconditionErr(fmt.Errorf("local store disappeared after the synced_store check; run '%s' and retry", libraryScopedCommand(flags, "zotio sync")))
	}
	defer db.Close()
	ready, detail, err := importItemsMirrorReady(cmd.Context(), db)
	if err != nil {
		return importManifest{}, err
	}
	if !ready {
		return importManifest{}, emitPreconditionUnmetWithRemediation(cmd.OutOrStdout(), flags, "import resolve", preconditionSyncedStore, detail,
			librarySyncRemediation(flags, importItemsMirrorRemediation(), "zotio sync --resources items"))
	}
	idx, err := buildLibraryDOIIndex(cmd.Context(), db)
	if err != nil {
		return importManifest{}, fmt.Errorf("indexing library DOIs: %w", err)
	}
	// The matched keys and duplicate decisions come from this mirror's library.
	library, identityWarning, err := flags.targetLibraryIdentityWithMirror(localQueryStore{db})
	if err != nil {
		return importManifest{}, err
	}
	emitLibraryWarnings(cmd, flags, identityWarning)

	paths, truncated, err := listPDFsLimited(dir, limit)
	if err != nil {
		return importManifest{}, err
	}

	httpClient := &http.Client{Timeout: flags.timeout}
	m := importManifest{
		SchemaVersion: importManifestSchemaVersion,
		Library:       library,
		Dir:           dir,
		Entries:       make([]importManifestEntry, 0, len(paths)),
		Truncated:     truncated,
	}
	results, fanoutErrs := cliutil.FanoutRun(cmd.Context(), paths,
		func(path string) string { return path },
		func(ctx context.Context, path string) (importManifestEntryResolution, error) {
			return resolveImportManifestEntry(ctx, path, idx, httpClient)
		})
	for _, result := range results {
		m.Entries = append(m.Entries, result.Value.Entry)
		if result.Value.Err != nil {
			fanoutErrs = append(fanoutErrs, cliutil.FanoutError{
				Source: result.Source,
				Err:    result.Value.Err,
			})
		}
	}
	skipRepeatedCreates(m.Entries)
	return m, FanoutReportErrors(fanoutErrs)
}

// skipRepeatedCreates leaves one create per DOI: two files of one paper must
// not become two items. Only a resolved create counts, since apply ignores the
// others.
func skipRepeatedCreates(entries []importManifestEntry) {
	creates := map[string]int{}
	for i := range entries {
		entry := &entries[i]
		doi := strings.ToLower(normalizeDOI(entry.Identifier))
		if doi == "" || !importApplyCreates(*entry) {
			continue
		}
		first, dup := creates[doi]
		if !dup {
			creates[doi] = i
			continue
		}
		entry.Action = "skip"
		entry.Item = nil
		entry.Note = fmt.Sprintf("same DOI as entry %d, which creates the item", first+1)
		if entry.Path != "" {
			entry.Note += "; attach this file to it if it is a different document"
		}
	}
}

// importManifestEntryResolution keeps an unresolved entry beside its provider
// error. The manifest remains reviewable, while FanoutReportErrors also makes
// the partial failure visible to command callers.
type importManifestEntryResolution struct {
	Entry importManifestEntry
	Err   error
}

func resolveImportManifestEntry(ctx context.Context, path string, idx libraryDOIIndex, httpClient *http.Client) (importManifestEntryResolution, error) {
	// Resolve the title and item from one registry response below.
	res, classifyErr := classifyPDFWithErr(ctx, path, idx, nil)
	abs, err := filepath.Abs(path)
	if err != nil {
		return importManifestEntryResolution{}, fmt.Errorf("resolving absolute path for %q: %w", path, err)
	}
	if classifyErr != nil {
		// The file could not be read, so nothing is known about its content.
		// Claiming "no identifier found" would send it to the recognizer and
		// hide the failure; keep the entry reviewable, skip it on apply, and
		// report the read failure so the run exits non-zero. Re-running
		// resolve on the directory reads the file again.
		return importManifestEntryResolution{
			Entry: importManifestEntry{
				Path:           abs,
				Classification: "unreadable",
				Action:         manifestActionForStatus("unreadable"),
				Status:         "unresolved",
				Note:           fmt.Sprintf("could not read the PDF: %v; fix the file and re-run import resolve", classifyErr),
			},
			Err: fmt.Errorf("reading PDF %s: %w", abs, classifyErr),
		}, nil
	}
	entry := importManifestEntry{
		Path:           abs,
		Classification: res.Status,
		Action:         manifestActionForStatus(res.Status),
		MatchedKey:     res.ItemKey,
		Title:          res.Title,
		Status:         "resolved",
	}
	if res.DOI != "" {
		entry.IdentifierType = "doi"
		entry.Identifier = res.DOI
	}

	if res.sameFile {
		entry.Note = importStoredFileNote
	}

	var resolveErr error
	if entry.Action == "create" {
		// A "create" action means classifyPDF found a DOI: "new" is only
		// reached after the empty-DOI case returns "unidentified".
		if item, fetchErr := fetchDOIItemWithCache(ctx, httpClient, res.DOI, nil); fetchErr == nil {
			entry.Item = item
			entry.Title = importDOITitle(item, res.DOI)
		} else {
			entry.Status = "unresolved"
			entry.Note = fetchErr.Error()
			resolveErr = fetchErr
		}
	}
	if res.Status == "unidentified" {
		entry.Status = "unresolved"
		// Without this, an entry carried no identifier, no item and no
		// note, which reads as "the registry has no such record" rather
		// than "nothing was extracted from this file". Name the failure and
		// the next step: apply routes "recognize" entries to Zotero's own
		// PDF recognizer. See dev/field-report-2026-08-22-papio-round2.md.
		entry.Note = "no DOI or arXiv ID found in the filename or the PDF's content; " +
			"import apply hands this file to Zotero's PDF recognizer"
	}
	return importManifestEntryResolution{Entry: entry, Err: resolveErr}, nil
}

// Registry conversions use the DOI as a fallback, not a display title.
func importDOITitle(item map[string]any, doi string) string {
	title, _ := stringValue(item["title"])
	if strings.EqualFold(title, doi) {
		return ""
	}
	return title
}

const importStoredFileNote = "the library already stores this file"

type importManifestRefreshSource struct {
	Index      int
	Path       string
	Identifier string
}

type importManifestRefreshResolution struct {
	Index int
	Item  map[string]any
	Err   error
}

// refreshImportManifestCreates re-runs a manifest's create entries: each one
// is classified again against the synced library, since an edited identifier
// can name an item the library already holds, and an entry whose metadata is
// missing or no longer matches its identifier is resolved again.
func refreshImportManifestCreates(cmd *cobra.Command, flags *rootFlags, m importManifest) (importManifest, error) {
	idx, ok, err := importManifestRefreshIndex(cmd)
	if err != nil {
		return importManifest{}, err
	}
	if !ok {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: no synced local library, so create entries were not checked for duplicates; run '%s' and re-run import resolve before import apply\n", libraryScopedCommand(flags, "zotio sync"))
	}
	sources := make([]importManifestRefreshSource, 0, len(m.Entries))
	for i := range m.Entries {
		entry := &m.Entries[i]
		if entry.Action != "create" && entry.Action != "recognize" {
			continue
		}
		create := entry.Action == "create"
		doi := normalizeDOI(entry.Identifier)
		// The item that owns the DOI decides first: another item can store the
		// same bytes while this one still lacks them.
		if create && ok && doi != "" && (entry.IdentifierType == "" || entry.IdentifierType == "doi") {
			if li, found := idx.byDOI[strings.ToLower(doi)]; found {
				status := "attach_candidate"
				if li.hasPDF || entry.Path == "" { // nothing to attach without a file
					status = "duplicate"
				}
				entry.Classification = status
				entry.Action = manifestActionForStatus(status)
				entry.MatchedKey = li.key
				entry.Title = li.title
				entry.Item = nil
				entry.Status = "resolved"
				entry.Note = fmt.Sprintf("DOI %s is already in the library as item %s", doi, li.key)
				continue
			}
		}
		if entry.Path != "" {
			// An apply since then may have stored it. A file that cannot be
			// read fails there with its own reason.
			if same, err := idx.storedFile(entry.Path, ""); err == nil && same.key != "" {
				entry.Classification, entry.Action, entry.Status = "duplicate", manifestActionForStatus("duplicate"), "resolved"
				entry.MatchedKey, entry.Title, entry.Note = same.key, same.title, importStoredFileNote
				entry.Item = nil
				continue
			}
		}
		if !create || entry.Identifier == "" {
			continue
		}
		if entry.Status == "resolved" && entry.Item != nil && importManifestItemMatchesDOI(entry.Item, doi) {
			continue
		}
		// Metadata for another DOI must not stay applyable if this fetch
		// fails: apply creates any entry marked resolved with an item.
		entry.Status = "unresolved"
		sources = append(sources, importManifestRefreshSource{
			Index:      i,
			Path:       entry.Path,
			Identifier: doi,
		})
	}

	httpClient := &http.Client{Timeout: flags.timeout}
	results, fanoutErrs := cliutil.FanoutRun(cmd.Context(), sources,
		func(source importManifestRefreshSource) string { return cmp.Or(source.Path, source.Identifier) },
		func(ctx context.Context, source importManifestRefreshSource) (importManifestRefreshResolution, error) {
			item, err := fetchDOIItemWithCache(ctx, httpClient, source.Identifier, nil)
			return importManifestRefreshResolution{Index: source.Index, Item: item, Err: err}, nil
		})

	// Mutate the manifest only after every resolve completes. This keeps the
	// write step sequential and preserves the original entry order.
	for _, result := range results {
		entry := &m.Entries[result.Value.Index]
		if result.Value.Err != nil {
			entry.Note = result.Value.Err.Error()
			fanoutErrs = append(fanoutErrs, cliutil.FanoutError{
				Source: result.Source,
				Err:    result.Value.Err,
			})
			continue
		}
		// The title the manifest carried came from the old metadata unless
		// the user wrote their own; apply names the entry by it. A record
		// without a title falls back to the DOI, which is not a title.
		if oldTitle, _ := stringValue(entry.Item["title"]); entry.Title == "" || entry.Title == oldTitle {
			entry.Title = importDOITitle(result.Value.Item, normalizeDOI(entry.Identifier))
		}
		// Filing the reviewer chose belongs to the entry, not to the old
		// metadata, so it survives the replacement.
		for _, field := range []string{"collections", "tags"} {
			if value, set := entry.Item[field]; set {
				result.Value.Item[field] = value
			}
		}
		entry.Item = result.Value.Item
		// The manifest keeps the DOI itself: apply derives the attachment's
		// source URL from it, and a pasted resolver URL would be wrapped twice.
		entry.Identifier = normalizeDOI(entry.Identifier)
		entry.Status = "resolved"
		entry.Note = ""
	}
	skipRepeatedCreates(m.Entries)
	return m, FanoutReportErrors(fanoutErrs)
}

// importManifestRefreshIndex indexes the synced library's DOIs for a manifest
// refresh. A refresh needs no mirror to fetch metadata, so a missing or
// never-synced mirror reports ok=false instead of failing the run.
func importManifestRefreshIndex(cmd *cobra.Command) (libraryDOIIndex, bool, error) {
	db, err := openStoreForRead(cmd.Context(), "zotio")
	if err != nil {
		return libraryDOIIndex{}, false, fmt.Errorf("opening local store: %w", err)
	}
	if db == nil {
		return libraryDOIIndex{}, false, nil
	}
	defer db.Close()
	ready, _, err := importItemsMirrorReady(cmd.Context(), db)
	if err != nil || !ready {
		return libraryDOIIndex{}, false, err
	}
	idx, err := buildLibraryDOIIndex(cmd.Context(), db)
	if err != nil {
		return libraryDOIIndex{}, false, fmt.Errorf("indexing library DOIs: %w", err)
	}
	return idx, true, nil
}

// importManifestItemMatchesDOI reports whether resolved metadata still belongs
// to the entry's identifier. An item without a DOI was written by hand and is
// kept as is.
func importManifestItemMatchesDOI(item map[string]any, doi string) bool {
	itemDOI, _ := stringValue(item["DOI"])
	itemDOI = normalizeDOI(itemDOI)
	return itemDOI == "" || strings.EqualFold(itemDOI, doi)
}
