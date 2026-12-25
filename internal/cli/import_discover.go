// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"zotio/internal/store"

	"github.com/spf13/cobra"
)

const (
	importDiscoverDirectionBackward = "backward"
	importDiscoverDirectionForward  = "forward"
	importDiscoverDirectionBoth     = "both"
)

type importDiscoverSummary struct {
	// ItemsScanned counts distinct source items with no failed direction.
	ItemsScanned            int `json:"items_scanned"`
	ReferencesSeen          int `json:"references_seen"`
	UniqueCitedDOIs         int `json:"unique_cited_dois"`
	Candidates              int `json:"candidates"`
	Entries                 int `json:"entries"`
	SkippedAlreadyInLibrary int `json:"skipped_already_in_library"`
	SkippedTitleDuplicate   int `json:"skipped_title_duplicate"`
	// ItemsFailed counts distinct source keys with any failed direction.
	// Missing references make the candidate counts a lower bound.
	ItemsFailed int `json:"items_failed,omitempty"`
	// SourcesTruncated counts source items whose reference list hit a
	// provider cap, so some of their references are not in this report.
	SourcesTruncated int                      `json:"sources_truncated,omitempty"`
	Incomplete       bool                     `json:"incomplete,omitempty"`
	Sources          []referenceSourceSummary `json:"sources"`
}

// importDiscoverReport is the command result. Replaced says an existing
// manifest at Out was replaced (only possible with --overwrite); under
// --dry-run it says one would be, and nothing was written.
type importDiscoverReport struct {
	Scope string `json:"scope"`
	// libraryWarning says why the mirror's library differs from the
	// configured one; it goes to stderr, not into the report.
	libraryWarning string
	// LocalEvaluation is set when a saved-search scope was evaluated against
	// the mirror because Zotero did not run it (see scopeResult).
	LocalEvaluation string                `json:"local_evaluation,omitempty"`
	Out             string                `json:"output"`
	Replaced        bool                  `json:"replaced"`
	DryRun          bool                  `json:"dry_run,omitempty"`
	Summary         importDiscoverSummary `json:"summary"`
}

// Incomplete reports whether any source item failed: the manifest counts are
// then a lower bound, not the scope's coverage. Truncated sources are
// reported in the summary but do not drive this flag.
func (r importDiscoverReport) Incomplete() bool {
	return r.Summary.Incomplete
}

type referenceSourceItem struct {
	Key   string
	Title string
	DOI   string
}

type referenceSourceSummary struct {
	Key       string `json:"key"`
	DOI       string `json:"doi"`
	Direction string `json:"direction,omitempty"`
	Refs      int    `json:"refs"`
	Truncated bool   `json:"truncated"`
	Error     string `json:"error,omitempty"`
}

type referenceFetchOptions struct {
	IncludeCrossRef      bool
	CountUniquePerSource bool
	Cache                *providerJSONCache
}

type referenceFetchResult struct {
	Provider  string
	DOIs      []string
	Titles    map[string]string
	Truncated bool
}

type citedDOICandidate struct {
	DOI         string
	Count       int
	Title       string
	Providers   []string
	CitedByKeys []string
	Direction   string
}

type citedDOIAggregate struct {
	ReferencesSeen  int
	UniqueCitedDOIs int
	Candidates      []citedDOICandidate
	Sources         []referenceSourceSummary
}

func newImportDiscoverCmd(flags *rootFlags) *cobra.Command {
	var flagScope string
	var flagOut string
	var flagLimit int
	var flagMinCount int
	var flagDirection string
	var flagCollection string
	var flagOverwrite bool

	cmd := &cobra.Command{
		Use:         "discover",
		Short:       "Discover missing references and write a reviewable import manifest",
		Args:        cobra.NoArgs,
		Annotations: map[string]string{"mcp:read-only": "true", "mcp:writes-files": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(flagScope) == "" {
				return usageErr(fmt.Errorf("--scope is required"))
			}
			if strings.TrimSpace(flagOut) == "" {
				return usageErr(fmt.Errorf("--output is required"))
			}
			if err := validateLimitFlag("--limit", flagLimit); err != nil {
				return err
			}
			if flagMinCount < 1 {
				return usageErr(fmt.Errorf("--min-count must be >= 1"))
			}
			if c := strings.TrimSpace(flagCollection); c != "" {
				if err := validateKeyArg("to", c); err != nil {
					return err
				}
			}
			if err := requireTabularOutput(flags, cmd.CommandPath()); err != nil {
				return err
			}

			lockPath, canonicalTarget, err := outputWriterLockPath(flagOut)
			if err != nil {
				return fmt.Errorf("resolving manifest output: %w", err)
			}
			run := func() error {
				// The manifest is the operator's review surface: import apply
				// executes whatever create/skip choices it holds, so replacing an
				// existing one can silently discard reviewed edits. Refuse before
				// any provider request unless the operator opted in.
				exists, err := checkAtomicOutputTarget(canonicalTarget)
				if err != nil {
					return fmt.Errorf("writing manifest: %w", err)
				}
				if exists && !flagOverwrite {
					return preconditionErr(fmt.Errorf("manifest %s already exists and may hold review edits that import apply would act on; pass --overwrite to replace it, or choose another --output", flagOut))
				}
				manifest, report, err := buildImportDiscoverManifestWithDirection(
					cmd.Context(),
					flags,
					flagScope,
					flagOut,
					flagLimit,
					flagMinCount,
					flagDirection,
				)
				if err != nil {
					return err
				}
				emitLibraryWarnings(cmd, flags, report.libraryWarning)
				// The manifest is a durable apply input: publish it, and replace
				// a reviewed one, only while the command is still live.
				if err := cmd.Context().Err(); err != nil {
					return err
				}
				manifest.Collection = strings.TrimSpace(flagCollection)
				report.Replaced = exists
				report.DryRun = flags.dryRun
				if !flags.dryRun {
					if err := withAtomicOutputFile(canonicalTarget, 0o600, func(w io.Writer) error {
						return writeImportManifest(w, manifest)
					}); err != nil {
						return fmt.Errorf("writing manifest: %w", err)
					}
				}
				if flags.asJSON {
					if err := printCommandJSON(cmd.OutOrStdout(), report, flags); err != nil {
						return err
					}
				} else {
					switch {
					case flags.dryRun && exists:
						fmt.Fprintf(cmd.OutOrStdout(), "Dry run: would write %d manifest entries to %s, replacing the existing manifest and any review edits in it; nothing was written\n", report.Summary.Entries, flagOut)
					case flags.dryRun:
						fmt.Fprintf(cmd.OutOrStdout(), "Dry run: would write %d manifest entries to %s; nothing was written\n", report.Summary.Entries, flagOut)
					case exists:
						fmt.Fprintf(cmd.OutOrStdout(), "Wrote %d manifest entries to %s (replaced the existing manifest)\n", report.Summary.Entries, flagOut)
					default:
						fmt.Fprintf(cmd.OutOrStdout(), "Wrote %d manifest entries to %s\n", report.Summary.Entries, flagOut)
					}
					fmt.Fprintf(cmd.OutOrStdout(), "Summary: items scanned=%d; references seen=%d; unique cited DOIs=%d; candidates=%d; already in library=%d; title duplicates=%d; failed=%d; truncated=%d\n",
						report.Summary.ItemsScanned,
						report.Summary.ReferencesSeen,
						report.Summary.UniqueCitedDOIs,
						report.Summary.Candidates,
						report.Summary.SkippedAlreadyInLibrary,
						report.Summary.SkippedTitleDuplicate,
						report.Summary.ItemsFailed,
						report.Summary.SourcesTruncated,
					)
					if report.Summary.ItemsFailed > 0 {
						for _, source := range report.Summary.Sources {
							if source.Error == "" {
								continue
							}
							fmt.Fprintf(cmd.OutOrStdout(), "  %s (%s): %s\n", advisoryCell(source.Key), advisoryCell(source.DOI), advisoryCell(source.Error))
						}
					}
				}
				if report.Incomplete() {
					// The report above already lists every failed source, so the
					// central printer must not duplicate it as a second JSON
					// error document.
					return markRendered(degradedErr(fmt.Errorf("import discover: %d of %d source item(s) failed; the manifest is a lower bound, results incomplete",
						report.Summary.ItemsFailed, report.Summary.ItemsScanned+report.Summary.ItemsFailed)))
				}
				return nil
			}
			// --dry-run creates nothing, not even the <out>.lock sibling.
			if flags.dryRun {
				return run()
			}
			return withPathWriterLock(cmd, lockPath, "import discover", run)
		},
	}
	cmd.Flags().StringVar(&flagScope, "scope", scopeFlagDefaultUnset, scopeFlagUsageRequired)
	cmd.Flags().StringVarP(&flagOut, "output", "o", "", "Path to write the reviewable import manifest")
	cmd.Flags().IntVar(&flagLimit, "limit", 25, "Maximum manifest entries to emit (0 = no limit)")
	cmd.Flags().IntVar(&flagMinCount, "min-count", 2, "Minimum number of source items citing a DOI")
	cmd.Flags().StringVar(&flagDirection, "direction", importDiscoverDirectionBackward, "Citation chase direction: backward, forward, or both")
	cmd.Flags().StringVar(&flagCollection, "to", "", "Default destination collection key recorded in the manifest for created items")
	cmd.Flags().BoolVar(&flagOverwrite, "overwrite", false, "Replace an existing manifest at --output; review edits in it are lost")
	_ = cmd.MarkFlagRequired("scope")
	_ = cmd.MarkFlagRequired("output")
	return cmd
}

func importDiscoverDirections(direction string) ([]string, error) {
	switch strings.ToLower(strings.TrimSpace(direction)) {
	case "", importDiscoverDirectionBackward:
		return []string{importDiscoverDirectionBackward}, nil
	case importDiscoverDirectionForward:
		return []string{importDiscoverDirectionForward}, nil
	case importDiscoverDirectionBoth:
		return []string{importDiscoverDirectionBackward, importDiscoverDirectionForward}, nil
	default:
		return nil, fmt.Errorf("--direction must be backward, forward, or both")
	}
}

func importDiscoverCandidateDirection(values map[string]bool) string {
	if values[importDiscoverDirectionBackward] && values[importDiscoverDirectionForward] {
		return importDiscoverDirectionBoth
	}
	if values[importDiscoverDirectionForward] {
		return importDiscoverDirectionForward
	}
	return importDiscoverDirectionBackward
}

func buildImportDiscoverManifestWithDirection(ctx context.Context, flags *rootFlags, scopeExpr string, outPath string, limit int, minCount int, direction string) (importManifest, importDiscoverReport, error) {
	directions, err := importDiscoverDirections(direction)
	if err != nil {
		return importManifest{}, importDiscoverReport{}, usageErr(err)
	}
	spec, err := parseScopeSpec(scopeExpr)
	if err != nil {
		return importManifest{}, importDiscoverReport{}, usageErr(err)
	}
	rawDB, err := openStoreForRead(ctx, "zotio")
	if err != nil {
		return importManifest{}, importDiscoverReport{}, fmt.Errorf("opening local store: %w", err)
	}
	if rawDB == nil {
		return importManifest{}, importDiscoverReport{}, preconditionErr(fmt.Errorf("run '%s' first to enable citation discovery", libraryScopedCommand(flags, "zotio sync")))
	}
	defer rawDB.Close()

	db := localQueryStore{rawDB}
	resolved, err := resolveScopeLive(ctx, flags, db, spec)
	if err != nil {
		return importManifest{}, importDiscoverReport{}, fmt.Errorf("resolving scope: %w", err)
	}
	if resolved.Precondition != "" {
		return importManifest{}, importDiscoverReport{}, scopePreconditionErr(ctx, nil, flags, "import discover", resolved)
	}

	sourceItems, err := queryImportDiscoverItems(db, resolved)
	if err != nil {
		return importManifest{}, importDiscoverReport{}, fmt.Errorf("querying scope DOI items: %w", err)
	}
	libraryDOIs, err := buildLibraryDOIIndex(ctx, rawDB)
	if err != nil {
		return importManifest{}, importDiscoverReport{}, fmt.Errorf("indexing library DOIs: %w", err)
	}
	libraryTitles, err := queryLibraryTitleSet(db)
	if err != nil {
		return importManifest{}, importDiscoverReport{}, fmt.Errorf("indexing library titles: %w", err)
	}

	httpClient := &http.Client{Timeout: enrichTimeout(flags.timeout)}
	// --dry-run leaves no local state behind, so it bypasses the provider
	// cache the way the API client bypasses its response cache.
	providerCache := newProviderJSONCache(flags.noCache || flags.dryRun)
	agg, err := buildReferenceAggregateForDirections(ctx, httpClient, sourceItems, directions, referenceFetchOptions{IncludeCrossRef: true, CountUniquePerSource: true, Cache: providerCache})
	if err != nil {
		return importManifest{}, importDiscoverReport{}, err
	}
	// A canceled aggregate is a set of failed sources, not an answer: stop
	// before it becomes a manifest that looks like a complete review input.
	if err := ctx.Err(); err != nil {
		return importManifest{}, importDiscoverReport{}, err
	}

	// Duplicate decisions and cited-by keys come from this mirror's library.
	library, libraryWarning, err := flags.targetLibraryIdentityWithMirror(db)
	if err != nil {
		return importManifest{}, importDiscoverReport{}, err
	}
	manifest := importManifest{SchemaVersion: importManifestSchemaVersion, Library: library, Entries: make([]importManifestEntry, 0, max(limit, 0))}
	report := importDiscoverReport{
		Scope:           resolved.Expr,
		libraryWarning:  libraryWarning,
		LocalEvaluation: resolved.LocalEvaluation,
		Out:             outPath,
		Summary: importDiscoverSummary{
			ItemsScanned:    len(sourceItems),
			ReferencesSeen:  agg.ReferencesSeen,
			UniqueCitedDOIs: agg.UniqueCitedDOIs,
			Sources:         agg.Sources,
		},
	}

	// Within-manifest duplicates: distinct DOI candidates can resolve to one
	// work (multi-source citation chasing, preprint/publisher DOI pairs), and
	// without this two create entries would write two items for it. The same
	// seen-set backs import monitor; only resolved creates are marked, so a
	// skip keeps pointing at its more useful library reason.
	seen := newImportManifestDedup()
	for _, candidate := range agg.Candidates {
		if candidate.Count < minCount {
			continue
		}
		report.Summary.Candidates++
		if libraryDOIs.byDOI[candidate.DOI].key != "" {
			report.Summary.SkippedAlreadyInLibrary++
			continue
		}
		if limit > 0 && len(manifest.Entries) >= limit {
			continue // still counted: the summary shows what the limit left out
		}
		if err := ctx.Err(); err != nil {
			return importManifest{}, importDiscoverReport{}, err
		}

		discovery := &importDiscovery{
			Direction:   candidate.Direction,
			Provider:    strings.Join(candidate.Providers, "+"),
			CitedByKeys: append([]string(nil), candidate.CitedByKeys...),
			Count:       candidate.Count,
		}
		entry := importManifestEntry{
			Path:           "",
			Classification: "new",
			Action:         "create",
			IdentifierType: "doi",
			Identifier:     candidate.DOI,
			Title:          candidate.Title,
			Status:         "unresolved",
			Discovery:      discovery,
		}

		item, err := fetchDOIItemWithCache(ctx, httpClient, candidate.DOI, providerCache)
		if err != nil {
			// Cancellation is not provider absence: recording it as an
			// unresolved candidate would publish a partial manifest as success.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return importManifest{}, importDiscoverReport{}, ctxErr
			}
			entry.Note = err.Error()
			manifest.Entries = append(manifest.Entries, entry)
			continue
		}
		entry.Item = item
		entry.Status = "resolved"
		if title, _ := stringValue(item["title"]); strings.TrimSpace(title) != "" {
			entry.Title = strings.TrimSpace(title)
		}
		// Folded with normalizeExactTitle, the same folding the index uses;
		// queryLibraryTitleSet says why this path folds wider than the
		// duplicate detector.
		if libraryTitles[normalizeExactTitle(entry.Title)] {
			entry.Action = "skip"
			entry.Item = nil
			entry.Note = "title already exists in library"
			entry.LibraryMatch = "title"
			report.Summary.SkippedTitleDuplicate++
		} else if doi, title := normalizedGapDOI(candidate.DOI), normalizeExactTitle(entry.Title); seen.duplicate(doi, title) {
			entry.Action = "skip"
			entry.Item = nil
			entry.Note = "duplicate of another candidate in this manifest"
			report.Summary.SkippedTitleDuplicate++
		} else {
			seen.mark(doi, title)
		}
		manifest.Entries = append(manifest.Entries, entry)
	}
	report.Summary.Entries = len(manifest.Entries)
	failedKeys := make(map[string]struct{})
	truncated := 0
	for _, source := range agg.Sources {
		switch {
		case source.Error != "":
			failedKeys[source.Key] = struct{}{}
		case source.Truncated:
			truncated++
		}
	}
	failed := len(failedKeys)
	report.Summary.ItemsScanned = len(sourceItems) - failed
	report.Summary.ItemsFailed = failed
	report.Summary.SourcesTruncated = truncated
	// Truncation stays visible in the summary; only failed sources degrade
	// the command's exit.
	report.Summary.Incomplete = failed > 0
	return manifest, report, nil
}

func queryImportDiscoverItems(db localQueryStore, scope scopeResult) ([]referenceSourceItem, error) {
	query := `
SELECT
	id AS key,
	json_extract(data, '$.data.title') AS title,
	json_extract(data, '$.data.DOI') AS doi
FROM resources
WHERE resource_type = 'items'
	AND ` + store.ItemNotTrashedSQL("resources") + `
	AND COALESCE(parent_key, '') = ''
	AND item_type NOT IN ('attachment', 'note', 'annotation')
	AND NULLIF(TRIM(COALESCE(json_extract(data, '$.data.DOI'), '')), '') IS NOT NULL`
	args := make([]any, 0, len(scope.Keys))
	if !scope.All {
		if len(scope.Keys) == 0 {
			return []referenceSourceItem{}, nil
		}
		query += "\n\tAND id IN (" + sqlPlaceholders(len(scope.Keys)) + ")"
		for _, key := range scope.Keys {
			args = append(args, key)
		}
	}
	query += "\nORDER BY json_extract(data, '$.data.dateModified') DESC, id ASC"
	rows, err := db.QueryRaw(query, args...)
	if err != nil {
		return nil, err
	}
	items := make([]referenceSourceItem, 0, len(rows))
	for _, row := range rows {
		doi := normalizedGapDOI(sqlStringValue(row["doi"]))
		if doi == "" {
			continue
		}
		items = append(items, referenceSourceItem{Key: sqlStringValue(row["key"]), Title: sqlStringValue(row["title"]), DOI: doi})
	}
	return items, nil
}

// queryLibraryTitleSet indexes every library title under normalizeExactTitle,
// the wide folding: NFC, curly quotes, dash variants, whitespace runs and a
// trailing terminal stop. The index answers "do I already hold this work?" for
// a title that a provider exported, and that answer decides whether import
// apply WRITES a new item. A CrossRef or OpenAlex title differing from the held
// copy by a full stop or a curly apostrophe is the same work, so folding
// narrowly here imports a duplicate.
//
// This is NOT the folding items duplicates uses. That command groups exact
// titles with LOWER(TRIM(...)) in SQL, and the SQL is the single owner of that
// grouping. Do not "unify" the two by pushing this wide folding into the
// duplicate detector's Go half: a Go fold that the query cannot reproduce makes
// the detector's groups disagree with its own SQL.
func queryLibraryTitleSet(db localQueryStore) (map[string]bool, error) {
	rows, err := db.QueryRaw(`
SELECT json_extract(data, '$.data.title') AS title
FROM resources
WHERE resource_type = 'items'
	AND ` + store.ItemNotTrashedSQL("resources") + `
	AND COALESCE(TRIM(json_extract(data, '$.data.title')), '') != ''
	AND COALESCE(json_extract(data, '$.data.itemType'), '') NOT IN ('attachment', 'annotation', 'note')`)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(rows))
	for _, row := range rows {
		if title := normalizeExactTitle(sqlStringValue(row["title"])); title != "" {
			out[title] = true
		}
	}
	return out, nil
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "?"
	}
	return strings.Join(parts, ",")
}

func buildReferenceAggregate(ctx context.Context, httpClient *http.Client, items []referenceSourceItem, opts referenceFetchOptions) (citedDOIAggregate, error) {
	return buildReferenceAggregateForDirections(ctx, httpClient, items, []string{importDiscoverDirectionBackward}, opts)
}

func buildReferenceAggregateForDirections(ctx context.Context, httpClient *http.Client, items []referenceSourceItem, directions []string, opts referenceFetchOptions) (citedDOIAggregate, error) {
	if len(directions) == 0 {
		directions = []string{importDiscoverDirectionBackward}
	}
	counts := map[string]int{}
	titles := map[string]string{}
	providers := map[string]map[string]bool{}
	citedBy := map[string][]string{}
	candidateDirections := map[string]map[string]bool{}
	out := citedDOIAggregate{Sources: make([]referenceSourceSummary, 0, len(items)*len(directions))}

	firstFetch := true
	for _, direction := range directions {
		for _, item := range items {
			if !firstFetch {
				if err := sleepWithContext(ctx, 200*time.Millisecond); err != nil {
					return citedDOIAggregate{}, err
				}
			}
			firstFetch = false

			var refs referenceFetchResult
			var err error
			switch direction {
			case importDiscoverDirectionBackward:
				refs, err = fetchOutgoingReferences(ctx, httpClient, item.DOI, opts)
			case importDiscoverDirectionForward:
				refs, err = fetchIncomingReferences(ctx, httpClient, item.DOI, opts)
			default:
				return citedDOIAggregate{}, usageErr(fmt.Errorf("--direction must be backward, forward, or both"))
			}
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return citedDOIAggregate{}, ctxErr
				}
				// Degrade per source: a single oversized or failing provider
				// response must not abort the whole chase. The failure stays
				// visible in the source summary; the aggregate only fails when
				// no source could be fetched at all.
				out.Sources = append(out.Sources, referenceSourceSummary{Key: item.Key, DOI: item.DOI, Direction: sourceDirectionLabel(directions, direction), Error: err.Error()})
				continue
			}

			sourceDirection := sourceDirectionLabel(directions, direction)
			out.Sources = append(out.Sources, referenceSourceSummary{Key: item.Key, DOI: item.DOI, Direction: sourceDirection, Refs: len(refs.DOIs), Truncated: refs.Truncated})
			out.ReferencesSeen += len(refs.DOIs)
			seenForSource := map[string]bool{}
			for _, ref := range refs.DOIs {
				doi := normalizedGapDOI(ref)
				if doi == "" {
					continue
				}
				if opts.CountUniquePerSource {
					if seenForSource[doi] {
						continue
					}
					seenForSource[doi] = true
				}
				counts[doi]++
				if !containsString(citedBy[doi], item.Key) {
					citedBy[doi] = append(citedBy[doi], item.Key)
				}
				if providers[doi] == nil {
					providers[doi] = map[string]bool{}
				}
				if refs.Provider != "" {
					providers[doi][refs.Provider] = true
				}
				if candidateDirections[doi] == nil {
					candidateDirections[doi] = map[string]bool{}
				}
				candidateDirections[doi][direction] = true
				if title := strings.TrimSpace(refs.Titles[doi]); title != "" && titles[doi] == "" {
					titles[doi] = title
				}
			}
		}
	}

	candidates := make([]citedDOICandidate, 0, len(counts))
	for doi, count := range counts {
		candidates = append(candidates, citedDOICandidate{DOI: doi, Count: count, Title: titles[doi], Providers: sortedStringSet(providers[doi]), CitedByKeys: citedBy[doi], Direction: importDiscoverCandidateDirection(candidateDirections[doi])})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Count != candidates[j].Count {
			return candidates[i].Count > candidates[j].Count
		}
		return candidates[i].DOI < candidates[j].DOI
	})
	out.UniqueCitedDOIs = len(counts)
	out.Candidates = candidates
	if len(items) > 0 && len(out.Candidates) == 0 && allSourcesFailed(out.Sources) {
		return citedDOIAggregate{}, apiErr(fmt.Errorf("fetching citations failed for every source item; first error: %s", out.Sources[0].Error))
	}
	return out, nil
}

func sourceDirectionLabel(directions []string, direction string) string {
	if len(directions) > 1 || direction != importDiscoverDirectionBackward {
		return direction
	}
	return ""
}

func allSourcesFailed(sources []referenceSourceSummary) bool {
	for _, source := range sources {
		if source.Error == "" {
			return false
		}
	}
	return len(sources) > 0
}

// ignoreAbsentRecord turns a registry's "no such record" into an empty answer:
// it was consulted and knows no references. COCI answers an unknown DOI with
// an empty list, so a 404 from COCI stays a failure.
func ignoreAbsentRecord(err error) error {
	if isRegistryRecordAbsent(err) {
		return nil
	}
	return err
}

func fetchOutgoingReferences(ctx context.Context, httpClient *http.Client, doi string, opts referenceFetchOptions) (referenceFetchResult, error) {
	refs, err := fetchCOCIReferenceDOIs(ctx, httpClient, doi, opts.Cache)
	if err == nil && len(refs) > 0 {
		return referenceFetchResult{Provider: providerCOCI, DOIs: refs, Titles: map[string]string{}}, nil
	}

	s2Refs, s2Titles, truncated, s2Err := fetchSemanticScholarReferenceDOIs(ctx, httpClient, doi, opts.Cache)
	s2Err = ignoreAbsentRecord(s2Err)
	if s2Err == nil && len(s2Refs) > 0 {
		return referenceFetchResult{Provider: providerSemanticScholar, DOIs: s2Refs, Titles: s2Titles, Truncated: truncated}, nil
	}
	if !opts.IncludeCrossRef {
		if s2Err != nil {
			return referenceFetchResult{}, s2Err
		}
		// A COCI outage followed by an empty fallback answer is not a clean
		// scan: the fallback found nothing because it had nothing to say,
		// while the primary answer is still missing.
		if err != nil {
			return referenceFetchResult{}, err
		}
		return referenceFetchResult{Provider: providerSemanticScholar, DOIs: s2Refs, Titles: s2Titles, Truncated: truncated}, nil
	}

	crRefs, crErr := fetchCrossRefReferenceDOIs(ctx, httpClient, doi, opts.Cache)
	crErr = ignoreAbsentRecord(crErr)
	if crErr == nil && len(crRefs) > 0 {
		return referenceFetchResult{Provider: providerCrossRef, DOIs: crRefs, Titles: map[string]string{}}, nil
	}
	// An empty answer from every consulted provider is final only when every
	// provider answered without error. A non-empty survivor still wins above;
	// here nothing resolved, so the first provider error marks the source
	// failed and the report incomplete.
	if s2Err != nil {
		return referenceFetchResult{}, s2Err
	}
	if crErr != nil {
		return referenceFetchResult{}, crErr
	}
	if err != nil {
		return referenceFetchResult{}, err
	}
	return referenceFetchResult{Provider: providerSemanticScholar, DOIs: s2Refs, Titles: s2Titles, Truncated: truncated}, nil
}

func fetchIncomingReferences(ctx context.Context, httpClient *http.Client, doi string, opts referenceFetchOptions) (referenceFetchResult, error) {
	refs, err := fetchCOCICitationDOIs(ctx, httpClient, doi, opts.Cache)
	if err == nil && len(refs) > 0 {
		return referenceFetchResult{Provider: providerCOCI, DOIs: refs, Titles: map[string]string{}}, nil
	}

	oaRefs, truncated, oaErr := fetchOpenAlexCitationDOIs(ctx, httpClient, doi, opts.Cache)
	oaErr = ignoreAbsentRecord(oaErr)
	if oaErr == nil {
		if len(oaRefs) > 0 {
			return referenceFetchResult{Provider: providerOpenAlex, DOIs: oaRefs, Titles: map[string]string{}, Truncated: truncated}, nil
		}
		// The OpenAlex answer is empty: it stands only when COCI also
		// answered empty. A COCI outage must still mark the source failed.
		if err != nil {
			return referenceFetchResult{}, err
		}
		return referenceFetchResult{Provider: providerOpenAlex, DOIs: oaRefs, Titles: map[string]string{}, Truncated: truncated}, nil
	}
	return referenceFetchResult{}, oaErr
}

type cociCitation struct {
	Citing string `json:"citing"`
}

func fetchCOCICitationDOIs(ctx context.Context, httpClient *http.Client, doi string, providerCache *providerJSONCache) ([]string, error) {
	var refs []cociCitation
	if err := getCappedProviderJSON(ctx, httpClient, providerCOCI, collectionGapsOpenCitationsBase+"/citations/"+url.PathEscape(doi), providerCache, &refs); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		if ref.Citing != "" {
			out = append(out, ref.Citing)
		}
	}
	return out, nil
}

const (
	openAlexForwardPageSize = 100
	openAlexForwardCap      = 1000
)

type openAlexWorksPageResponse struct {
	Meta    openAlexMeta   `json:"meta"`
	Results []openAlexWork `json:"results"`
}

// incomplete keeps a search that OpenAlex ended early out of the cache.
func (p *openAlexWorksPageResponse) incomplete() bool { return p.Meta.TimedOut }

func fetchOpenAlexCitationDOIs(ctx context.Context, httpClient *http.Client, doi string, providerCache *providerJSONCache) ([]string, bool, error) {
	workID, err := fetchOpenAlexWorkIDForDOI(ctx, httpClient, doi, providerCache)
	if err != nil {
		return nil, false, err
	}
	if workID == "" {
		return nil, false, nil
	}
	return fetchOpenAlexCitingWorkDOIs(ctx, httpClient, workID, providerCache)
}

func fetchOpenAlexWorkIDForDOI(ctx context.Context, httpClient *http.Client, doi string, providerCache *providerJSONCache) (string, error) {
	var work openAlexWork
	rawURL := enrichOpenAlexBase + "/works/https://doi.org/" + url.PathEscape(normalizedGapDOI(doi))
	if err := getCappedProviderJSON(ctx, httpClient, providerOpenAlex, rawURL, providerCache, &work); err != nil {
		return "", err
	}
	return strings.TrimSpace(work.ID), nil
}

func fetchOpenAlexCitingWorkDOIs(ctx context.Context, httpClient *http.Client, workID string, providerCache *providerJSONCache) ([]string, bool, error) {
	dois := make([]string, 0, openAlexForwardPageSize)
	cursor := "*"
	worksSeen := 0
	truncated, timedOut := false, false
	for {
		var page openAlexWorksPageResponse
		v := url.Values{
			"cursor":   {cursor},
			"filter":   {"cites:" + workID},
			"per_page": {fmt.Sprintf("%d", openAlexForwardPageSize)},
			// Trim pages to the two fields we consume; full work objects
			// (abstracts, authorships) overflow the provider response cap.
			"select": {"id,doi"},
		}
		rawURL := enrichOpenAlexBase + "/works?" + v.Encode()
		if err := getCappedProviderJSON(ctx, httpClient, providerOpenAlex, rawURL, providerCache, &page); err != nil {
			return nil, false, err
		}
		for _, work := range page.Results {
			if worksSeen >= openAlexForwardCap {
				truncated = true
				break
			}
			worksSeen++
			if doi := normalizedGapDOI(work.DOI); doi != "" {
				dois = append(dois, doi)
			}
		}
		timedOut = timedOut || page.Meta.TimedOut
		nextCursor := strings.TrimSpace(page.Meta.NextCursor)
		if worksSeen >= openAlexForwardCap && nextCursor != "" {
			truncated = true
		}
		if truncated || nextCursor == "" || nextCursor == cursor {
			break
		}
		cursor = nextCursor
	}
	return dois, truncated || timedOut, nil
}

func sortedStringSet(values map[string]bool) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func containsString(values []string, needle string) bool {
	for _, value := range values {
		if value == needle {
			return true
		}
	}
	return false
}
