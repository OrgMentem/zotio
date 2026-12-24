// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Provenance of enriched values: the journal detail each op carries, the
// opt-in Extra line, and --strip-provenance, which removes the lines earlier
// runs wrote to Extra.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"zotio/internal/mutation"
	"zotio/internal/store"
)

// --provenance values.
const (
	enrichProvenanceModeNone  = "none"
	enrichProvenanceModeExtra = "extra"
)

// enrichCategoryStripProvenance is the --strip-provenance work queue.
const enrichCategoryStripProvenance = "strip_provenance"

// enrichProvenanceLineRE matches one whole Extra line in the format
// enrichProvenanceLine writes, for every provider name it has written. A line
// that only resembles it ("zotio: my own note") is the user's and is kept.
var enrichProvenanceLineRE = regexp.MustCompile(`^zotio: \S.*? added via (?:CrossRef|OpenAlex|Semantic Scholar|Unpaywall|PubMed \(PMID \d+\)) on \d{4}-\d{2}-\d{2}$`)

// enrichProvenanceLines returns the provenance lines of extra, in order,
// without their line terminators.
func enrichProvenanceLines(extra string) []string {
	var lines []string
	for _, line := range strings.Split(extra, "\n") {
		if line = strings.TrimSuffix(line, "\r"); enrichProvenanceLineRE.MatchString(line) {
			lines = append(lines, line)
		}
	}
	return lines
}

// enrichStripProvenance removes every provenance line from extra. Every other
// line keeps its place and its own terminator (see removeExtraLine); an Extra
// of provenance lines only becomes "".
func enrichStripProvenance(extra string) (string, []string) {
	removed := enrichProvenanceLines(extra)
	for _, line := range removed {
		extra, _ = removeExtraLine(extra, line)
	}
	return extra, removed
}

// enrichStripChanges records each removed line as an Extra-line removal, the
// change the mirror replays line by line.
func enrichStripChanges(lines []string) []mutation.Change {
	changes := make([]mutation.Change, 0, len(lines))
	for _, line := range lines {
		changes = append(changes, mutation.Change{Field: extraLineField, Remove: line})
	}
	return changes
}

// queryEnrichProvenanceItems is the --strip-provenance queue: top-level items
// in scope whose Extra holds at least one provenance line, newest first. The
// SQL narrows on a substring; the exact line format is checked here.
func queryEnrichProvenanceItems(ctx context.Context, db localQueryStore, limit int, collection string, keyFilter map[string]bool) ([]map[string]any, error) {
	query := `
SELECT
	id AS key,
	json_extract(data, '$.data.title') AS title,
	json_extract(data, '$.data.extra') AS extra,
	json_extract(data, '$.data.dateAdded') AS date_added
FROM resources
WHERE resource_type = 'items'
	AND ` + libraryTopLevelItemsPredicate + `
	AND ` + store.ItemNotTrashedSQL("resources") + `
	AND json_extract(data, '$.data.extra') LIKE '%zotio: % added via %'`
	args := enrichCollectionFilterArgs(&query, "data", collection)
	query += `
ORDER BY date_added DESC, id`
	rows, err := db.QueryRawContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	if keyFilter != nil {
		rows = filterEnrichRowsByKeys(rows, keyFilter)
	}
	matched := rows[:0]
	for _, row := range rows {
		if len(enrichProvenanceLines(sqlStringValue(row["extra"]))) > 0 {
			matched = append(matched, row)
		}
	}
	return applyEnrichQueueLimit(matched, limit), nil
}

// resolveStripProvenance proposes removing an item's provenance lines. It asks
// no provider.
func resolveStripProvenance(key string, version any, data map[string]any) (enrichProposal, enrichOutcome, error) {
	extra := stringFromMap(data, "extra")
	lines := enrichProvenanceLines(extra)
	if len(lines) == 0 {
		return enrichProposal{}, enrichOutcome{Outcome: enrichOutcomeSkipped, Reason: "no zotio provenance line in Extra"}, nil
	}
	return enrichProposal{
		Key: key, Title: stringFromMap(data, "title"), Category: enrichCategoryStripProvenance,
		Action: enrichActionStripProvenance, Source: "zotio",
		Note:    fmt.Sprintf("remove %d provenance line(s) from Extra", len(lines)),
		version: version, extra: extra,
	}, enrichOutcome{}, nil
}

// applyEnrichStripProvenance removes the provenance lines from the LIVE
// Extra, guarded by the version of the read it was computed from. Undo
// restores the Extra the item held, while it still holds what this wrote.
func applyEnrichStripProvenance(ctx context.Context, c apiMutator, p *enrichProposal) (string, any, error) {
	path := replacePathParam("/items/{itemKey}", "itemKey", p.Key)
	reader, ok := c.(writePlaneReader)
	if !ok {
		err := fmt.Errorf("client for %s cannot read the write plane; refusing to write without an If-Unmodified-Since-Version precondition", path)
		return "failed", err.Error(), err
	}
	currentData, version, err := reader.GetFromWriteBaseWithVersionContext(ctx, path, nil)
	if err != nil {
		return classifyWriteError(err)
	}
	var current map[string]any
	if err := json.Unmarshal(currentData, &current); err != nil {
		err = fmt.Errorf("decoding write-plane item %s: %w", path, err)
		return "failed", err.Error(), err
	}
	liveData := current
	if inner, ok := current["data"].(map[string]any); ok {
		liveData = inner
	}
	before := stringFromMap(liveData, "extra")
	after, removed := enrichStripProvenance(before)
	if len(removed) == 0 {
		return "no_op", map[string]any{"extra": "no provenance line"}, nil
	}
	p.revert = []mutation.Change{{Field: "extra", Add: before, Remove: after}}
	p.effective = enrichStripChanges(removed)
	snapshot := &enrichWriteSnapshotMutator{
		apiMutator: c,
		reader:     reader,
		path:       path,
		data:       currentData,
		version:    version,
		pending:    true,
	}
	return patchWithWritePlaneVersion(ctx, snapshot, path, map[string]any{"extra": after})
}

// enrichOpDetail is the journal's record of where an op's values came from:
// the provider, the fields written and the date. A strip op writes no
// provider value and carries none.
func enrichOpDetail(p enrichProposal, date string) map[string]any {
	var fields []string
	switch p.Action {
	case enrichActionPatch:
		fields = sortedFieldNames(p.Fields)
	case enrichActionTag:
		fields = []string{"tags"}
	case enrichActionAttach:
		fields = []string{"attachment"}
	default:
		return nil
	}
	return map[string]any{"provider": p.Source, "fields": fields, "date": date}
}
