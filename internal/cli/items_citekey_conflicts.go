// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"zotio/internal/store"

	"github.com/spf13/cobra"
)

type citekeyConflictRow struct {
	Type    string `json:"type"`
	Key     string `json:"key"`
	Title   string `json:"title"`
	CiteKey string `json:"cite_key"`
}

type citekeyItem struct {
	Key     string
	Title   string
	CiteKey string
	// Replaces holds the keys of the items merged into this one.
	Replaces []string
}

// citekeyAuditQuery selects every citeable item with its Better BibTeX citation
// key source (the `extra` field). Shared by
// `items citekey-conflicts` and the `library health` citekey checks so they
// never drift.
var citekeyAuditQuery = `
SELECT
	id AS key,
	` + citationTextSQL(savedSearchTextFields["title"]) + ` AS title,
	COALESCE(json_extract(data,'$.data.extra'),'') AS extra,
	COALESCE(json_extract(data,'$.data.citationKey'),'') AS citation_key,
	CASE WHEN json_extract(data,'$.data.relations."dc:replaces"') IS NOT NULL THEN data END AS replacing
FROM resources
WHERE resource_type='items'
	AND ` + store.ItemNotTrashedSQL("resources") + `
	AND json_extract(data,'$.data.itemType') NOT IN ('attachment','note','annotation')`

func newItemsCitekeyConflictsCmd(flags *rootFlags) *cobra.Command {
	var flagMissing bool
	var flagConflicts bool

	cmd := &cobra.Command{
		Use:   "citekey-conflicts",
		Short: "Find missing and duplicate Better BibTeX citation keys",
		Example: `  zotio items citekey-conflicts
  zotio items citekey-conflicts --missing
  zotio items citekey-conflicts --conflicts --json`,
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			rawDB, err := openStoreForRead(cmd.Context(), "zotio")
			if err != nil {
				return fmt.Errorf("opening local database: %w", err)
			}
			if rawDB == nil {
				return errUnsyncedStoreFor(cmd, flags)
			}
			defer rawDB.Close()
			db := localQueryStore{rawDB}

			items, err := loadCitekeyItemsContext(cmd.Context(), db)
			if err != nil {
				return err
			}

			out := buildCitekeyConflictRowsFromItems(items, flagMissing, flagConflicts)
			// One shape per flag set: piped output and --json both give the
			// findings object; rows are for a terminal, --plain and --csv.
			if wantsJSONEnvelope(cmd.OutOrStdout(), flags) {
				data, err := json.Marshal(FindingsReport{Findings: citekeyConflictFindings(out)})
				if err != nil {
					return err
				}
				return printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags)
			}
			data, err := json.Marshal(out)
			if err != nil {
				return err
			}
			return printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags)
		},
	}
	cmd.Flags().BoolVar(&flagMissing, "missing", false, "Show only items without a citation key")
	cmd.Flags().BoolVar(&flagConflicts, "conflicts", false, "Show only items with duplicate citation keys")

	return cmd
}

// Centralize Better BibTeX citekey loading so
// manuscript checks, citekey conflicts, and library health share the same query
// and Extra-field parsing.
func loadCitekeyItemsContext(ctx context.Context, db localQueryStore) ([]citekeyItem, error) {
	rows, err := db.QueryRawContext(ctx, citekeyAuditQuery)
	if err != nil {
		return nil, fmt.Errorf("querying citation keys: %w", err)
	}
	return buildCitekeyItems(rows), nil
}

// Expose the parsed citekey inventory before it is
// reduced to only missing/conflict rows.
func buildCitekeyItems(rows []map[string]any) []citekeyItem {
	items := make([]citekeyItem, 0, len(rows))
	for _, row := range rows {
		item := citekeyItem{
			Key:     sqlText(row["key"]),
			Title:   sqlText(row["title"]),
			CiteKey: resolveCiteKey(sqlText(row["citation_key"]), sqlText(row["extra"])),
		}
		if raw := sqlText(row["replacing"]); raw != "" {
			item.Replaces = replacedItemKeys(json.RawMessage(raw))
		}
		items = append(items, item)
	}
	return items
}

// replacedItemKeys returns the keys that the dc:replaces links of a merged item
// name in its own library. A merge carries older links over, so chains need no
// walk.
func replacedItemKeys(raw json.RawMessage) []string {
	var item struct {
		Data struct {
			Relations map[string]any `json:"relations"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &item) != nil {
		return nil
	}
	library := itemRelationLibrary(raw, activeGroupIDLocked())
	var keys []string
	for _, uri := range duplicateResolveRelationValues(item.Data.Relations["dc:replaces"]) {
		// A library that never signed in has no ID in its rows and writes
		// users/local/<id> into its links.
		if ref, ok := parseZoteroItemURI(uri); ok && (ref.In(library) || library == "users/0" && strings.HasPrefix(ref.Library, "users/local/")) {
			keys = append(keys, ref.Key)
		}
	}
	return keys
}

// Keep Better BibTeX citekey resolution in one place. Better BibTeX exposes
// dynamic (unpinned) keys as a top-level citationKey data field via the local
// API; only pinned keys live as "Citation Key:" lines in Extra. Prefer the
// field, fall back to Extra so libraries without pinned keys still resolve.
//
// Both Extra spellings resolve: "Citation Key: smith2023" and the colon-tight
// "Citation Key:smith2023". Both occur in real libraries — Zotero itself
// writes the tight form, zotio's importer writes the spaced one — and
// findRowMatchesExact has accepted both since ac8ea71. Recognising only the
// spaced form here made every layer built on this inventory (citekey
// conflicts, library health, bibcheck, the near-key rescue behind
// `items find --citekey`) blind to keys the exact lookup can already match.
// One parser, so there is one answer to "what is this item's citekey".
func resolveCiteKey(citationKey, extra string) string {
	if key := strings.TrimSpace(citationKey); key != "" {
		return key
	}
	const label = "Citation Key:"
	for _, line := range strings.Split(extra, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, label) {
			continue
		}
		// A label with nothing after it is not a key, so keep reading the
		// remaining lines instead of returning "": Extra is free text, and a
		// bare label above a real one would otherwise hide it.
		if key := strings.TrimSpace(strings.TrimPrefix(trimmed, label)); key != "" {
			return key
		}
	}
	return ""
}

// Preserve the original conflict-row API while
// routing all citekey parsing through buildCitekeyItems.
func buildCitekeyConflictRows(rows []map[string]any, missingOnly, conflictsOnly bool) []citekeyConflictRow {
	return buildCitekeyConflictRowsFromItems(buildCitekeyItems(rows), missingOnly, conflictsOnly)
}

// Allow other manuscript tooling to reuse the parsed
// citekey items without re-reading or re-parsing Zotero Extra fields.
func buildCitekeyConflictRowsFromItems(items []citekeyItem, missingOnly, conflictsOnly bool) []citekeyConflictRow {
	showMissing := missingOnly || (!missingOnly && !conflictsOnly)
	showConflicts := conflictsOnly || (!missingOnly && !conflictsOnly)

	missing := make([]citekeyConflictRow, 0)
	byCiteKey := make(map[string][]citekeyItem)
	for _, item := range items {
		if item.CiteKey == "" {
			if showMissing {
				missing = append(missing, citekeyConflictRow{
					Type:    "missing",
					Key:     item.Key,
					Title:   item.Title,
					CiteKey: "",
				})
			}
			continue
		}
		if showConflicts {
			byCiteKey[item.CiteKey] = append(byCiteKey[item.CiteKey], item)
		}
	}

	sort.Slice(missing, func(i, j int) bool {
		return citekeyItemLess(
			citekeyItem{Key: missing[i].Key, Title: missing[i].Title},
			citekeyItem{Key: missing[j].Key, Title: missing[j].Title},
		)
	})

	out := make([]citekeyConflictRow, 0, len(missing))
	out = append(out, missing...)
	if !showConflicts {
		return out
	}

	citeKeys := make([]string, 0, len(byCiteKey))
	for citeKey, items := range byCiteKey {
		if len(items) > 1 {
			citeKeys = append(citeKeys, citeKey)
		}
	}
	sort.Strings(citeKeys)
	for _, citeKey := range citeKeys {
		items := byCiteKey[citeKey]
		sort.Slice(items, func(i, j int) bool {
			return citekeyItemLess(items[i], items[j])
		})
		for _, item := range items {
			out = append(out, citekeyConflictRow{
				Type:    "conflict",
				Key:     item.Key,
				Title:   item.Title,
				CiteKey: item.CiteKey,
			})
		}
	}
	return out
}

func citekeyConflictFindings(rows []citekeyConflictRow) []Finding {
	findings := make([]Finding, 0, len(rows))
	for _, row := range rows {
		finding := Finding{
			ItemKey: row.Key,
			Title:   row.Title,
			Source:  FindingSource{Kind: "local"},
		}
		switch row.Type {
		case "conflict":
			finding.Kind = "citekey_conflict"
			finding.Severity = sevCritical
			finding.Evidence = map[string]any{"cite_key": row.CiteKey}
			finding.RecommendedAction = &RecommendedAction{Text: "Resolve the duplicate Better BibTeX citation key in Zotero"}
		default:
			finding.Kind = "citekey_missing"
			finding.Severity = sevHigh
			finding.RecommendedAction = &RecommendedAction{Text: "Install Better BibTeX and assign a citation key"}
		}
		findings = append(findings, finding)
	}
	return findings
}

func citekeyItemLess(a, b citekeyItem) bool {
	if left, right := strings.ToLower(a.Title), strings.ToLower(b.Title); left != right {
		return left < right
	}
	return a.Key < b.Key
}

func sqlText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		return ""
	}
}
