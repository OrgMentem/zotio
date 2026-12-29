// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"zotio/internal/store"
)

// sqlWhitespaceCharSet is the character set every TRIM() over user-supplied
// Zotero JSON text must pass explicitly. SQLite's one-argument TRIM(X) strips
// only U+0020, so it is not the SQL equivalent of Go's strings.TrimSpace:
// `sqlite3 :memory: "SELECT length(TRIM(char(9)));"` returns 1, not 0. With
// the one-argument form, a field whose entire content is a tab, a newline, or
// a carriage return cleared the NULLIF blank guard and was reported as a real
// venue or creator. The set lists exactly the ASCII characters that Go's
// unicode.IsSpace also treats as space — space, tab, newline, vertical
// tab, form feed, carriage return — so the SQL group key and the Go display
// formatters agree on what "blank" means for the whitespace Zotero JSON
// actually carries. Any new TRIM() on JSON text in this package references this
// constant rather than restating the set, so the layers cannot drift apart.
const sqlWhitespaceCharSet = `char(32)||char(9)||char(10)||char(11)||char(12)||char(13)`

func queryCollectionStatsSummary(ctx context.Context, db localQueryStore, collKey string) (total int, minYear, maxYear string, err error) {
	total, byYear, err := queryItemYearCounts(ctx, db, liveTopLevelItemsPredicate+`
  AND EXISTS (
    SELECT 1 FROM json_each(json_extract(data,'$.data.collections')) c
    WHERE c.value = ?
  )`, collKey)
	if err != nil {
		return 0, "", "", err
	}
	for year := range byYear {
		if minYear == "" || year < minYear {
			minYear = year
		}
		maxYear = max(maxYear, year)
	}
	return total, minYear, maxYear, nil
}

func queryCollectionPDFCount(ctx context.Context, db localQueryStore, collKey string) (int, error) {
	rows, err := db.QueryRawContext(ctx, `
SELECT COUNT(DISTINCT a.parent_key) AS items_with_pdf
FROM resources a
WHERE a.resource_type='items'
  AND a.item_type='attachment'
  AND json_extract(a.data,'$.data.contentType')='application/pdf'
  AND `+store.ItemNotTrashedSQL("a")+`
  AND a.parent_key IN (
    SELECT id FROM resources
    WHERE resource_type='items'
      AND `+liveTopLevelItemsPredicate+`
      AND EXISTS (
        SELECT 1 FROM json_each(json_extract(data,'$.data.collections')) c
        WHERE c.value = ?
      )
  )`, collKey)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	n, err := toInt64(rows[0]["items_with_pdf"])
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// itemVenueSQL is the venue both stats commands count: the fields `items venues`
// reads, in its order, with a blank field passing to the next one.
const itemVenueSQL = `COALESCE(
    NULLIF(TRIM(json_extract(data,'$.data.publicationTitle'), ` + sqlWhitespaceCharSet + `),''),
    NULLIF(TRIM(json_extract(data,'$.data.bookTitle'), ` + sqlWhitespaceCharSet + `),''),
    NULLIF(TRIM(json_extract(data,'$.data.conferenceName'), ` + sqlWhitespaceCharSet + `),''),
    NULLIF(TRIM(json_extract(data,'$.data.publisher'), ` + sqlWhitespaceCharSet + `),'')
  )`

// queryCollectionTopVenues trims inside SQL on purpose: the trimmed value is
// the GROUP BY key, so trimming after the scan would keep the grouping on
// untrimmed text and split "Nature" from "\tNature" into two venues.
func queryCollectionTopVenues(ctx context.Context, db localQueryStore, collKey string, top int) ([]map[string]any, error) {
	if top <= 0 {
		top = -1 // SQLite: a negative LIMIT is no limit.
	}
	return db.QueryRawContext(ctx, `
SELECT
  `+itemVenueSQL+` AS venue,
  COUNT(*) AS count
FROM resources
WHERE resource_type='items'
  AND `+liveTopLevelItemsPredicate+`
  AND EXISTS (
    SELECT 1 FROM json_each(json_extract(data,'$.data.collections')) c
    WHERE c.value = ?
  )
GROUP BY venue
HAVING venue IS NOT NULL AND venue != ''
ORDER BY count DESC
LIMIT ?`, collKey, top)
}

func newCollectionsStatsCmd(flags *rootFlags) *cobra.Command {
	var flagTop int

	cmd := &cobra.Command{
		Use:         "stats <collectionKey>",
		Short:       "Show analytics for a collection (item count, PDF coverage, year range, top journals)",
		Example:     "  zotio collections stats ABCD2345 --top 10",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			collKey := args[0]
			if err := validateLimitFlag("--top", flagTop); err != nil {
				return err
			}
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			// A table would show top_venues only and drop the statistics.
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
			if err := requireItemsMirrorPass(cmd, flags, rawDB, "collections stats", "collection statistics"); err != nil {
				return err
			}
			if err := verifyMirrorCollectionExists(cmd.Context(), rawDB, collKey); err != nil {
				return err
			}
			db := localQueryStore{rawDB}

			total, minYear, maxYear, err := queryCollectionStatsSummary(cmd.Context(), db, collKey)
			if err != nil {
				return fmt.Errorf("querying collection stats: %w", err)
			}

			pdfCount, err := queryCollectionPDFCount(cmd.Context(), db, collKey)
			if err != nil {
				return fmt.Errorf("querying PDF count: %w", err)
			}

			venueRows, err := queryCollectionTopVenues(cmd.Context(), db, collKey, flagTop)
			if err != nil {
				return fmt.Errorf("querying top journals: %w", err)
			}

			var pdfPct float64
			if total > 0 {
				pdfPct = float64(pdfCount) / float64(total) * 100
			}

			type statsResult struct {
				CollectionKey string           `json:"collection_key"`
				TotalItems    int              `json:"total_items"`
				ItemsWithPDF  int              `json:"items_with_pdf"`
				PDFPct        float64          `json:"pdf_pct"`
				YearRange     string           `json:"year_range"`
				TopVenues     []map[string]any `json:"top_venues"`
			}

			yearRange := ""
			if minYear != "" && maxYear != "" {
				if minYear == maxYear {
					yearRange = minYear
				} else {
					yearRange = minYear + "–" + maxYear
				}
			}

			result := statsResult{
				CollectionKey: collKey,
				TotalItems:    total,
				ItemsWithPDF:  pdfCount,
				PDFPct:        pdfPct,
				YearRange:     yearRange,
				TopVenues:     venueRows,
			}

			if !wantsHumanTable(cmd.OutOrStdout(), flags) {
				data, err := json.Marshal(result)
				if err != nil {
					return err
				}
				return printOutputWithFlags(cmd.OutOrStdout(), data, flags)
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Collection: %s\n\n", collKey)
			fmt.Fprintf(cmd.OutOrStdout(), "Items:        %d\n", total)
			fmt.Fprintf(cmd.OutOrStdout(), "PDF coverage: %d/%d (%.0f%%)\n", pdfCount, total, pdfPct)
			if yearRange != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Year range:   %s\n", yearRange)
			}
			if len(venueRows) > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "\nTop Venues:\n")
				for _, v := range venueRows {
					venue, _ := v["venue"].(string)
					count, err := toInt64(v["count"])
					if err != nil {
						return fmt.Errorf("parsing venue count for %q: %w", venue, err)
					}
					fmt.Fprintf(cmd.OutOrStdout(), "  %-40s %d\n", sanitizeForTerminal(venue), count)
				}
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&flagTop, "top", 5, "Number of top venues to show (0 = no limit)")

	return cmd
}

func toInt64(v any) (int64, error) {
	switch x := v.(type) {
	case int64:
		return x, nil
	case float64:
		return int64(x), nil
	case int:
		return int64(x), nil
	case string:
		var n int64
		if _, err := fmt.Sscanf(x, "%d", &n); err != nil {
			return 0, fmt.Errorf("parsing integer %q: %w", x, err)
		}
		return n, nil
	}
	return 0, nil
}
