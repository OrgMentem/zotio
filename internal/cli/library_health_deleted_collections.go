// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// itemInDeletedCollectionKind reports live items whose data.collections names
// a collection that no collection listing shows: one in the Zotero trash, or
// one the mirror has no record of at all.
//
// Such a membership is invisible (no collection read lists the item under
// it), yet the item keeps carrying the key: a write that names it is refused
// with HTTP 409 and `import snapshot` drops it with a warning. The item and
// its other memberships are intact and nothing a citation or export reads is
// wrong, so the check is info: it does not move a --fail-on high gate, and,
// like the other info checks, only `--for all` runs it. `quick` keeps to the
// critical/high "obviously broken" checks.
//
// The two cases are reported apart because their evidence differs:
//   - trashed: the mirror has the collection row and it, or an ancestor, is
//     flagged deleted. The Web API lists trashed collections with
//     `deleted: true` on the top-most trashed one only, so a descendant is
//     trashed through that ancestor (trashed_via).
//   - unknown: the mirror has no row for the key. The desktop local API omits
//     trashed collections from its listing altogether, so on that plane a
//     trashed collection lands here, as does one erased upstream.
//
// The check reads the mirror only. A trashed collection whose row an
// incremental desktop sync kept (sync_reap.go spares it, unflagged) reads as
// live here: the mirror carries no evidence that would tell it apart.
const itemInDeletedCollectionKind = "item_in_deleted_collection"

// Collection states this check reports.
const (
	staleCollectionTrashed = "trashed"
	staleCollectionUnknown = "unknown"
)

// staleCollectionRef is one trashed collection an item still names.
type staleCollectionRef struct {
	Key  string `json:"key"`
	Name string `json:"name,omitempty"`
	// TrashedVia names the trashed ancestor when the collection itself
	// carries no deleted flag.
	TrashedVia string `json:"trashed_via,omitempty"`
}

type mirroredCollection struct {
	name    string
	parent  string
	deleted bool
}

const deletedCollectionsMirrorQuery = `
SELECT
	id AS key,
	json_extract(data, '$.data.name') AS name,
	CASE json_type(data, '$.data.parentCollection') WHEN 'text' THEN json_extract(data, '$.data.parentCollection') END AS parent,
	CASE WHEN COALESCE(json_extract(data, '$.data.deleted'), 0) IN (0, '0', '') THEN 0 ELSE 1 END AS deleted
FROM resources
WHERE resource_type = 'collections'`

// deletedCollectionMembershipsQuery lists every membership of a live item
// that does not name a live collection (bound as a JSON array). Items in the
// trash are left out: their memberships are restored or erased with them.
const deletedCollectionMembershipsQuery = `
SELECT
	r.id AS key,
	json_extract(r.data, '$.data.title') AS title,
	ce.value AS collection,
	json_extract(r.data, '$.data.collections') AS memberships
FROM resources r, json_each(r.data, '$.data.collections') ce
WHERE r.resource_type = 'items'
	AND COALESCE(json_extract(r.data, '$.data.deleted'), 0) IN (0, '0', '')
	AND NOT EXISTS (SELECT 1 FROM resources t WHERE t.resource_type = 'items-trash' AND t.id = r.id)
	AND ce.value NOT IN (SELECT value FROM json_each(?))
ORDER BY r.id, ce.value`

func runItemInDeletedCollection(ctx context.Context, db localQueryStore, hc *healthContext) ([]Finding, *healthSkip, error) {
	colRows, err := db.QueryRawContext(ctx, deletedCollectionsMirrorQuery)
	if err != nil {
		return nil, nil, fmt.Errorf("reading mirrored collections: %w", err)
	}
	collections := make(map[string]mirroredCollection, len(colRows))
	for _, r := range colRows {
		collections[sqlStringValue(r["key"])] = mirroredCollection{
			name:    sqlStringValue(r["name"]),
			parent:  sqlStringValue(r["parent"]),
			deleted: sqlIntValue(r["deleted"]) != 0,
		}
	}
	live := make([]string, 0, len(collections))
	trashedVia := make(map[string]string)
	for key := range collections {
		if via := trashedCollectionAncestor(collections, key); via != "" {
			trashedVia[key] = via
			continue
		}
		live = append(live, key)
	}
	liveJSON, err := json.Marshal(live)
	if err != nil {
		return nil, nil, err
	}
	rows, err := db.QueryRawContext(ctx, deletedCollectionMembershipsQuery, string(liveJSON))
	if err != nil {
		return nil, nil, fmt.Errorf("reading item collection memberships: %w", err)
	}
	if len(rows) == 0 {
		return []Finding{}, nil, nil
	}
	// Without a collections pass every membership would read as unknown.
	if _, lastSynced, _, err := db.GetSyncStateContext(ctx, "collections"); err != nil {
		return nil, nil, fmt.Errorf("reading collections sync state: %w", err)
	} else if lastSynced.IsZero() {
		return nil, &healthSkip{
			Kind:         itemInDeletedCollectionKind,
			Precondition: preconditionSyncedStore,
			Detail:       "Items name collections, but the local mirror has never synced collections, so it cannot tell a live collection from a trashed or unknown one.",
			Remediation: []healthRemediation{
				{Action: "sync_collections", Command: "zotio sync --resources collections"},
			},
		}, nil
	}

	findings := make([]Finding, 0)
	for start := 0; start < len(rows); {
		key := sqlStringValue(rows[start]["key"])
		end := start
		var trashed []staleCollectionRef
		var unknown []string
		for ; end < len(rows) && sqlStringValue(rows[end]["key"]) == key; end++ {
			collection := sqlStringValue(rows[end]["collection"])
			if c, ok := collections[collection]; ok {
				ref := staleCollectionRef{Key: collection, Name: c.name}
				if via := trashedVia[collection]; via != collection {
					ref.TrashedVia = via
				}
				trashed = append(trashed, ref)
				continue
			}
			unknown = append(unknown, collection)
		}
		var memberships []string
		if err := json.Unmarshal([]byte(sqlStringValue(rows[start]["memberships"])), &memberships); err != nil {
			return nil, nil, fmt.Errorf("reading collections of item %s: %w", key, err)
		}
		keep := make([]string, 0, len(memberships))
		for _, collection := range memberships {
			if _, ok := collections[collection]; ok && trashedVia[collection] == "" {
				keep = append(keep, collection)
			}
		}
		findings = append(findings, itemInDeletedCollectionFinding(key, sqlStringValue(rows[start]["title"]), trashed, unknown, keep, hc.src))
		start = end
	}
	return findings, nil, nil
}

// trashedCollectionAncestor returns the key of the nearest collection, key
// itself included, that is flagged deleted, or "" when none is. A parent the
// mirror does not hold ends the walk: nothing then shows the chain trashed.
func trashedCollectionAncestor(collections map[string]mirroredCollection, key string) string {
	seen := make(map[string]bool)
	for cur := key; cur != "" && !seen[cur]; {
		seen[cur] = true
		c, ok := collections[cur]
		if !ok {
			return ""
		}
		if c.deleted {
			return cur
		}
		cur = c.parent
	}
	return ""
}

// itemInDeletedCollectionFinding builds one item's finding; keep are its live
// collections.
func itemInDeletedCollectionFinding(key, title string, trashed []staleCollectionRef, unknown, keep []string, src FindingSource) Finding {
	ev := map[string]any{}
	var stale []string
	text := "No collection listing shows this membership, and writes that name it fail with HTTP 409."
	if len(trashed) > 0 {
		ev["trashed_collections"] = trashed
		for _, ref := range trashed {
			stale = append(stale, ref.Key)
		}
		text += " In the Zotero trash: " + strings.Join(stale, ", ") + "; restore it in Zotero to keep the membership."
	}
	if len(unknown) > 0 {
		ev["unknown_collections"] = unknown
		stale = append(stale, unknown...)
		text += " Unknown to the local mirror: " + strings.Join(unknown, ", ") +
			" (trashed in Zotero desktop, which lists no trashed collection, or erased); run `zotio sync` first if the mirror may be stale."
	}
	action := &RecommendedAction{}
	if len(stale) == 1 {
		action.Command = fmt.Sprintf("zotio items move %s --from %s", key, stale[0])
		action.Text = text + " Otherwise remove the membership: preview `" + action.Command + "`, then add --yes."
	} else {
		// `items move` removes one membership and its write still names the
		// others, so only replacing the whole list repairs the item.
		// Marshalling a []string cannot fail.
		list, _ := json.Marshal(keep)
		action.Command = fmt.Sprintf("zotio items update %s --collections '%s'", key, list)
		action.Text = text + " Otherwise remove the memberships: run `zotio sync`, then this check again, and use the command of the new report. It replaces the whole collection list with the ones the mirror knows, so one from before the sync can drop a live membership. Preview it, then add --yes."
	}
	return Finding{
		Kind:              itemInDeletedCollectionKind,
		Severity:          sevInfo,
		ItemKey:           key,
		Title:             title,
		Evidence:          ev,
		Source:            src,
		RecommendedAction: action,
	}
}

// itemInDeletedCollectionLine is the human report line: the item and each
// stale collection key with its state.
func itemInDeletedCollectionLine(kind string, f Finding) string {
	line := fmt.Sprintf("%s %s", kind, f.ItemKey)
	if f.Title != "" {
		line += " " + f.Title
	}
	var parts []string
	if trashed, ok := f.Evidence["trashed_collections"].([]staleCollectionRef); ok {
		for _, ref := range trashed {
			part := staleCollectionTrashed + " collection " + ref.Key
			if ref.Name != "" {
				part += fmt.Sprintf(" %q", ref.Name)
			}
			if ref.TrashedVia != "" {
				part += " via " + ref.TrashedVia
			}
			parts = append(parts, part)
		}
	}
	if unknown, ok := f.Evidence["unknown_collections"].([]string); ok {
		for _, col := range unknown {
			parts = append(parts, staleCollectionUnknown+" collection "+col)
		}
	}
	if len(parts) > 0 {
		line += " (" + strings.Join(parts, "; ") + ")"
	}
	return line
}

// deletedCollectionRemediationSteps groups the findings by stale collection
// key into one preview-first `items move --from` step each, keys on stdin.
func deletedCollectionRemediationSteps(findings []Finding) []healthRemediationPlanStep {
	type bucket struct {
		state string
		keys  []string
	}
	buckets := map[string]*bucket{}
	add := func(col, state, item string) {
		b := buckets[col]
		if b == nil {
			b = &bucket{state: state}
			buckets[col] = b
		}
		b.keys = append(b.keys, item)
	}
	var replace []healthRemediationPlanStep
	for _, f := range findings {
		if f.Kind != itemInDeletedCollectionKind || f.ItemKey == "" {
			continue
		}
		refs, _ := f.Evidence["trashed_collections"].([]staleCollectionRef)
		missing, _ := f.Evidence["unknown_collections"].([]string)
		if len(refs)+len(missing) > 1 && f.RecommendedAction != nil {
			replace = append(replace, healthRemediationPlanStep{
				Kind:    itemInDeletedCollectionKind,
				Command: f.RecommendedAction.Command,
				Count:   1,
				Preview: true,
				Notes:   "Item " + f.ItemKey + " names several stale collections: restore any you want to keep, run `zotio sync` and this report again, and use the new command, because it replaces the whole collection list. Add --yes only after reviewing the mutation preview.",
			})
			continue
		}
		if trashed, ok := f.Evidence["trashed_collections"].([]staleCollectionRef); ok {
			for _, ref := range trashed {
				add(ref.Key, staleCollectionTrashed, f.ItemKey)
			}
		}
		if unknown, ok := f.Evidence["unknown_collections"].([]string); ok {
			for _, col := range unknown {
				add(col, staleCollectionUnknown, f.ItemKey)
			}
		}
	}
	cols := make([]string, 0, len(buckets))
	for col := range buckets {
		cols = append(cols, col)
	}
	sort.Strings(cols)
	steps := make([]healthRemediationPlanStep, 0, len(cols))
	for _, col := range cols {
		b := buckets[col]
		sort.Strings(b.keys)
		notes := "Collection " + col + " is in the Zotero trash: restore it in Zotero to keep these memberships. Otherwise pipe keys to stdin and add --yes only after reviewing the mutation preview."
		if b.state == staleCollectionUnknown {
			notes = "The local mirror has no collection " + col + ": run `zotio sync` first. If it stays unknown, pipe keys to stdin and add --yes only after reviewing the mutation preview."
		}
		steps = append(steps, healthRemediationPlanStep{
			Kind:    itemInDeletedCollectionKind,
			Command: "zotio items move --from " + col + " --keys-from -",
			Keys:    b.keys,
			Count:   len(b.keys),
			Scoped:  true,
			Preview: true,
			Notes:   notes,
		})
	}
	return append(steps, replace...)
}
