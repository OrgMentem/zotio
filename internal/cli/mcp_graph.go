// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// MCP graph exporters keep local relationship traversal bounded so recursive
// Zotero relationships cannot fan out unboundedly.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"zotio/internal/store"
)

const graphNodeCap = 500
const graphMaxDepth = 6

const graphCollectionNotDeletedSQL = `COALESCE(json_extract(data,'$.data.deleted'), 0) IN (0, '0', '')`

// Match the title fields used by the store's title sort. A note has no
// title in the API payload; Zotero uses the first line of its text.
const graphItemTitleSQL = `COALESCE(NULLIF(json_extract(data,'$.data.title'), ''),
	json_extract(data,'$.data.caseName'), json_extract(data,'$.data.nameOfAct'),
	json_extract(data,'$.data.subject'),
	zotio_note_title(CASE WHEN item_type = 'note' THEN json_extract(data,'$.data.note') END))`

type graphCollectionNode struct {
	Key            string                `json:"key"`
	Name           string                `json:"name"`
	Subcollections []graphCollectionNode `json:"subcollections"`
}

type graphCollectionTree struct {
	Key            string                `json:"key"`
	Name           string                `json:"name"`
	Subcollections []graphCollectionNode `json:"subcollections"`
	Truncated      bool                  `json:"truncated"`
}

type graphItemChild struct {
	Key      string `json:"key"`
	ItemType string `json:"item_type"`
	Title    string `json:"title"`
}

type graphItemChildren struct {
	Key       string           `json:"key"`
	Children  []graphItemChild `json:"children"`
	Truncated bool             `json:"truncated"`
}

type graphItemAttachment struct {
	Key         string `json:"key"`
	Title       string `json:"title"`
	ContentType string `json:"content_type"`
	LinkMode    string `json:"link_mode"`
}

type graphItemAttachments struct {
	Key         string                `json:"key"`
	Attachments []graphItemAttachment `json:"attachments"`
	Truncated   bool                  `json:"truncated"`
}

type graphItemContext struct {
	Key             string   `json:"key"`
	ItemType        string   `json:"item_type"`
	Title           string   `json:"title"`
	Parent          string   `json:"parent"`
	Collections     []string `json:"collections"`
	Tags            []string `json:"tags"`
	ChildCount      int      `json:"child_count"`
	AttachmentCount int      `json:"attachment_count"`
	Truncated       bool     `json:"truncated"`
}

// graphUnsyncedJSON reports an unsynced mirror as the typed precondition error
// (exit 9) instead of a success-shaped note.
func graphUnsyncedJSON() ([]byte, error) {
	return nil, preconditionErr(errors.New("local store not synced; run 'zotio sync' first"))
}

// requireGraphItems refuses to answer from an items mirror without a completed
// sync pass. One cached live read creates the store, and an item in it would
// then have "no children" and "no relations".
func requireGraphItems(ctx context.Context, db *store.Store) error {
	ready, _, err := importItemsMirrorReady(ctx, db)
	if err != nil || ready {
		return err
	}
	return preconditionErr(errors.New("the items mirror has no completed sync pass; run 'zotio sync' first"))
}

// graphNotFound is the typed not-found error for graph lookups: exit 3, never
// an error object printed with exit 0.
func graphNotFound(key string) error {
	return notFoundErr(fmt.Errorf("item %s not found", key))
}

// CollectionTreeJSON returns the named collection and bounded nested
// subcollections for MCP graph resources.
// cap recursion by both depth and
// node count so malformed collection graphs cannot exhaust MCP hosts.
func (l MCPLibrary) CollectionTreeJSON(ctx context.Context, key string) ([]byte, error) {
	db, err := l.openStoreForRead(ctx)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return graphUnsyncedJSON()
	}
	defer db.Close()
	if _, lastSynced, _, err := db.GetSyncStateContext(ctx, "collections"); err != nil {
		return nil, err
	} else if lastSynced.IsZero() {
		return nil, preconditionErr(errors.New("the collections mirror has no completed sync pass; run 'zotio sync' first"))
	}

	qs := localQueryStore{db}
	rows, err := qs.QueryRawContext(ctx, `
SELECT json_extract(data,'$.data.name') AS name
FROM resources
WHERE resource_type='collections' AND id=? AND `+graphCollectionNotDeletedSQL, key)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, notFoundErr(fmt.Errorf("collection %s not found", key))
	}

	truncated := false
	total := 1
	root := graphCollectionTree{
		Key:            key,
		Name:           sqlStringValue(rows[0]["name"]),
		Subcollections: []graphCollectionNode{},
	}
	children, err := graphCollectionChildren(ctx, qs, key, 1, &total, &truncated)
	if err != nil {
		return nil, err
	}
	root.Subcollections = children
	root.Truncated = truncated
	return json.MarshalIndent(root, "", "  ")
}

func graphCollectionChildren(ctx context.Context, qs localQueryStore, parentKey string, depth int, total *int, truncated *bool) ([]graphCollectionNode, error) {
	if *total >= graphNodeCap || depth > graphMaxDepth {
		rows, err := qs.QueryRawContext(ctx, `
SELECT id AS key
FROM resources
WHERE resource_type='collections' AND json_extract(data,'$.data.parentCollection')=?
	AND `+graphCollectionNotDeletedSQL+`
LIMIT 1`, parentKey)
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 {
			*truncated = true
		}
		return []graphCollectionNode{}, nil
	}

	remaining := graphNodeCap - *total
	rows, err := qs.QueryRawContext(ctx, `
SELECT id AS key, json_extract(data,'$.data.name') AS name
FROM resources
WHERE resource_type='collections' AND json_extract(data,'$.data.parentCollection')=?
	AND `+graphCollectionNotDeletedSQL+`
ORDER BY name, id
LIMIT ?`, parentKey, remaining+1)
	if err != nil {
		return nil, err
	}
	if len(rows) > remaining {
		*truncated = true
		rows = rows[:remaining]
	}

	children := make([]graphCollectionNode, 0, len(rows))
	for _, row := range rows {
		if *total >= graphNodeCap {
			*truncated = true
			break
		}
		(*total)++
		child := graphCollectionNode{
			Key:            sqlStringValue(row["key"]),
			Name:           sqlStringValue(row["name"]),
			Subcollections: []graphCollectionNode{},
		}
		grandchildren, err := graphCollectionChildren(ctx, qs, child.Key, depth+1, total, truncated)
		if err != nil {
			return nil, err
		}
		child.Subcollections = grandchildren
		children = append(children, child)
	}
	return children, nil
}

// ItemChildrenJSON returns bounded child items for a parent item key.
// read children through indexed
// parent_key with an explicit cap for MCP callers.
func (l MCPLibrary) ItemChildrenJSON(ctx context.Context, key string) ([]byte, error) {
	db, err := l.openStoreForRead(ctx)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return graphUnsyncedJSON()
	}
	defer db.Close()
	if err := requireGraphItems(ctx, db); err != nil {
		return nil, err
	}

	qs := localQueryStore{db}
	found, err := graphItemExists(ctx, qs, key)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, graphNotFound(key)
	}

	rows, err := qs.QueryRawContext(ctx, `
SELECT id AS key, item_type, `+graphItemTitleSQL+` AS title
FROM resources r
WHERE resource_type='items' AND parent_key=? AND `+store.ItemNotTrashedSQL("r")+`
ORDER BY title, id
LIMIT ?`, key, graphNodeCap+1)
	if err != nil {
		return nil, err
	}
	truncated := len(rows) > graphNodeCap
	if truncated {
		rows = rows[:graphNodeCap]
	}

	out := graphItemChildren{Key: key, Children: make([]graphItemChild, 0, len(rows)), Truncated: truncated}
	for _, row := range rows {
		out.Children = append(out.Children, graphItemChild{
			Key:      sqlStringValue(row["key"]),
			ItemType: sqlStringValue(row["item_type"]),
			Title:    sqlStringValue(row["title"]),
		})
	}
	return json.MarshalIndent(out, "", "  ")
}

// ItemAttachmentsJSON returns bounded attachment metadata for a parent item key,
// keeping traversal local and capped.
func (l MCPLibrary) ItemAttachmentsJSON(ctx context.Context, key string) ([]byte, error) {
	db, err := l.openStoreForRead(ctx)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return graphUnsyncedJSON()
	}
	defer db.Close()
	if err := requireGraphItems(ctx, db); err != nil {
		return nil, err
	}

	qs := localQueryStore{db}
	found, err := graphItemExists(ctx, qs, key)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, graphNotFound(key)
	}

	rows, err := qs.QueryRawContext(ctx, `
SELECT id AS key,
       json_extract(data,'$.data.title') AS title,
       json_extract(data,'$.data.contentType') AS content_type,
       json_extract(data,'$.data.linkMode') AS link_mode
FROM resources r
WHERE resource_type='items' AND parent_key=? AND item_type='attachment' AND `+store.ItemNotTrashedSQL("r")+`
ORDER BY title, id
LIMIT ?`, key, graphNodeCap+1)
	if err != nil {
		return nil, err
	}
	truncated := len(rows) > graphNodeCap
	if truncated {
		rows = rows[:graphNodeCap]
	}

	out := graphItemAttachments{Key: key, Attachments: make([]graphItemAttachment, 0, len(rows)), Truncated: truncated}
	for _, row := range rows {
		out.Attachments = append(out.Attachments, graphItemAttachment{
			Key:         sqlStringValue(row["key"]),
			Title:       sqlStringValue(row["title"]),
			ContentType: sqlStringValue(row["content_type"]),
			LinkMode:    sqlStringValue(row["link_mode"]),
		})
	}
	return json.MarshalIndent(out, "", "  ")
}

// ItemContextJSON returns bounded local graph context for an item key.
// summarize parent, membership, tags,
// and dependent counts with capped JSON-list expansion.
func (l MCPLibrary) ItemContextJSON(ctx context.Context, key string) ([]byte, error) {
	db, err := l.openStoreForRead(ctx)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return graphUnsyncedJSON()
	}
	defer db.Close()
	if err := requireGraphItems(ctx, db); err != nil {
		return nil, err
	}

	qs := localQueryStore{db}
	if _, err := graphItemExists(ctx, qs, key); err != nil {
		return nil, err
	}
	rows, err := qs.QueryRawContext(ctx, `
SELECT id AS key,
       item_type,
       `+graphItemTitleSQL+` AS title,
       json_extract(data,'$.data.parentItem') AS parent
FROM resources
WHERE resource_type='items' AND id=?`, key)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, graphNotFound(key)
	}

	collections, collectionsTruncated, err := graphStringList(ctx, qs, `
SELECT collection.value AS value
FROM resources r, json_each(json_extract(r.data,'$.data.collections')) AS collection
WHERE r.resource_type='items' AND r.id=?
LIMIT ?`, key)
	if err != nil {
		return nil, err
	}
	tags, tagsTruncated, err := graphStringList(ctx, qs, `
SELECT json_extract(tag.value,'$.tag') AS value
FROM resources r, json_each(json_extract(r.data,'$.data.tags')) AS tag
WHERE r.resource_type='items' AND r.id=?
LIMIT ?`, key)
	if err != nil {
		return nil, err
	}
	childCount, err := graphCount(ctx, qs, `
SELECT COUNT(*) AS count
FROM resources r
WHERE resource_type='items' AND parent_key=? AND `+store.ItemNotTrashedSQL("r"), key)
	if err != nil {
		return nil, err
	}
	attachmentCount, err := graphCount(ctx, qs, `
SELECT COUNT(*) AS count
FROM resources r
WHERE resource_type='items' AND parent_key=? AND item_type='attachment' AND `+store.ItemNotTrashedSQL("r"), key)
	if err != nil {
		return nil, err
	}

	out := graphItemContext{
		Key:             sqlStringValue(rows[0]["key"]),
		ItemType:        sqlStringValue(rows[0]["item_type"]),
		Title:           sqlStringValue(rows[0]["title"]),
		Parent:          sqlStringValue(rows[0]["parent"]),
		Collections:     collections,
		Tags:            tags,
		ChildCount:      childCount,
		AttachmentCount: attachmentCount,
		Truncated:       collectionsTruncated || tagsTruncated,
	}
	return json.MarshalIndent(out, "", "  ")
}

// ItemRelatedJSON returns outgoing and incoming related-item edges for MCP graph resources.
func (l MCPLibrary) ItemRelatedJSON(ctx context.Context, key string) ([]byte, error) {
	db, err := l.openStoreForRead(ctx)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return graphUnsyncedJSON()
	}
	defer db.Close()
	if err := requireGraphItems(ctx, db); err != nil {
		return nil, err
	}
	report, found, err := buildItemRelatedReport(ctx, localQueryStore{db}, key, l.groupID, graphNodeCap)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, graphNotFound(key)
	}
	return json.MarshalIndent(report, "", "  ")
}

// graphItemExists refuses an item in the trash: its children count as trashed
// too, so an empty list would read as "this item has none".
func graphItemExists(ctx context.Context, qs localQueryStore, key string) (bool, error) {
	rows, err := qs.QueryRawContext(ctx, `
SELECT (`+store.ItemNotTrashedSQL("r")+`) AS live
FROM resources r
WHERE resource_type='items' AND id=?
LIMIT 1`, key)
	if err != nil || len(rows) == 0 {
		return false, err
	}
	if sqlIntValue(rows[0]["live"]) == 0 {
		return false, itemInTrashError(key)
	}
	return true, nil
}

func itemInTrashError(key string) error {
	return fmt.Errorf("item is in trash: %s", key)
}

func graphStringList(ctx context.Context, qs localQueryStore, query string, key string) ([]string, bool, error) {
	rows, err := qs.QueryRawContext(ctx, query, key, graphNodeCap+1)
	if err != nil {
		return nil, false, err
	}
	truncated := len(rows) > graphNodeCap
	if truncated {
		rows = rows[:graphNodeCap]
	}
	values := make([]string, 0, len(rows))
	for _, row := range rows {
		value := sqlStringValue(row["value"])
		if value != "" {
			values = append(values, value)
		}
	}
	return values, truncated, nil
}

func graphCount(ctx context.Context, qs localQueryStore, query string, key string) (int, error) {
	rows, err := qs.QueryRawContext(ctx, query, key)
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return sqlIntValue(rows[0]["count"]), nil
}
