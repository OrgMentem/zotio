// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"zotio/internal/store"

	"github.com/spf13/cobra"
)

type itemRelatedReport struct {
	Key       string             `json:"key"`
	Related   []itemRelationEdge `json:"related"`
	Truncated bool               `json:"truncated"`
}

type itemRelationEdge struct {
	Direction string `json:"direction"`
	Predicate string `json:"predicate"`
	SourceKey string `json:"source_key"`
	TargetKey string `json:"target_key"`
	TargetURI string `json:"target_uri"`
	// TargetLibrary is the library the target URI names (users/<id>,
	// groups/<id>, users/local/<id>); empty for a URI that is not a Zotero
	// item URI.
	TargetLibrary string `json:"target_library,omitempty"`
	// CrossLibrary marks a target in another library than the item's. Its
	// key is never looked up in this library, so it is never present.
	CrossLibrary  bool   `json:"cross_library"`
	TargetPresent bool   `json:"target_present"`
	Title         string `json:"title"`
	ItemType      string `json:"item_type"`

	// uriKey is the key the target URI names, in whichever library.
	// parsedTargetKey is that key only when the target is in this library.
	uriKey          string
	parsedTargetKey string
	relatedKey      string
}

type itemRelationSummary struct {
	Title    string
	ItemType string
}

func newItemsRelatedCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "related <itemKey>",
		Short: "Show outgoing and incoming Zotero related-item edges",
		Long: `Show the related-item edges of one item from the local mirror: the relations it
lists (outgoing) and the items whose relations name it (incoming).

A relation can name an item in another Zotero library. Such an edge reports
that library (target_library, cross_library in JSON; the LIBRARY column) and is
never matched to an item with the same key in this library.`,
		Args:        cobra.ExactArgs(1),
		Example:     "  zotio items related ABCD2345\n  zotio items related ABCD2345 --json",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			report, found, synced, err := itemRelatedReportFromLocalStore(cmd.Context(), args[0], flags.group)
			if err != nil {
				return err
			}
			if !synced {
				return preconditionErr(fmt.Errorf("local store has no completed items sync; run '%s' first", libraryScopedCommand(flags, "zotio sync")))
			}
			if !found {
				return graphNotFound(args[0])
			}
			tabular := flags.csv || flags.plain
			if flags.asJSON || (!tabular && (flags.compact || flags.selectFields != "")) {
				return printCommandJSON(cmd.OutOrStdout(), report, flags)
			}
			if flags.quiet {
				return nil
			}
			if tabular {
				rows, err := json.Marshal(report.Related)
				if err != nil {
					return err
				}
				if report.Truncated {
					fmt.Fprintf(cmd.ErrOrStderr(), "note: truncated at %d edge(s).\n", graphNodeCap)
				}
				return printOutputWithFlags(cmd.OutOrStdout(), rows, flags)
			}
			return printItemRelatedReport(cmd, report)
		},
	}
	return cmd
}

func itemRelatedReportFromLocalStore(ctx context.Context, key, group string) (itemRelatedReport, bool, bool, error) {
	db, err := openStoreForRead(ctx, "zotio")
	if err != nil {
		return itemRelatedReport{}, false, false, fmt.Errorf("opening local database: %w", err)
	}
	if db == nil {
		return itemRelatedReport{}, false, false, nil
	}
	defer db.Close()
	if ready, _, err := importItemsMirrorReady(ctx, db); err != nil || !ready {
		return itemRelatedReport{}, false, false, err
	}

	report, found, err := buildItemRelatedReport(ctx, localQueryStore{db}, key, group, graphNodeCap)
	return report, found, true, err
}

// Read the payload and its trash status from one snapshot. If both copies
// exist, ItemNotTrashedSQL rejects the live one too. A trash-only key must
// still report trash rather than a missing item.
func graphSourceItem(ctx context.Context, db localQueryStore, key string) (json.RawMessage, error) {
	var raw string
	var live bool
	err := db.QueryRowContext(ctx, `
SELECT r.data, r.resource_type = 'items' AND (`+store.ItemNotTrashedSQL("r")+`)
FROM resources r
WHERE r.resource_type IN ('items', 'items-trash') AND r.id = ?
LIMIT 1`, key).Scan(&raw, &live)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading source item: %w", err)
	}
	if !live {
		return nil, itemInTrashError(key)
	}
	return json.RawMessage(raw), nil
}

// buildItemRelatedReport reads the edges of key in the mirror of the library
// group selects ("" for the personal library). Relation URIs name a library as
// well as a key; only targets in the item's own library are looked up.
func buildItemRelatedReport(ctx context.Context, db localQueryStore, key, group string, cap int) (itemRelatedReport, bool, error) {
	report := itemRelatedReport{Key: key, Related: []itemRelationEdge{}}
	raw, err := graphSourceItem(ctx, db, key)
	if err != nil || raw == nil {
		return report, false, err
	}
	library := itemRelationLibrary(raw, group)

	outgoing, err := outgoingRelationEdges(raw, key, library)
	if err != nil {
		return report, false, err
	}
	for _, edge := range outgoing {
		appendCappedRelation(&report, edge, cap)
	}

	if !report.Truncated {
		if err := appendIncomingRelationEdges(ctx, db, key, library, cap, &report); err != nil {
			return report, false, err
		}
	}
	if len(report.Related) > cap {
		report.Related = report.Related[:cap]
		report.Truncated = true
	}

	if err := hydrateRelationEdges(ctx, db, &report); err != nil {
		return report, false, err
	}
	return report, true, nil
}

// outgoingRelationEdges lists the relations of the item raw, which is in
// library. A target in another library keeps its library and key but is not
// resolved: the same key in this library is a different item.
func outgoingRelationEdges(raw json.RawMessage, sourceKey, library string) ([]itemRelationEdge, error) {
	relations, err := itemRelationsFromRaw(raw)
	if err != nil {
		return nil, fmt.Errorf("parsing source item relations: %w", err)
	}
	predicates := make([]string, 0, len(relations))
	for predicate := range relations {
		predicates = append(predicates, predicate)
	}
	sort.Strings(predicates)

	edges := make([]itemRelationEdge, 0, len(relations))
	for _, predicate := range predicates {
		uris := relationURIsFromJSON(relations[predicate])
		for _, uri := range uris {
			edge := itemRelationEdge{
				Direction: "outgoing",
				Predicate: predicate,
				SourceKey: sourceKey,
				TargetURI: uri,
			}
			if ref, ok := parseZoteroItemURI(uri); ok {
				edge.TargetLibrary, edge.uriKey = ref.Library, ref.Key
				if ref.In(library) {
					edge.parsedTargetKey, edge.relatedKey = ref.Key, ref.Key
				} else {
					edge.CrossLibrary = true
				}
			}
			edges = append(edges, edge)
		}
	}
	return edges, nil
}

func itemRelationsFromRaw(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var item struct {
		Data struct {
			Relations map[string]json.RawMessage `json:"relations"`
		} `json:"data"`
		Relations map[string]json.RawMessage `json:"relations"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return nil, err
	}
	if item.Data.Relations != nil {
		return item.Data.Relations, nil
	}
	if item.Relations != nil {
		return item.Relations, nil
	}
	return map[string]json.RawMessage{}, nil
}

// appendIncomingRelationEdges adds the relations of other mirrored items that
// name key in library. A relation to the same key in another library names a
// different item and is skipped.
func appendIncomingRelationEdges(ctx context.Context, db localQueryStore, key, library string, cap int, report *itemRelatedReport) error {
	rows, err := db.QueryContext(ctx, `
SELECT
	r.id AS source_key,
	rel.key AS predicate,
	CAST(rel.value AS TEXT) AS relation_value,
	rel.type AS relation_type,
	COALESCE(json_extract(r.data,'$.data.title'), `+citationTextSQL(savedSearchTextFields["title"])+`) AS source_title,
	COALESCE(r.item_type, json_extract(r.data,'$.data.itemType'), '') AS source_item_type
FROM resources r, json_each(r.data, '$.data.relations') AS rel
WHERE r.resource_type='items' AND `+store.ItemNotTrashedSQL("r")+`
ORDER BY r.id, rel.key`)
	if err != nil {
		return fmt.Errorf("querying incoming relations: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var sourceKey, predicate string
		var relationValue, relationType, sourceTitle, sourceItemType sql.NullString
		if err := rows.Scan(&sourceKey, &predicate, &relationValue, &relationType, &sourceTitle, &sourceItemType); err != nil {
			return err
		}
		for _, uri := range relationURIsFromSQL(relationValue.String, relationType.String) {
			ref, ok := parseZoteroItemURI(uri)
			if !ok || ref.Key != key || !ref.In(library) {
				continue
			}
			edge := itemRelationEdge{
				Direction:       "incoming",
				Predicate:       predicate,
				SourceKey:       sourceKey,
				TargetURI:       uri,
				TargetLibrary:   ref.Library,
				uriKey:          ref.Key,
				parsedTargetKey: ref.Key,
				relatedKey:      sourceKey,
				Title:           sourceTitle.String,
				ItemType:        sourceItemType.String,
			}
			appendCappedRelation(report, edge, cap)
			if report.Truncated {
				return rows.Err()
			}
		}
	}
	return rows.Err()
}

func appendCappedRelation(report *itemRelatedReport, edge itemRelationEdge, cap int) {
	if cap <= 0 {
		report.Truncated = true
		return
	}
	if len(report.Related) >= cap {
		report.Truncated = true
		return
	}
	report.Related = append(report.Related, edge)
}

func hydrateRelationEdges(ctx context.Context, db localQueryStore, report *itemRelatedReport) error {
	keys := make(map[string]bool)
	for _, edge := range report.Related {
		if edge.parsedTargetKey != "" {
			keys[edge.parsedTargetKey] = true
		}
		if edge.relatedKey != "" {
			keys[edge.relatedKey] = true
		}
	}
	summaries, err := itemSummariesForKeys(ctx, db, keys)
	if err != nil {
		return err
	}
	for i := range report.Related {
		edge := &report.Related[i]
		if edge.parsedTargetKey != "" {
			if _, ok := summaries[edge.parsedTargetKey]; ok {
				edge.TargetPresent = true
				edge.TargetKey = edge.parsedTargetKey
			}
		}
		if edge.relatedKey == "" {
			continue
		}
		if summary, ok := summaries[edge.relatedKey]; ok {
			edge.Title = summary.Title
			edge.ItemType = summary.ItemType
		}
	}
	return nil
}

func itemSummariesForKeys(ctx context.Context, db localQueryStore, keys map[string]bool) (map[string]itemRelationSummary, error) {
	out := make(map[string]itemRelationSummary)
	if len(keys) == 0 {
		return out, nil
	}
	ordered := make([]string, 0, len(keys))
	for key := range keys {
		if key != "" {
			ordered = append(ordered, key)
		}
	}
	sort.Strings(ordered)
	if len(ordered) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(ordered))
	args := make([]any, len(ordered))
	for i, key := range ordered {
		placeholders[i] = "?"
		args[i] = key
	}
	rows, err := db.QueryRawContext(ctx, `
SELECT id AS key, COALESCE(json_extract(data,'$.data.title'), `+citationTextSQL(savedSearchTextFields["title"])+`) AS title, COALESCE(item_type, json_extract(data,'$.data.itemType'), '') AS item_type
FROM resources r
WHERE resource_type='items' AND id IN (`+strings.Join(placeholders, ",")+") AND "+store.ItemNotTrashedSQL("r"), args...)
	if err != nil {
		return nil, fmt.Errorf("looking up relation targets: %w", err)
	}
	for _, row := range rows {
		out[sqlStringValue(row["key"])] = itemRelationSummary{
			Title:    sqlStringValue(row["title"]),
			ItemType: sqlStringValue(row["item_type"]),
		}
	}
	return out, nil
}

func relationURIsFromJSON(raw json.RawMessage) []string {
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return nonEmptyRelationURIs([]string{single})
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		return nonEmptyRelationURIs(many)
	}
	var mixed []json.RawMessage
	if err := json.Unmarshal(raw, &mixed); err == nil {
		out := make([]string, 0, len(mixed))
		for _, value := range mixed {
			var uri string
			if err := json.Unmarshal(value, &uri); err == nil {
				out = append(out, uri)
			}
		}
		return nonEmptyRelationURIs(out)
	}
	return nil
}

func relationURIsFromSQL(value string, relationType string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	if relationType == "array" || strings.HasPrefix(value, "[") {
		return relationURIsFromJSON(json.RawMessage(value))
	}
	return nonEmptyRelationURIs([]string{value})
}

func nonEmptyRelationURIs(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

// printItemRelatedReport renders the human table. Only DIRECTION and the
// LIBRARY words "this" and "-" are zotio's own; every other cell is library
// text. The predicate is a JSON object key from the item's own relations map,
// the key is percent-decoded out of a target URI (parseZoteroItemURI, so a
// "%09" or "%0A" in the URI arrives as a real tab or newline), and the title
// is the stored title of the item at the other end. Each goes through
// advisoryCell (items_find.go), which sanitizes, folds the tab that
// newTabWriter would read as a column break, and truncates for display only;
// --json keeps every value verbatim.
func printItemRelatedReport(cmd *cobra.Command, report itemRelatedReport) error {
	tw := newTabWriter(cmd.OutOrStdout())
	fmt.Fprintln(tw, "DIRECTION\tPREDICATE\tKEY\tLIBRARY\tPRESENT\tTITLE")
	for _, edge := range report.Related {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%t\t%s\n", edge.Direction, advisoryCell(edge.Predicate), advisoryCell(itemRelationDisplayKey(edge)), itemRelationDisplayLibrary(edge), edge.TargetPresent, advisoryCell(edge.Title))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if report.Truncated {
		fmt.Fprintf(cmd.OutOrStdout(), "\nTruncated at %d edge(s).\n", graphNodeCap)
	}
	return nil
}

func itemRelationDisplayKey(edge itemRelationEdge) string {
	if edge.Direction == "incoming" {
		return edge.SourceKey
	}
	if edge.TargetKey != "" {
		return edge.TargetKey
	}
	return edge.uriKey
}

// itemRelationDisplayLibrary is "this" for an edge inside the item's library,
// the other library's path for a cross-library target, and "-" for a target
// URI that names no Zotero item.
func itemRelationDisplayLibrary(edge itemRelationEdge) string {
	switch {
	case edge.CrossLibrary:
		return edge.TargetLibrary
	case edge.TargetLibrary == "":
		return "-"
	default:
		return "this"
	}
}
