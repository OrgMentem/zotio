// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Zotero-aware local query planner. Replays the scoping
// semantics of the Zotero item list/search endpoints (itemType, tag,
// collection, top-level, quick-search, sort, direction, limit, start) against
// the local resources table so `--data-source local` returns the same key sets
// and ordering as live reads. Also builds a curated FTS search document for
// items instead of indexing the whole raw JSON blob.

package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"modernc.org/sqlite"
)

func init() {
	// SQLite's LIKE, lower() and NOCASE fold ASCII only. Live tag filtering
	// folds with strings.ToLower, so the local tag query calls the same.
	sqlite.MustRegisterDeterministicScalarFunction("zotio_lower", 1, textFunction(strings.ToLower))
	sqlite.MustRegisterDeterministicScalarFunction("zotio_note_title", 1, textFunction(NoteTitle))
}

var (
	noteBlockEnd   = regexp.MustCompile(`(</(?:h\d|p|div)+>)`)
	noteLineBreak  = regexp.MustCompile(`<br\s*/?>`)
	noteTag        = regexp.MustCompile(`<[^>]*>`)
	noteOpeningTag = regexp.MustCompile(`^<[^>\n]+[^/]>\n`)
)

// NoteTitle derives the title Zotero gives a note, which the API payload does
// not carry: the first line of the note's text, at most 120 characters
// (Zotero.Utilities.Item.noteToTitle).
func NoteTitle(note string) string {
	original := strings.TrimSpace(note)
	text := noteBlockEnd.ReplaceAllString(original, "$1\n")
	text = noteLineBreak.ReplaceAllString(text, " ")
	text = html.UnescapeString(noteTag.ReplaceAllString(text, ""))
	if noteOpeningTag.MatchString(original) {
		text = strings.TrimSpace(text)
	}
	if runes := []rune(text); len(runes) > 120 {
		text = string(runes[:120])
	}
	line, _, _ := strings.Cut(text, "\n")
	return line
}

// textFunction adapts a string transform to a one-argument SQL function. Any
// non-text argument (NULL, number) yields the transform of "".
func textFunction(transform func(string) string) func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
	return func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		value, _ := args[0].(string)
		return transform(value), nil
	}
}

// ItemQuery describes a scoped local item query mirroring the parameters of the
// Zotero item list endpoints.
type ItemQuery struct {
	ItemType   string // data.itemType filter (indexed column)
	Tag        string // data.tags[].tag membership
	Collection string // data.collections[] membership (collection key)
	// CollectionChildren adds the members' child attachments and notes to a
	// Collection scope, as the live collection item lists do.
	CollectionChildren bool
	TopOnly            bool     // exclude child items (data.parentItem present)
	Parent             string   // data.parentItem == this key (children of an item)
	Keys               []string // item keys the caller's own search selected; nil = no restriction
	Sort               string   // Zotero sort field name
	Direction          string   // "asc" | "desc"
	Limit              int      // 0 = no limit
	Start              int      // pagination offset

	// Filters are applied in order after the scope above, as the desktop
	// local API applies its itemType and tag parameters.
	Filters []ItemFilter
}

// ItemFilter is one itemType or tag parameter in the Zotero API search syntax:
// alternative terms, possibly negated. A term is the set of stored spellings
// that satisfy it: every mirrored type name (see ItemTypeNames) or tag name
// (see ItemTagNames) Zotero folds to the searched one.
type ItemFilter struct {
	Tag    bool // match data.tags; otherwise the item type
	Negate bool
	Terms  [][]string
}

// sql renders the filter over the row aliased r. As in the desktop local API,
// negated alternatives are ORed ("lacks a, or lacks b"; api.zotero.org instead
// requires both to be absent) and a negation never selects an annotation.
func (f ItemFilter) sql() (string, []any, error) {
	// An exact comparison, so that the item_type index serves an unscoped list.
	match := "r.item_type IN (SELECT value FROM json_each(?))"
	if f.Tag {
		match = "EXISTS (SELECT 1 FROM json_each(r.data, '$.data.tags') te WHERE json_extract(te.value, '$.tag') IN (SELECT value FROM json_each(?)))"
	}
	if f.Negate {
		match = "NOT " + match
	}
	conditions := make([]string, len(f.Terms))
	args := make([]any, len(f.Terms))
	for i, names := range f.Terms {
		encoded, err := json.Marshal(names)
		if err != nil {
			return "", nil, err
		}
		conditions[i], args[i] = match, string(encoded)
	}
	clause := "(" + strings.Join(conditions, " OR ") + ")"
	if f.Negate {
		clause += " AND COALESCE(r.item_type, '') != 'annotation'"
	}
	return clause, args, nil
}

// ItemTypeNames returns every item type in the mirror, by stepping the
// item_type index from one value to the next instead of reading every row.
func (s *Store) ItemTypeNames(ctx context.Context) ([]string, error) {
	rows, err := s.queryWithBusyRetryContext(ctx, `WITH RECURSIVE types(name) AS (
		SELECT min(item_type) FROM resources
		UNION ALL
		SELECT (SELECT min(item_type) FROM resources WHERE item_type > types.name) FROM types WHERE types.name IS NOT NULL
	) SELECT name FROM types WHERE name IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	return scanStrings(rows)
}

// ItemTagNames returns every distinct tag name on a mirrored item.
func (s *Store) ItemTagNames(ctx context.Context) ([]string, error) {
	rows, err := s.queryWithBusyRetryContext(ctx, `SELECT DISTINCT json_extract(te.value, '$.tag')
		FROM resources r, json_each(r.data, '$.data.tags') te
		WHERE r.resource_type = 'items' AND json_extract(te.value, '$.tag') IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	return scanStrings(rows)
}

// scanStrings collects and closes a one-column text result.
func scanStrings(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// itemSortColumns maps every Zotero sort field the mirror can reproduce to a
// SQL ORDER BY expression over the stored item payload. A missing value sorts
// as the empty string. Fields with type-specific spellings (Zotero base
// fields) read all of them.
//
// "date" compares meta.parsedDate (year-first). A row without it falls back to
// data.date when that starts or ends with a year. "creator" compares
// meta.creatorSummary; the desktop compares the full names of the first three
// primary creators, so items that share a first creator can order differently.
var itemSortColumns = map[string]string{
	"title": `COALESCE(json_extract(r.data, '$.data.title'), json_extract(r.data, '$.data.caseName'),
		json_extract(r.data, '$.data.nameOfAct'), json_extract(r.data, '$.data.subject'),
		zotio_note_title(CASE WHEN r.item_type = 'note' THEN json_extract(r.data, '$.data.note') END))`,
	"date": `COALESCE(NULLIF(json_extract(r.data, '$.meta.parsedDate'), ''), CASE
		WHEN json_extract(r.data, '$.data.date') GLOB '[0-9][0-9][0-9][0-9]*' THEN json_extract(r.data, '$.data.date')
		WHEN json_extract(r.data, '$.data.date') GLOB '*[0-9][0-9][0-9][0-9]' THEN substr(json_extract(r.data, '$.data.date'), -4)
		END, '')`,
	"dateAdded":    textSortColumn("dateAdded"),
	"dateModified": textSortColumn("dateModified"),
	"accessDate":   textSortColumn("accessDate"),
	"creator": `COALESCE(json_extract(r.data, '$.meta.creatorSummary'),
		json_extract(r.data, '$.data.creators[0].lastName'), json_extract(r.data, '$.data.creators[0].name'), '')`,
	"itemType": "r.item_type",
	"publisher": textSortColumn("publisher", "university", "institution", "repository", "company",
		"label", "distributor", "studio", "network"),
	"publicationTitle": textSortColumn("publicationTitle", "bookTitle", "proceedingsTitle", "websiteTitle",
		"blogTitle", "forumTitle", "encyclopediaTitle", "dictionaryTitle", "programTitle", "sessionTitle"),
	"journalAbbreviation": textSortColumn("journalAbbreviation"),
	"language":            textSortColumn("language"),
	"libraryCatalog":      textSortColumn("libraryCatalog"),
	"callNumber":          textSortColumn("callNumber"),
	"rights":              textSortColumn("rights"),
}

// textSortColumn reads the first present of the named data fields.
func textSortColumn(fields ...string) string {
	var sb strings.Builder
	sb.WriteString("COALESCE(")
	for _, field := range fields {
		sb.WriteString("json_extract(r.data, '$.data." + field + "'), ")
	}
	sb.WriteString("'')")
	return sb.String()
}

// SupportsItemSort reports whether QueryItemsContext can order by the Zotero
// sort field; "" is Zotero's default, dateModified.
func SupportsItemSort(field string) bool {
	_, ok := itemSortColumns[field]
	return ok || field == ""
}

// collectionItemSQL selects the rows aliased alias that the desktop lists for
// a collection: its members and their child attachments and notes, never
// annotations. It takes the collection key twice.
func collectionItemSQL(alias string) string {
	return strings.ReplaceAll(`((COALESCE(@.item_type, '') != 'annotation'
		AND EXISTS (SELECT 1 FROM json_each(@.data, '$.data.collections') ce WHERE ce.value = ?))
		OR (@.item_type IN ('attachment', 'note') AND @.parent_key IN (
			SELECT m.id FROM resources m, json_each(m.data, '$.data.collections') mc
			WHERE m.resource_type = 'items' AND mc.value = ?)))`, "@", alias)
}

// QueryItemsContext runs a scoped query over synced items (resource_type = 'items')
// and returns the matching payloads in the requested order. An empty result is
// not an error — it mirrors a live list that matched nothing. It retries
// transient SQLITE_BUSY/LOCKED errors with the caller's context, honoring
// cancellation and the bounded retry window instead of running to
// migrationLockTimeout on context.Background().
//
// Items in the trash are excluded, as on the live item lists: see
// ItemNotTrashedSQL. The trash itself is QueryTrashContext.
func (s *Store) QueryItemsContext(ctx context.Context, q ItemQuery) ([]json.RawMessage, error) {
	var sb strings.Builder
	var args []any

	inScope := " WHERE r.resource_type = 'items' AND " + ItemNotTrashedSQL("r")
	sb.WriteString("SELECT r.data FROM resources r" + inScope)

	if q.Keys != nil {
		keys, err := json.Marshal(q.Keys)
		if err != nil {
			return nil, err
		}
		sb.WriteString(" AND r.id IN (SELECT value FROM json_each(?))")
		args = append(args, string(keys))
	}
	if q.ItemType != "" {
		sb.WriteString(" AND r.item_type = ?")
		args = append(args, q.ItemType)
	}
	if q.Tag != "" {
		sb.WriteString(" AND EXISTS (SELECT 1 FROM json_each(r.data, '$.data.tags') te WHERE json_extract(te.value, '$.tag') = ?)")
		args = append(args, q.Tag)
	}
	if q.Collection != "" {
		if q.CollectionChildren {
			sb.WriteString(" AND " + collectionItemSQL("r"))
			args = append(args, q.Collection, q.Collection)
		} else {
			sb.WriteString(" AND EXISTS (SELECT 1 FROM json_each(r.data, '$.data.collections') ce WHERE ce.value = ?)")
			args = append(args, q.Collection)
		}
	}
	if q.TopOnly {
		sb.WriteString(" AND json_extract(r.data, '$.data.parentItem') IS NULL")
	}
	// Parent scopes go through ids so that the parent_key index serves them; the
	// unary + keeps the far less selective type index out of the lookup.
	const childIDs = "SELECT c.id FROM resources c WHERE c.parent_key = ? AND +c.resource_type = 'items'"
	if q.Parent != "" {
		if len(q.Filters) > 0 {
			// The parent is part of the searched scope, so that the filters
			// reach the annotations of its attachments; it is dropped below.
			sb.WriteString(" AND r.id IN (SELECT ? UNION ALL " + childIDs + ")")
			args = append(args, q.Parent, q.Parent)
		} else {
			sb.WriteString(" AND r.id IN (" + childIDs + ")")
			args = append(args, q.Parent)
		}
	}

	filters := q.Filters
	// Without a scope the first filter searches every live item, whose children
	// are live items too, so it needs no sub-search.
	if len(filters) > 0 && q.Keys == nil && q.ItemType == "" && q.Tag == "" && q.Collection == "" && !q.TopOnly && q.Parent == "" {
		clause, filterArgs, err := filters[0].sql()
		if err != nil {
			return nil, err
		}
		sb.WriteString(" AND " + clause)
		args = append(args, filterArgs...)
		filters = filters[1:]
	}

	if len(filters) > 0 {
		// Each filter searches the previous result plus its child attachments,
		// notes and annotations (the desktop's scoped sub-search), so a
		// matching child is returned even from a top-level list.
		scope := sb.String()
		sb.Reset()
		sb.WriteString("WITH s0 AS MATERIALIZED (" + strings.Replace(scope, "SELECT r.data", "SELECT r.id", 1) + ")")
		for i, filter := range filters {
			clause, filterArgs, err := filter.sql()
			if err != nil {
				return nil, err
			}
			// The candidates are reached from the previous result through the
			// parent_key index, so only they are filtered and trash-checked.
			// CROSS JOIN fixes the loop order and each unary + keeps a type
			// index from taking a lookup: joined through item_type, a large
			// scope costs the product of two item types.
			fmt.Fprintf(&sb, `, s%[1]d AS MATERIALIZED (SELECT r.id FROM (
				SELECT id FROM s%[2]d
				UNION
				SELECT c.id FROM s%[2]d p CROSS JOIN resources c ON c.parent_key = p.id
					WHERE +c.item_type IN ('attachment', 'note', 'annotation')
				UNION
				SELECT n.id FROM s%[2]d p
					CROSS JOIN resources a ON a.parent_key = p.id AND +a.item_type = 'attachment' AND +a.resource_type = 'items'
					CROSS JOIN resources n ON n.parent_key = a.id AND +n.item_type = 'annotation'
				) x CROSS JOIN resources r ON r.id = x.id%[3]s AND %[4]s)`,
				i+1, i, inScope, clause)
			args = append(args, filterArgs...)
		}
		fmt.Fprintf(&sb, " SELECT r.data FROM resources r WHERE r.resource_type = 'items' AND r.id IN (SELECT id FROM s%d)", len(filters))
		if q.Parent != "" {
			sb.WriteString(" AND r.id != ?")
			args = append(args, q.Parent)
		}
	}

	sb.WriteString(" ORDER BY ")
	sb.WriteString(itemOrderBy(q.Sort, q.Direction))

	if q.Limit > 0 {
		sb.WriteString(" LIMIT ?")
		args = append(args, q.Limit)
		if q.Start > 0 {
			sb.WriteString(" OFFSET ?")
			args = append(args, q.Start)
		}
	} else if q.Start > 0 {
		sb.WriteString(" LIMIT -1 OFFSET ?")
		args = append(args, q.Start)
	}

	rows, err := s.queryWithBusyRetryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []json.RawMessage
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		results = append(results, json.RawMessage(data))
	}
	return results, rows.Err()
}

// ItemNotTrashedSQL is the one trash predicate of the local item reads (lists,
// children, collection members, search, full text, annotations, similarity).
// The row aliased alias is in the trash when it, its parent, or its
// grandparent sits under items-trash (zotio's trash write-through keeps the
// live row next to the trash row until the next sync, and a trashed parent
// takes its notes, attachments and annotations with it), or when any of the
// three carries the deleted flag without a trash row. Every lookup is by the
// primary key (resource_type, id). QueryTrashContext and the collection
// repair read the trash on purpose and do not use it. alias must be a literal
// SQL alias, never input: it is spliced into the statement.
func ItemNotTrashedSQL(alias string) string {
	return strings.ReplaceAll(`COALESCE(json_extract(@.data, '$.data.deleted'), 0) IN (0, '0', '')
	AND NOT EXISTS (
		SELECT 1 FROM resources trashed
		WHERE trashed.resource_type = 'items-trash'
			AND trashed.id IN (@.id, COALESCE(@.parent_key, ''), COALESCE((
				SELECT up.parent_key FROM resources up
				WHERE up.resource_type = 'items' AND up.id = @.parent_key), ''))
	)
	AND NOT EXISTS (
		SELECT 1 FROM resources up
		WHERE up.resource_type = 'items' AND up.id = @.parent_key
			AND (COALESCE(json_extract(up.data, '$.data.deleted'), 0) NOT IN (0, '0', '')
				OR (up.parent_key <> '' AND EXISTS (
					SELECT 1 FROM resources grand
					WHERE grand.resource_type = 'items' AND grand.id = up.parent_key
						AND COALESCE(json_extract(grand.data, '$.data.deleted'), 0) NOT IN (0, '0', '')
				)))
	)`, "@", alias)
}

// ReferencedCollectionKeys returns which of keys mirrored items name in
// data.collections, in one query.
func (s *Store) ReferencedCollectionKeys(ctx context.Context, keys []string) (map[string]bool, error) {
	referenced := map[string]bool{}
	if len(keys) == 0 {
		return referenced, nil
	}
	keyJSON, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	rows, err := s.queryWithBusyRetryContext(ctx,
		`SELECT DISTINCT ce.value FROM resources r, json_each(r.data, '$.data.collections') ce
		 WHERE r.resource_type = 'items' AND ce.value IN (SELECT value FROM json_each(?))`, string(keyJSON))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		referenced[key] = true
	}
	return referenced, rows.Err()
}

// CollectionQuery describes the children of a mirrored collection.
type CollectionQuery struct {
	Parent string
	Limit  int // 0 = no limit
	Start  int // pagination offset
}

// QueryCollectionChildrenContext returns direct child collections in name/key
// order, matching the collection tree used by the MCP graph.
func (s *Store) QueryCollectionChildrenContext(ctx context.Context, q CollectionQuery) ([]json.RawMessage, error) {
	query := `SELECT data FROM resources
WHERE resource_type = 'collections' AND json_extract(data, '$.data.parentCollection') = ?
ORDER BY json_extract(data, '$.data.name'), id`
	args := []any{q.Parent}
	if q.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, q.Limit)
		if q.Start > 0 {
			query += " OFFSET ?"
			args = append(args, q.Start)
		}
	} else if q.Start > 0 {
		query += " LIMIT -1 OFFSET ?"
		args = append(args, q.Start)
	}
	rows, err := s.queryWithBusyRetryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var children []json.RawMessage
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		children = append(children, json.RawMessage(data))
	}
	return children, rows.Err()
}

// TagQuery describes a scoped local tag-resource query. Tags are separate
// synced resources, while collection membership lives on item rows.
type TagQuery struct {
	Name       string // exact tag name, used by /tags/{name}
	Query      string // literal tag-name filter
	QueryMode  string // "contains" | "startsWith"
	Collection string // collection key whose item tags are returned
	Limit      int    // 0 = no limit
	Start      int    // pagination offset
}

// QueryTagsContext reproduces /tags and /collections/{key}/tags against the
// synced store. It returns the original tag resource payloads so meta.type and
// meta.numItems keep the same shape as live reads.
func (s *Store) QueryTagsContext(ctx context.Context, q TagQuery) ([]json.RawMessage, error) {
	mode := strings.TrimSpace(q.QueryMode)
	if mode == "" {
		mode = "contains"
	}
	if mode != "contains" && mode != "startsWith" {
		return nil, fmt.Errorf("unsupported tag query mode %q", q.QueryMode)
	}

	const tagName = `COALESCE(
		json_extract(t.data, '$.tag'),
		json_extract(t.data, '$.data.tag'),
		t.id
	)`
	const tagType = `COALESCE(
		json_extract(t.data, '$.meta.type'),
		json_extract(t.data, '$.type'),
		json_extract(t.data, '$.data.type'),
		0
	)`

	var sb strings.Builder
	args := make([]any, 0, 5)
	sb.WriteString(`SELECT t.data
FROM resources t
WHERE t.resource_type = 'tags'`)

	if q.Name != "" {
		sb.WriteString("\nAND " + tagName + " = ?")
		args = append(args, q.Name)
	} else if q.Query != "" {
		position := " > 0"
		if mode == "startsWith" {
			position = " = 1"
		}
		sb.WriteString("\nAND instr(zotio_lower(" + tagName + "), ?)" + position)
		args = append(args, strings.ToLower(q.Query))
	}

	if q.Collection != "" {
		// The tags of the items the desktop's collection item list returns.
		sb.WriteString(`
AND (` + tagName + `, ` + tagType + `) IN (
	SELECT json_extract(it.value, '$.tag'), COALESCE(json_extract(it.value, '$.type'), 0)
	FROM resources i, json_each(i.data, '$.data.tags') it
	WHERE i.resource_type = 'items' AND ` + ItemNotTrashedSQL("i") + ` AND ` + collectionItemSQL("i") + `
)`)
		args = append(args, q.Collection, q.Collection)
	}

	sb.WriteString("\nORDER BY " + tagName + " COLLATE NOCASE ASC, " + tagName + " ASC, " + tagType + " ASC, t.id ASC")
	if q.Limit > 0 {
		sb.WriteString("\nLIMIT ?")
		args = append(args, q.Limit)
		if q.Start > 0 {
			sb.WriteString(" OFFSET ?")
			args = append(args, q.Start)
		}
	} else if q.Start > 0 {
		sb.WriteString("\nLIMIT -1 OFFSET ?")
		args = append(args, q.Start)
	}

	rows, err := s.queryWithBusyRetryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	results := make([]json.RawMessage, 0)
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		results = append(results, json.RawMessage(data))
	}
	return results, rows.Err()
}

// KeysWithCollections lists the ids of mirrored rows of resourceType whose
// data.collections still names any of keys. It serves post-sync
// reconciliation: after a collection reap, rows referencing the reaped key
// need a refetch. An empty key set returns empty without scanning. Keys are
// bound in batches to stay below SQLite's variable limit; ids are
// deduplicated across batches so a row matching several batches returns once.
func (s *Store) KeysWithCollections(ctx context.Context, resourceType string, keys []string) ([]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	var out []string
	seenIDs := map[string]bool{}
	const batchSize = 500
	for start := 0; start < len(keys); start += batchSize {
		end := start + batchSize
		if end > len(keys) {
			end = len(keys)
		}
		batch := keys[start:end]
		placeholders := make([]string, len(batch))
		args := make([]any, 0, len(batch)+1)
		args = append(args, resourceType)
		for i, k := range batch {
			placeholders[i] = "?"
			args = append(args, k)
		}
		// #nosec G202 -- placeholder count is dynamic but values are bound args
		rows, err := s.queryWithBusyRetryContext(ctx,
			`SELECT r.id FROM resources r
			 WHERE r.resource_type = ?
			   AND EXISTS (SELECT 1 FROM json_each(r.data, '$.data.collections') ce WHERE ce.value IN (`+strings.Join(placeholders, ",")+`))`,
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			if seenIDs[id] {
				continue
			}
			seenIDs[id] = true
			out = append(out, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// TrashQuery describes pagination for the Zotero trash item list.
type TrashQuery struct {
	Limit int // 0 = no limit
	Start int // pagination offset
}

// QueryTrashContext returns only synced trash item payloads in Zotero's default
// order: dateModified descending, then key ascending for deterministic ties.
// Zotero payloads normally nest fields under data, while older/local payloads
// may be flat, so the ordering expression supports both shapes.
func (s *Store) QueryTrashContext(ctx context.Context, q TrashQuery) ([]json.RawMessage, error) {
	var sb strings.Builder
	args := make([]any, 0, 2)
	sb.WriteString(`
SELECT r.data
FROM resources r
WHERE r.resource_type = 'items-trash'
ORDER BY COALESCE(
	json_extract(r.data, '$.data.dateModified'),
	json_extract(r.data, '$.dateModified')
) DESC, r.id ASC`)

	if q.Limit > 0 {
		sb.WriteString(" LIMIT ?")
		args = append(args, q.Limit)
		if q.Start > 0 {
			sb.WriteString(" OFFSET ?")
			args = append(args, q.Start)
		}
	} else if q.Start > 0 {
		sb.WriteString(" LIMIT -1 OFFSET ?")
		args = append(args, q.Start)
	}

	rows, err := s.queryWithBusyRetryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []json.RawMessage
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		results = append(results, json.RawMessage(data))
	}
	return results, rows.Err()
}

// SimilarityCandidate is a top-level bibliographic item eligible for local
// similarity scoring.
type SimilarityCandidate struct {
	Key  string
	Data json.RawMessage
}

// QuerySimilarityCandidatesContext returns top-level bibliographic items, excluding
// child-only item types and any key that also exists in the trash mirror.
func (s *Store) QuerySimilarityCandidatesContext(ctx context.Context) ([]SimilarityCandidate, error) {
	rows, err := s.queryWithBusyRetryContext(ctx, `
SELECT r.id, r.data
FROM resources r
WHERE r.resource_type = 'items'
	AND COALESCE(r.parent_key, '') = ''
	AND COALESCE(r.item_type, '') NOT IN ('attachment', 'note', 'annotation')
	AND `+ItemNotTrashedSQL("r")+`
ORDER BY r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []SimilarityCandidate
	for rows.Next() {
		var candidate SimilarityCandidate
		var data string
		if err := rows.Scan(&candidate.Key, &data); err != nil {
			return nil, err
		}
		candidate.Data = json.RawMessage(data)
		results = append(results, candidate)
	}
	return results, rows.Err()
}

// SimilarityFulltextDocument is one synced attachment fulltext payload and its
// parent bibliographic item.
type SimilarityFulltextDocument struct {
	AttachmentKey string
	ParentItemKey string
	Data          json.RawMessage
}

// VisitSimilarityFulltextDocumentsContext streams synced fulltext documents in parent
// order. Streaming lets callers make bounded-memory passes over a large corpus.
// Documents without a known parent and documents under trashed parents are
// excluded.
func (s *Store) VisitSimilarityFulltextDocumentsContext(ctx context.Context, visit func(SimilarityFulltextDocument) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := s.queryWithBusyRetryContext(ctx, `
SELECT ft.id, att.parent_key, ft.data
FROM resources ft
JOIN resources att ON att.resource_type = 'items' AND att.id = ft.id
WHERE ft.resource_type = 'fulltext'
	AND COALESCE(att.parent_key, '') <> ''
	AND `+ItemNotTrashedSQL("att")+`
ORDER BY att.parent_key, ft.id`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var doc SimilarityFulltextDocument
		var data string
		if err := rows.Scan(&doc.AttachmentKey, &doc.ParentItemKey, &data); err != nil {
			return err
		}
		doc.Data = json.RawMessage(data)
		if err := visit(doc); err != nil {
			return err
		}
	}
	return rows.Err()
}

const maxFulltextSnippetBytes = 4096

// FulltextSearchResult identifies one matching attachment and its parent
// bibliographic item. Snippet contains a bounded excerpt from synced PDF text.
type FulltextSearchResult struct {
	ItemKey       string `json:"item_key"`
	AttachmentKey string `json:"attachment_key"`
	Title         string `json:"title"`
	Snippet       string `json:"snippet"`
}

// FulltextSearch describes a search over synced attachment full text. Limit 0
// means the default of 50; a negative Limit returns every match.
//
// ParentKeys restricts hits to attachments whose parent item is one of the
// keys. nil means no filter; a non-nil empty slice matches nothing, so an
// empty cohort yields an empty result. The filter runs in SQL before rank
// ordering and LIMIT, so a hit outside the cohort never takes a place inside
// the limit.
type FulltextSearch struct {
	Query      string
	Limit      int
	ParentKeys []string
}

// fulltextOwnerSQL is the item a full-text hit belongs to: the attachment's
// parent, or a standalone attachment itself.
const fulltextOwnerSQL = `COALESCE(NULLIF(attachment.parent_key, ''), attachment.id)`

// SearchFulltextContext searches only synced attachment full text and resolves
// every hit to its parent bibliographic item, or to the attachment itself when
// it stands alone. Unresolved and trashed parents are
// excluded because they cannot produce an actionable library result. Hits are
// ordered by FTS rank, then parent and attachment key, so equal ranks are
// deterministic.
func (s *Store) SearchFulltextContext(ctx context.Context, q FulltextSearch) ([]FulltextSearchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	limit := q.Limit
	if limit == 0 {
		limit = 50
	}
	var sb strings.Builder
	args := make([]any, 0, 3)
	sb.WriteString(`
SELECT
	parent.id,
	attachment.id,
	COALESCE(json_extract(parent.data, '$.data.title'), json_extract(parent.data, '$.data.caseName'),
		json_extract(parent.data, '$.data.nameOfAct'), json_extract(parent.data, '$.data.subject'), ''),
	substr(snippet(resources_fts, 2, '', '', ' … ', 24), 1, 4096)
FROM resources_fts
JOIN resources attachment
	ON attachment.resource_type = 'items'
	AND attachment.id = resources_fts.id
JOIN resources parent
	ON parent.resource_type = 'items'
	AND parent.id = ` + fulltextOwnerSQL + `
WHERE resources_fts MATCH ?
	AND resources_fts.resource_type = 'fulltext'
	AND (parent.id = attachment.id OR COALESCE(parent.item_type, '') NOT IN ('attachment', 'note', 'annotation'))
	AND ` + ItemNotTrashedSQL("attachment"))
	args = append(args, ftsContentQuery(q.Query))
	if q.ParentKeys != nil {
		// One JSON-array parameter expanded by json_each keeps a large
		// cohort under SQLite's bound-variable limit.
		keys, err := json.Marshal(q.ParentKeys)
		if err != nil {
			return nil, err
		}
		sb.WriteString("\n\tAND parent.id IN (SELECT value FROM json_each(?))")
		args = append(args, string(keys))
	}
	sb.WriteString("\nORDER BY rank, parent.id, attachment.id\nLIMIT ?")
	args = append(args, limit)

	rows, err := s.queryWithBusyRetryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	results := make([]FulltextSearchResult, 0)
	for rows.Next() {
		var result FulltextSearchResult
		if err := rows.Scan(&result.ItemKey, &result.AttachmentKey, &result.Title, &result.Snippet); err != nil {
			return nil, err
		}
		result.Snippet = truncateFulltextSnippet(result.Snippet)
		results = append(results, result)
	}
	return results, rows.Err()
}

// FulltextIndexedParentsContext reports which of parentKeys have at least one
// child attachment, or are a standalone attachment, whose synced full text is
// non-blank: the documents SearchFulltextContext can match for that key. A parent outside the
// result has nothing to search, which a caller must not report as "searched,
// no match". The value is true when Zotero's index limit cut at least one of
// those documents short, so a search does not see all of it; a missing page or
// character count proves no cut. The text itself is not returned.
func (s *Store) FulltextIndexedParentsContext(ctx context.Context, parentKeys []string) (map[string]bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	indexed := make(map[string]bool)
	if len(parentKeys) == 0 {
		return indexed, nil
	}
	keys, err := json.Marshal(parentKeys)
	if err != nil {
		return nil, err
	}
	rows, err := s.queryWithBusyRetryContext(ctx, `
SELECT `+fulltextOwnerSQL+` AS owner, MAX(
	COALESCE(json_extract(ft.data, '$.indexedPages') BETWEEN 1 AND json_extract(ft.data, '$.totalPages') - 1, 0)
	OR COALESCE(json_extract(ft.data, '$.indexedChars') BETWEEN 1 AND json_extract(ft.data, '$.totalChars') - 1, 0))
FROM resources ft
JOIN resources attachment
	ON attachment.resource_type = 'items'
	AND attachment.id = ft.id
WHERE ft.resource_type = 'fulltext'
	AND owner IN (SELECT value FROM json_each(?))
	AND trim(COALESCE(json_extract(ft.data, '$.content'), '')) <> ''
	AND `+ItemNotTrashedSQL("attachment")+`
GROUP BY owner`, string(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var partial bool
		if err := rows.Scan(&key, &partial); err != nil {
			return nil, err
		}
		indexed[key] = partial
	}
	return indexed, rows.Err()
}

// FulltextSearchReadyContext reports whether a fulltext pass has completed.
// New mirrors record a completion stamp even for empty, unversioned passes.
// Older mirrors have only a positive version checkpoint, which also proves
// completion: sync advances that checkpoint only after the whole pass succeeds.
// Rows alone never prove completion because an interrupted first pass stores rows.
func (s *Store) FulltextSearchReadyContext(ctx context.Context) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	_, lastSynced, _, err := s.GetSyncStateContext(ctx, "fulltext")
	if err != nil {
		return false, err
	}
	if !lastSynced.IsZero() {
		return true, nil
	}
	version, _, err := s.StoredLibraryVersionContext(ctx, "fulltext")
	return version > 0, err
}

func truncateFulltextSnippet(snippet string) string {
	if len(snippet) <= maxFulltextSnippetBytes {
		return snippet
	}
	const suffix = " …"
	cut := maxFulltextSnippetBytes - len(suffix)
	for cut > 0 && !utf8.ValidString(snippet[:cut]) {
		cut--
	}
	return snippet[:cut] + suffix
}

// AnnotationSearch describes a local annotation search. Colors lists every
// accepted spelling of one requested color (for example "yellow" and
// "#ffd400"); empty means any color. Limit <= 0 returns every match.
//
// ParentKeys restricts results to annotations whose owning item is one of the
// keys: the attachment's parent, or the attachment itself when it is a
// standalone file with no parent. nil means no filter; a non-nil empty slice
// matches nothing, so an empty scope yields an empty result.
type AnnotationSearch struct {
	Query      string
	Colors     []string
	Limit      int
	ParentKeys []string
}

// AnnotationSearchResult is one matching annotation plus the bibliographic
// item it belongs to. Zotero nests annotations under an attachment, so
// ItemKey/ItemTitle come from the attachment's parent or the standalone
// attachment itself. Both are empty when the mirror lacks the owner.
type AnnotationSearchResult struct {
	Data      json.RawMessage
	ItemKey   string
	ItemTitle string
}

// SearchAnnotationsContext runs annotation search inside SQLite: the FTS index
// supplies matches (porter stemming, phrases, AND/OR/NOT, same grammar as
// Search), bm25 orders them, and color and limit are applied in SQL rather
// than after loading every annotation. Annotations that are in the trash, or
// whose attachment or item is, are excluded, matching the live API default.
// A blank query matches every annotation, newest first.
func (s *Store) SearchAnnotationsContext(ctx context.Context, q AnnotationSearch) ([]AnnotationSearchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var sb strings.Builder
	args := make([]any, 0, len(q.Colors)+2)
	query := strings.TrimSpace(q.Query)
	sb.WriteString(`
SELECT
	a.data,
	COALESCE(item.id, ''),
	COALESCE(json_extract(item.data, '$.data.title'), json_extract(item.data, '$.title'), json_extract(item.data, '$.data.caseName'),
		json_extract(item.data, '$.data.nameOfAct'), json_extract(item.data, '$.data.subject'), '')
FROM resources a`)
	if query != "" {
		sb.WriteString(`
JOIN resources_fts f
	ON f.id = a.id
	AND f.resource_type = 'items'`)
	}
	sb.WriteString(`
LEFT JOIN resources att
	ON att.resource_type = 'items'
	AND att.id = a.parent_key
LEFT JOIN resources item
	ON item.resource_type = 'items'
	AND item.id = COALESCE(NULLIF(att.parent_key, ''), att.id)
	AND (item.id = att.id OR COALESCE(item.item_type, '') NOT IN ('attachment', 'note', 'annotation'))
WHERE a.resource_type = 'items'
	AND a.item_type = 'annotation'
	AND ` + ItemNotTrashedSQL("a"))
	if query != "" {
		sb.WriteString("\n\tAND resources_fts MATCH ?")
		args = append(args, ftsContentQuery(query))
	}
	if len(q.Colors) > 0 {
		sb.WriteString("\n\tAND lower(trim(COALESCE(a.annotation_color, ''))) IN (")
		for i, color := range q.Colors {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString("?")
			args = append(args, strings.ToLower(strings.TrimSpace(color)))
		}
		sb.WriteString(")")
	}
	if q.ParentKeys != nil {
		// One JSON-array parameter expanded by json_each keeps a large
		// collection cohort under SQLite's bound-variable limit. The filter
		// runs before LIMIT so in-scope hits are not dropped by global rank.
		keys, err := json.Marshal(q.ParentKeys)
		if err != nil {
			return nil, err
		}
		sb.WriteString("\n\tAND COALESCE(NULLIF(att.parent_key, ''), att.id) IN (SELECT value FROM json_each(?))")
		args = append(args, string(keys))
	}
	if query != "" {
		sb.WriteString("\nORDER BY f.rank, a.id")
	} else {
		sb.WriteString("\nORDER BY COALESCE(json_extract(a.data, '$.data.dateAdded'), json_extract(a.data, '$.dateAdded')) DESC, a.id")
	}
	if q.Limit > 0 {
		sb.WriteString("\nLIMIT ?")
		args = append(args, q.Limit)
	}

	rows, err := s.queryWithBusyRetryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	results := make([]AnnotationSearchResult, 0)
	for rows.Next() {
		var data string
		var result AnnotationSearchResult
		if err := rows.Scan(&data, &result.ItemKey, &result.ItemTitle); err != nil {
			return nil, err
		}
		result.Data = json.RawMessage(data)
		results = append(results, result)
	}
	return results, rows.Err()
}

// itemOrderBy builds the ORDER BY clause for a sort field + direction, always
// appending the item key as a deterministic tiebreaker so ordering is stable.
// As in the desktop local API, an absent or unknown sort field means
// dateModified, and without a direction date* fields are descending and all
// others ascending.
func itemOrderBy(sortField, direction string) string {
	expr, ok := itemSortColumns[sortField]
	if !ok {
		sortField, expr = "dateModified", itemSortColumns["dateModified"]
	}
	dir := "ASC"
	if strings.EqualFold(direction, "desc") || (direction == "" && strings.HasPrefix(sortField, "date")) {
		dir = "DESC"
	}
	return expr + " " + dir + ", r.id ASC"
}

// itemSearchFields are the curated string fields fed into the FTS search
// document for items, in addition to creators and tags.
var itemSearchFields = []string{
	"title", "shortTitle", "abstractNote", "note",
	"publicationTitle", "bookTitle", "proceedingsTitle", "conferenceName",
	"publisher", "journalAbbreviation", "series",
	"date", "language", "DOI", "ISBN", "ISSN", "url",
	"itemType", "annotationText", "annotationComment", "annotationLabel",
}

// namedSearchFields are the fields indexed for the resources a search finds by
// name. Their raw JSON carries API links whose words match every row.
var namedSearchFields = map[string][]string{
	"collections": {"key", "name"},
	"searches":    {"key", "name"},
	"tags":        {"tag"},
}

// buildSearchDocument returns the text indexed into resources_fts for a record.
// Items use a curated Zotero-aware document, and collections, saved searches
// and tags their names. Fulltext rows index only the PDF body, never their JSON
// keys. Other resource types keep the raw JSON behavior.
func buildSearchDocument(resourceType string, data json.RawMessage) string {
	var obj map[string]any
	if resourceType != "items" && resourceType != "fulltext" && namedSearchFields[resourceType] == nil {
		return string(data)
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		if resourceType == "fulltext" {
			return ""
		}
		return string(data)
	}
	return buildSearchDocumentFromObj(resourceType, data, obj)
}

func fulltextSearchContent(obj map[string]any) string {
	fields := obj
	if inner, ok := obj["data"].(map[string]any); ok {
		fields = inner
	}
	content, _ := fields["content"].(string)
	return content
}

// ftsContentQuery is ftsMatchQuery limited to the document text. The index also
// holds the row id and the resource type, so without it "item" matches every
// item and "collection" every collection.
func ftsContentQuery(query string) string {
	expr := ftsMatchQuery(query)
	if expr == "" {
		return ""
	}
	return "content : (" + expr + ")"
}

// ftsMatchQuery turns a user quick-search string into a bounded FTS5 MATCH
// expression. It preserves documented boolean operators instead of quoting them
// as literal tokens, while still quoting ordinary terms so punctuation in
// titles/DOIs cannot become syntax.
func ftsMatchQuery(query string) string {
	tokens := scanFTSQuery(query)
	expr := normalizeFTSQuery(tokens)
	if expr != "" {
		return expr
	}
	return quoteAllFTSTerms(query)
}

type ftsQueryToken struct {
	text   string
	quote  bool
	symbol bool
}

func scanFTSQuery(query string) []ftsQueryToken {
	var tokens []ftsQueryToken
	for i := 0; i < len(query); {
		if isFTSSpace(query[i]) {
			i++
			continue
		}
		switch query[i] {
		case '(', ')':
			tokens = append(tokens, ftsQueryToken{text: query[i : i+1], symbol: true})
			i++
		case '"':
			i++
			start := i
			for i < len(query) && query[i] != '"' {
				i++
			}
			if start < i {
				tokens = append(tokens, ftsQueryToken{text: query[start:i], quote: true})
			}
			if i < len(query) && query[i] == '"' {
				i++
			}
		default:
			start := i
			for i < len(query) && !isFTSSpace(query[i]) && query[i] != '(' && query[i] != ')' {
				i++
			}
			if start < i {
				tokens = append(tokens, ftsQueryToken{text: query[start:i]})
			}
		}
	}
	return tokens
}

func normalizeFTSQuery(tokens []ftsQueryToken) string {
	out := make([]string, 0, len(tokens))
	expectOperand := true
	depth := 0
	term := func(text string) {
		// FTS5 joins adjacent terms itself, but not a term after a group. It
		// ignores a term without a letter or digit there, while an explicit
		// AND with one matches nothing.
		if len(out) > 0 && out[len(out)-1] == ")" {
			if !strings.ContainsFunc(text, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) {
				return
			}
			out = append(out, "AND")
		}
		out = append(out, quoteFTSTerm(text))
		expectOperand = false
	}
	for _, tok := range tokens {
		text := strings.TrimSpace(tok.text)
		if text == "" {
			continue
		}
		if tok.symbol {
			switch text {
			case "(":
				if !expectOperand {
					out = append(out, "AND")
				}
				out = append(out, "(")
				depth++
				expectOperand = true
			case ")":
				if depth > 0 && !expectOperand {
					out = append(out, ")")
					depth--
					expectOperand = false
				}
			}
			continue
		}
		op := strings.ToUpper(text)
		switch {
		case !tok.quote && (op == "AND" || op == "OR"):
			if !expectOperand {
				out = append(out, op)
				expectOperand = true
			}
		case !tok.quote && op == "NOT":
			// FTS5 NOT is strictly binary ("a NOT b"). "a AND NOT b" is a
			// syntax error, so a NOT that follows AND replaces it. A NOT with
			// no left operand (start of query, after "(", after OR, after
			// another NOT) cannot be an operator; it is searched as the
			// literal word rather than emitted as a syntax error.
			switch n := len(out); {
			case !expectOperand:
				out = append(out, "NOT")
				expectOperand = true
			case n > 0 && out[n-1] == "AND":
				out[n-1] = "NOT"
			default:
				term(text)
			}
		default:
			// Quoting is the user's explicit request for a literal term, so a
			// quoted AND/OR/NOT is data, not syntax: it must fall through to
			// the literal-term case even though its uppercased text matches
			// an operator keyword when unquoted.
			term(text)
		}
	}
	for len(out) > 0 && trailingFTSOperator(out[len(out)-1]) {
		if out[len(out)-1] == "(" {
			depth--
		}
		out = out[:len(out)-1]
	}
	if len(out) == 0 {
		return ""
	}
	for depth > 0 {
		out = append(out, ")")
		depth--
	}
	return strings.Join(out, " ")
}

func trailingFTSOperator(token string) bool {
	switch token {
	case "AND", "OR", "NOT", "(":
		return true
	default:
		return false
	}
}

func quoteAllFTSTerms(query string) string {
	terms := strings.Fields(query)
	if len(terms) == 0 {
		return query
	}
	quoted := make([]string, 0, len(terms))
	for _, term := range terms {
		quoted = append(quoted, quoteFTSTerm(term))
	}
	return strings.Join(quoted, " ")
}

func quoteFTSTerm(term string) string {
	return `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
}

func isFTSSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '\f', '\v':
		return true
	default:
		return false
	}
}

// titleCandidateMaxTerms bounds the OR expression built from a title. A very
// long title would otherwise produce a MATCH clause with one clause per word,
// and past roughly two dozen terms the extra words add candidates without
// changing which candidate ranks first.
const titleCandidateMaxTerms = 24

// TitleCandidates returns top-level items whose indexed document shares any
// word with the supplied title, best match first, with each ITEM returned
// once.
//
// The terms are joined with OR, not FTS5's implicit AND, because the caller is
// looking for a title the user may have mistyped: under AND a single wrong word
// eliminates the very item being looked for. OR keeps recall, and bm25 (SQLite
// exposes it as `rank`) supplies the precision by weighting rare words above
// common ones — which is what stops a query for a short generic title from
// ranking every item that happens to contain "the".
//
// The match is grouped by item id before it reaches `resources`, because the
// index can hold more than one document for one item and a plain join then
// emits the item once per document. That is not hypothetical: a library synced
// by an older binary keeps its FTS row under that binary's rowid scheme, the
// current writer inserts a second row under the current scheme, and the join
// returned the same item twice — same key, same title, same score — which
// spent two of the caller's five suggestion slots on one suggestion. Grouping
// also makes LIMIT mean "this many items", which is what the caller's cap is
// counted against. min(rank) keeps the best-scoring document of the group:
// bm25 is negative, so the smallest value is the strongest match, which is why
// the outer ORDER BY is ascending.
//
// This is candidate generation only. The caller re-ranks these rows by actual
// title similarity; the document indexed here spans creators, tags and
// identifiers as well as the title, so bm25 order alone is not title order.
func (s *Store) TitleCandidates(ctx context.Context, title string, limit int) ([]json.RawMessage, error) {
	match := titleCandidateMatchQuery(title)
	if match == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.queryWithBusyRetryContext(ctx,
		`SELECT r.data FROM resources r
		 JOIN (
		   SELECT f.id AS item_id, min(f.rank) AS best_rank
		   FROM resources_fts f
		   WHERE resources_fts MATCH ? AND f.resource_type = 'items'
		   GROUP BY f.id
		 ) m ON m.item_id = r.id
		 WHERE r.resource_type = 'items'
		 AND (r.parent_key IS NULL OR r.parent_key = '')
		 AND `+ItemNotTrashedSQL("r")+`
		 ORDER BY m.best_rank
		 LIMIT ?`,
		"content : ("+match+")", limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	results := make([]json.RawMessage, 0, limit)
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		results = append(results, json.RawMessage(data))
	}
	return results, rows.Err()
}

// titleCandidateMatchQuery turns a title into a quoted OR expression, or "" for
// a title with no usable term — strings.Join over no terms already returns "",
// which is the empty-match sentinel TitleCandidates checks. Every term is
// quoted so punctuation inside a title cannot become MATCH syntax. Single
// characters are dropped: they match a large share of any library through the
// porter tokenizer while telling nothing about which item is meant.
func titleCandidateMatchQuery(title string) string {
	terms := make([]string, 0, titleCandidateMaxTerms)
	for _, field := range strings.FieldsFunc(title, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if len([]rune(field)) < 2 {
			continue
		}
		terms = append(terms, quoteFTSTerm(field))
		if len(terms) == titleCandidateMaxTerms {
			break
		}
	}
	return strings.Join(terms, " OR ")
}
