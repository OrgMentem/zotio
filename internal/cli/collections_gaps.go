// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/store"
)

// expose an overridable COCI references base URL for tests and provider swaps.
var collectionGapsOpenCitationsBase = openCitationsIndexBase

type collectionGapItem struct {
	Key   string
	Title string
	DOI   string
}

type collectionGapRow struct {
	Rank   int    `json:"rank"`
	Count  int    `json:"count"`
	DOI    string `json:"doi"`
	Title  string `json:"title,omitempty"`
	Action string `json:"action"`
}

type collectionGapsSummary struct {
	// ItemsTotal counts the DOI-bearing items the collection holds. --limit left
	// unscanned the ones counted in neither ItemsScanned nor ItemsFailed.
	ItemsTotal int `json:"items_total"`
	// ItemsScanned counts the source items whose references were read. An item
	// whose providers all failed is counted in ItemsFailed instead, so a partial
	// provider outage cannot read as a complete scan.
	ItemsScanned     int `json:"items_scanned"`
	ItemsFailed      int `json:"items_failed"`
	ReferencesSeen   int `json:"references_seen"`
	UniqueCitedDOIs  int `json:"unique_cited_dois"`
	AlreadyInLibrary int `json:"already_in_library"`
	Gaps             int `json:"gaps"`
	// SourcesTruncated counts source items whose reference list hit a provider
	// cap, so some of their references are not in this report.
	SourcesTruncated int `json:"sources_truncated"`
}

type collectionGapsReport struct {
	CollectionKey string                `json:"collection_key"`
	Summary       collectionGapsSummary `json:"summary"`
	// Incomplete is true when any source item failed or was truncated: the gap
	// counts are then a lower bound, not the collection's coverage. Items that
	// --limit left out do not set it; compare Summary.ItemsTotal for those.
	Incomplete bool `json:"incomplete"`
	// Sources carries each source item's outcome, with the provider error that
	// failed it, keyed by item key.
	Sources []referenceSourceSummary `json:"sources"`
	Rows    []collectionGapRow       `json:"results"`
	// unscanned of the Summary.ItemsTotal items were left out by --limit; the
	// command reports them on stderr.
	unscanned int
}

func newCollectionsGapsCmd(flags *rootFlags) *cobra.Command {
	var flagLimit int
	var flagTop int

	cmd := &cobra.Command{
		Use:         "gaps <collectionKey>",
		Short:       "Find highly cited DOI references missing from a collection's library",
		Example:     "  zotio collections gaps ABCD2345 --limit 100 --top 10",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateLimitFlag("--limit", flagLimit); err != nil {
				return err
			}
			if err := validateLimitFlag("--top", flagTop); err != nil {
				return err
			}
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			if err := requireTabularOutput(flags, cmd.CommandPath()); err != nil {
				return err
			}

			rawDB, err := openStoreForRead(cmd.Context(), "zotio")
			if err != nil {
				return fmt.Errorf("opening database: %w", err)
			}
			if rawDB == nil {
				return errUnsyncedStoreFor(cmd, flags)
			}
			defer rawDB.Close()
			if err := requireItemsMirrorPass(cmd, flags, rawDB, "collections gaps", "citation gaps"); err != nil {
				return err
			}
			if err := verifyMirrorCollectionExists(cmd.Context(), rawDB, args[0]); err != nil {
				return err
			}

			report, err := buildCollectionGapsReportWithCache(cmd.Context(), localQueryStore{rawDB}, &http.Client{Timeout: enrichTimeout(flags.timeout)}, newProviderJSONCache(flags.noCache || flags.dryRun), args[0], flagLimit, flagTop)
			if err != nil {
				return err
			}
			for i := range report.Rows {
				report.Rows[i].Action = libraryScopedCommand(flags, report.Rows[i].Action)
			}
			if !wantsHumanTable(cmd.OutOrStdout(), flags) {
				if err := printJSONFiltered(cmd.OutOrStdout(), report, flags); err != nil {
					return err
				}
			} else if err := printCollectionGapsReport(cmd, flags, report); err != nil {
				return err
			}
			if report.unscanned > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: --limit %d left %d of %d DOI-bearing collection items unscanned; gap counts are a lower bound (--limit 0 scans all)\n",
					flagLimit, report.unscanned, report.Summary.ItemsTotal)
			}
			if report.Incomplete {
				// The report above already carries sources[] and the counts, so
				// the central printer must not add a second JSON document.
				return markRendered(degradedErr(fmt.Errorf("collections gaps: %d of %d source item(s) failed and %d were truncated; the gap counts are a lower bound, results incomplete",
					report.Summary.ItemsFailed, report.Summary.ItemsFailed+report.Summary.ItemsScanned, report.Summary.SourcesTruncated)))
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&flagLimit, "limit", 50, "Maximum DOI-bearing collection items to scan (0 = no limit)")
	cmd.Flags().IntVar(&flagTop, "top", 20, "Number of citation gaps to show (0 = no limit)")
	return cmd
}

// aggregate references, exclude whole-library DOI holdings, and rank missing cited DOIs.
func buildCollectionGapsReportWithCache(ctx context.Context, db localQueryStore, httpClient *http.Client, providerCache *providerJSONCache, collectionKey string, limit int, top int) (collectionGapsReport, error) {
	items, err := queryCollectionGapItems(ctx, db, collectionKey)
	if err != nil {
		return collectionGapsReport{}, fmt.Errorf("querying collection DOI items: %w", err)
	}
	doiItems := len(items)
	if limit > 0 && doiItems > limit {
		items = items[:limit]
	}
	libraryDOIs, err := queryLibraryDOISet(ctx, db)
	if err != nil {
		return collectionGapsReport{}, fmt.Errorf("querying library DOIs: %w", err)
	}

	sources := make([]referenceSourceItem, 0, len(items))
	for _, item := range items {
		sources = append(sources, referenceSourceItem(item))
	}
	agg, err := buildReferenceAggregate(ctx, httpClient, sources, referenceFetchOptions{Cache: providerCache})
	if err != nil {
		return collectionGapsReport{}, err
	}

	alreadyInLibrary := 0
	candidates := make([]collectionGapRow, 0, len(agg.Candidates))
	for _, candidate := range agg.Candidates {
		if libraryDOIs[candidate.DOI] {
			alreadyInLibrary++
			continue
		}
		candidates = append(candidates, collectionGapRow{Count: candidate.Count, DOI: candidate.DOI, Title: candidate.Title, Action: gapImportActionPrefix + candidate.DOI})
	}
	if top <= 0 || top > len(candidates) {
		top = len(candidates)
	}
	rows := candidates[:top]
	for i := range rows {
		rows[i].Rank = i + 1
		if rows[i].Title == "" {
			rows[i].Title = fetchGapTitleFromCrossRef(ctx, httpClient, rows[i].DOI, providerCache)
			if err := ctx.Err(); err != nil {
				return collectionGapsReport{}, err
			}
		}
	}

	failed, truncated := 0, 0
	for _, source := range agg.Sources {
		if source.Error != "" {
			failed++
		} else if source.Truncated {
			truncated++
		}
	}
	return collectionGapsReport{
		CollectionKey: collectionKey,
		Summary: collectionGapsSummary{
			ItemsTotal:       doiItems,
			ItemsScanned:     len(items) - failed,
			ItemsFailed:      failed,
			ReferencesSeen:   agg.ReferencesSeen,
			UniqueCitedDOIs:  agg.UniqueCitedDOIs,
			AlreadyInLibrary: alreadyInLibrary,
			Gaps:             len(candidates),
			SourcesTruncated: truncated,
		},
		Incomplete: failed > 0 || truncated > 0,
		Sources:    agg.Sources,
		Rows:       rows,
		unscanned:  doiItems - len(items),
	}, nil
}

func queryCollectionGapItems(ctx context.Context, db localQueryStore, collectionKey string) ([]collectionGapItem, error) {
	rows, err := db.QueryRawContext(ctx, `
SELECT
	id AS key,
	json_extract(data, '$.data.title') AS title,
	json_extract(data, '$.data.DOI') AS doi
FROM resources
WHERE resource_type = 'items'
	AND `+liveTopLevelItemsPredicate+`
	AND NULLIF(TRIM(COALESCE(json_extract(data, '$.data.DOI'), '')), '') IS NOT NULL
	AND EXISTS (SELECT 1 FROM json_each(json_extract(data, '$.data.collections')) c WHERE c.value = ?)
ORDER BY json_extract(data, '$.data.dateModified') DESC, id ASC`, collectionKey)
	if err != nil {
		return nil, err
	}
	items := make([]collectionGapItem, 0, len(rows))
	for _, row := range rows {
		doi := normalizedGapDOI(sqlStringValue(row["doi"]))
		if doi == "" {
			continue
		}
		items = append(items, collectionGapItem{Key: sqlStringValue(row["key"]), Title: sqlStringValue(row["title"]), DOI: doi})
	}
	return items, nil
}

func queryLibraryDOISet(ctx context.Context, db localQueryStore) (map[string]bool, error) {
	rows, err := db.QueryRawContext(ctx, `
SELECT json_extract(data, '$.data.DOI') AS doi, json_extract(data, '$.data.extra') AS extra
FROM resources
WHERE resource_type = 'items'
	AND `+store.ItemNotTrashedSQL("resources")+`
	AND (NULLIF(TRIM(COALESCE(json_extract(data, '$.data.DOI'), '')), '') IS NOT NULL
		OR COALESCE(json_extract(data, '$.data.extra'), '') LIKE '%doi%')`)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(rows))
	for _, row := range rows {
		if doi := normalizedGapDOI(sqlStringValue(row["doi"])); doi != "" {
			out[doi] = true
		}
		for _, doi := range extraDOIs(sqlStringValue(row["extra"])) {
			out[doi] = true
		}
	}
	return out, nil
}

// extraDOIs returns the normalized DOIs on the "DOI:" lines of Zotero's Extra
// field, where item types without a DOI field keep them.
func extraDOIs(extra string) []string {
	var out []string
	for line := range strings.SplitSeq(extra, "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(name), "doi") {
			continue
		}
		if doi := normalizedGapDOI(strings.TrimSpace(value)); doi != "" {
			out = append(out, doi)
		}
	}
	return out
}

type cociReference struct {
	Cited string `json:"cited"`
}

func fetchCOCIReferenceDOIs(ctx context.Context, httpClient *http.Client, doi string, providerCache *providerJSONCache) ([]string, error) {
	var refs []cociReference
	if err := getCappedProviderJSON(ctx, httpClient, providerCOCI, collectionGapsOpenCitationsBase+"/references/"+url.PathEscape(doi), providerCache, &refs); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		if ref.Cited != "" {
			out = append(out, ref.Cited)
		}
	}
	return out, nil
}

type semanticScholarReferencesResponse struct {
	Data []semanticScholarReference `json:"data"`
	Next int                        `json:"next,omitempty"`
}

type semanticScholarReference struct {
	CitedPaper semanticScholarReferencePaper `json:"citedPaper"`
}

type semanticScholarReferencePaper struct {
	// Other IDs of the object are not strings: CorpusId is a number.
	ExternalIDs struct {
		DOI string `json:"DOI"`
	} `json:"externalIds"`
	Title string `json:"title"`
}

func fetchSemanticScholarReferenceDOIs(ctx context.Context, httpClient *http.Client, doi string, providerCache *providerJSONCache) ([]string, map[string]string, bool, error) {
	u := enrichSemanticScholarBase + "/paper/DOI:" + url.PathEscape(doi) + "/references?" + url.Values{
		"fields": {"externalIds,title"},
		"limit":  {"1000"},
	}.Encode()
	var resp semanticScholarReferencesResponse
	if err := getCappedProviderJSON(ctx, httpClient, providerSemanticScholar, u, providerCache, &resp); err != nil {
		return nil, nil, false, err
	}
	refs := make([]string, 0, len(resp.Data))
	titles := map[string]string{}
	for _, ref := range resp.Data {
		doi := normalizedGapDOI(ref.CitedPaper.ExternalIDs.DOI)
		if doi == "" {
			continue
		}
		refs = append(refs, doi)
		if title := strings.TrimSpace(ref.CitedPaper.Title); title != "" {
			titles[doi] = title
		}
	}
	return refs, titles, resp.Next != 0 || len(resp.Data) >= 1000, nil
}

func fetchGapTitleFromCrossRef(ctx context.Context, httpClient *http.Client, doi string, providerCache *providerJSONCache) string {
	var resp crossRefWorkResponse
	if err := getCappedProviderJSON(ctx, httpClient, providerCrossRef, enrichCrossRefBase+"/works/"+url.PathEscape(doi), providerCache, &resp); err != nil {
		return ""
	}
	if len(resp.Message.Title) == 0 {
		return ""
	}
	return strings.TrimSpace(resp.Message.Title[0])
}

// gapImportActionPrefix is the trusted half of the ACTION cell. The renderer
// rebuilds the cell from this prefix and the folded DOI instead of printing
// row.Action, so that the display budget applies to the remote DOI alone and
// zotio's own command name is never what gets truncated away.
const gapImportActionPrefix = "zotio import doi "

// printCollectionGapsReport renders the human table. Both the DOI and the
// title here are remote text: the DOI arrives from COCI or Semantic Scholar
// and the title from Semantic Scholar or Crossref, so a third party, not the
// operator's own library, chooses these bytes. normalizedGapDOI only trims
// the edges, so an interior tab, newline or ANSI escape survives it. Each
// cell therefore goes through advisoryCell (items_find.go), which sanitizes,
// folds the tab that newTabWriter would read as a column break, and truncates
// for display only; --json keeps every value verbatim.
//
// The ACTION cell is a command the operator pastes, which makes a newline
// there worse than a broken column: it would forge a second command line in
// the operator's own terminal. It is built from the folded DOI so the one
// remote value is folded once and shown identically in both columns.
func printCollectionGapsReport(cmd *cobra.Command, flags *rootFlags, report collectionGapsReport) error {
	tw := newTabWriter(cmd.OutOrStdout())
	fmt.Fprintln(tw, "RANK\tCOUNT\tDOI\tTITLE\tACTION")
	for _, row := range report.Rows {
		doi := advisoryCell(row.DOI)
		fmt.Fprintf(tw, "%d\t%d\t%s\t%s\t%s\n", row.Rank, row.Count, doi, advisoryCell(row.Title), libraryScopedCommand(flags, gapImportActionPrefix+doi))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "\nSummary: items scanned=%d; references seen=%d; unique cited DOIs=%d; already in library=%d; gaps=%d\n",
		report.Summary.ItemsScanned,
		report.Summary.ReferencesSeen,
		report.Summary.UniqueCitedDOIs,
		report.Summary.AlreadyInLibrary,
		report.Summary.Gaps,
	)
	if report.Incomplete {
		fmt.Fprintf(cmd.OutOrStdout(), "INCOMPLETE: %d source item(s) could not be scanned and %d were truncated; gaps and counts are a lower bound\n",
			report.Summary.ItemsFailed, report.Summary.SourcesTruncated)
		for _, source := range report.Sources {
			switch {
			case source.Error != "":
				fmt.Fprintf(cmd.OutOrStdout(), "  %s (%s): %s\n", advisoryCell(source.Key), advisoryCell(source.DOI), advisoryCell(source.Error))
			case source.Truncated:
				fmt.Fprintf(cmd.OutOrStdout(), "  %s (%s): reference list truncated at %d\n", advisoryCell(source.Key), advisoryCell(source.DOI), source.Refs)
			}
		}
	}
	return nil
}

func normalizedGapDOI(value string) string {
	return strings.ToLower(normalizeDOI(value))
}
