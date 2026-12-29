// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"zotio/internal/store"

	"github.com/spf13/cobra"
)

const missingPDFItemTypesSQL = `
		'journalArticle', 'book', 'bookSection', 'conferencePaper',
		'report', 'thesis', 'preprint', 'manuscript', 'document'
`

// noLivePDFChildSQL holds for an item i without a PDF outside the trash. The
// mirror has no statistics, so SQLite would look the children up by item type
// and read every attachment for every item; the unary plus leaves it the
// parent_key index.
var noLivePDFChildSQL = `NOT EXISTS (
		SELECT 1 FROM resources a
		WHERE +a.resource_type = 'items'
			AND +a.item_type = 'attachment'
			AND json_extract(a.data, '$.data.contentType') = 'application/pdf'
			AND a.parent_key = i.id
			AND ` + store.ItemNotTrashedSQL("a") + `
	)`

func newItemsMissingPdfCmd(flags *rootFlags) *cobra.Command {
	var flagItemType, flagCollection, flagKeys, flagScope string
	var flagLimit int
	cmd := &cobra.Command{
		Use:         "missing-pdf",
		Short:       "List items that should have an attached PDF but do not",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			if err := validateLimitFlag("--limit", flagLimit); err != nil {
				return err
			}
			if flagCollection != "" {
				if err := validateKeyArg("collection", flagCollection); err != nil {
					return err
				}
			}
			keys, err := parseMissingPDFKeys(flagKeys)
			if err != nil {
				return err
			}
			scopeExpr, err := collectionScopeExpr(flagScope, flagCollection)
			if err != nil {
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
			db := localQueryStore{rawDB}

			sel, err := resolveScopeSelection(cmd, flags, "items missing-pdf", db, scopeExpr)
			if err != nil {
				return err
			}
			rows, err := scopedAuditRows(sel, flagLimit, func(queryLimit int) ([]map[string]any, error) {
				return queryMissingPDFItemsForKeys(cmd.Context(), db, flagItemType, queryLimit, flagCollection, keys)
			})
			if err != nil {
				return fmt.Errorf("querying missing PDFs: %w", err)
			}
			data, err := json.Marshal(rows)
			if err != nil {
				return err
			}
			// This command reads the local mirror only and keeps `.results` a
			// JSON array (papio field report 2026-08-22, finding 1).
			prov := localProvenanceContext(cmd.Context(), rawDB, "items", "local_only")
			printProvenance(cmd, len(rows), prov)
			return printMirrorRows(cmd, flags, data, prov)
		},
	}
	cmd.Flags().StringVar(&flagItemType, "item-type", "", "Filter to a specific Zotero item type")
	cmd.Flags().StringVar(&flagCollection, "collection", "", "Filter to an exact Zotero collection key (same as --scope collection:KEY)")
	cmd.Flags().StringVar(&flagKeys, "keys", "", "Comma-separated exact parent item keys")
	cmd.Flags().IntVar(&flagLimit, "limit", 0, "Maximum number of items to return (0 = no limit)")
	cmd.Flags().StringVar(&flagScope, "scope", scopeFlagDefaultUnset, scopeFlagUsageDefaultLibrary)
	return cmd
}

func queryMissingPDFItems(ctx context.Context, db localQueryStore, itemType string, limit int, collection string) ([]map[string]any, error) {
	return queryMissingPDFItemsForKeys(ctx, db, itemType, limit, collection, nil)
}

func queryMissingPDFItemsForKeys(ctx context.Context, db localQueryStore, itemType string, limit int, collection string, keys []string) ([]map[string]any, error) {
	// Filter on the indexed item_type column instead of json_extract, not by
	// scanning and JSON-parsing every row. Accept an optional collection filter for
	// items enrich.
	query := `
SELECT
	i.id AS key,
	json_extract(i.data, '$.data.title') AS title,
	i.item_type AS item_type,
	json_extract(i.data, '$.data.DOI') AS doi,
	json_extract(i.data, '$.data.dateAdded') AS date_added
FROM resources i
WHERE i.resource_type = 'items'
	AND ` + store.ItemNotTrashedSQL("i") + `
	AND i.item_type IN (` + missingPDFItemTypesSQL + `)
	AND ` + noLivePDFChildSQL
	args := make([]any, 0, 3)
	if itemType != "" {
		query += `
	AND i.item_type = ?`
		args = append(args, itemType)
	}
	if collection != "" {
		query += `
	AND EXISTS (SELECT 1 FROM json_each(json_extract(i.data,'$.data.collections')) WHERE value = ?)`
		args = append(args, collection)
	}
	if len(keys) > 0 {
		query += `
	AND i.id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",") + `)`
		for _, key := range keys {
			args = append(args, key)
		}
	}
	query += `
ORDER BY date_added DESC`
	if limit > 0 {
		query += `
LIMIT ?`
		args = append(args, limit)
	}
	return db.QueryRawContext(ctx, query, args...)
}

// queryRepairPDFItemsForKeys selects named top-level items REGARDLESS of
// whether they already own a PDF child. That inversion of the missing-pdf
// predicate is the whole point: a broken attachment means the child row
// exists and its file does not, which no local query can see. The caller must
// therefore supply the keys, and the command refuses to run without them.
//
// It deliberately does NOT reuse missingPDFItemTypesSQL. That allowlist exists
// to keep the missing-pdf REPORT from nagging about item types nobody expects
// a PDF on, but the broken-attachment check reports a broken PDF under any
// parent type, and its finding offers this repair for any DOI-bearing parent.
// Narrowing here would accept the piped key and silently return no row. The
// cohort is named explicitly, so the report-shaping allowlist buys nothing;
// the top-level predicate still keeps an attachment or note key out.
func queryRepairPDFItemsForKeys(ctx context.Context, db localQueryStore, limit int, collection string, keys []string) ([]map[string]any, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	query := `
SELECT
	i.id AS key,
	COALESCE(json_extract(i.data, '$.data.title'), NULLIF(` + citationTextSQL(savedSearchTextFields["title"]) + `, '')) AS title,
	i.item_type AS item_type,
	json_extract(i.data, '$.data.DOI') AS doi,
	json_extract(i.data, '$.data.dateAdded') AS date_added
FROM resources i
WHERE i.resource_type = 'items'
	AND ` + store.ItemNotTrashedSQL("i") + `
	AND COALESCE(i.parent_key, '') = ''
	AND i.item_type NOT IN ('attachment', 'note', 'annotation')`
	args := make([]any, 0, len(keys)+2)
	if collection != "" {
		query += `
	AND EXISTS (SELECT 1 FROM json_each(json_extract(i.data,'$.data.collections')) WHERE value = ?)`
		args = append(args, collection)
	}
	query += `
	AND i.id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",") + `)`
	for _, key := range keys {
		args = append(args, key)
	}
	query += `
ORDER BY date_added DESC`
	if limit > 0 {
		query += `
LIMIT ?`
		args = append(args, limit)
	}
	return db.QueryRawContext(ctx, query, args...)
}

func queryMissingPDFCount(ctx context.Context, db localQueryStore) (int, error) {
	rows, err := db.QueryRawContext(ctx, `
SELECT COUNT(*) AS count
FROM resources i
WHERE i.resource_type = 'items'
	AND `+store.ItemNotTrashedSQL("i")+`
	AND i.item_type IN (`+missingPDFItemTypesSQL+`)
	AND `+noLivePDFChildSQL)
	if err != nil {
		return 0, err
	}
	return firstCount(rows), nil
}

func parseMissingPDFKeys(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	seen := make(map[string]bool)
	keys := make([]string, 0, 8)
	for _, key := range strings.Split(value, ",") {
		key = strings.TrimSpace(key)
		if err := validateKeyArg("item", key); err != nil {
			return nil, err
		}
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	if len(keys) > 50 {
		return nil, usageErr(fmt.Errorf("--keys supports at most 50 item keys"))
	}
	return keys, nil
}
