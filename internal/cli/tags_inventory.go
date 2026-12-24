// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/store"
)

// tagInventoryItem counts collection_count as tag occurrences across selected
// collection memberships, and library_count as distinct eligible tagged items.
// collection_only reports whether every eligible tagged item is in that scope.
type tagInventoryItem struct {
	Tag             string `json:"tag"`
	CollectionCount int    `json:"collection_count"`
	LibraryCount    int    `json:"library_count"`
	CollectionOnly  bool   `json:"collection_only"`
}

func newTagsInventoryCmd(flags *rootFlags) *cobra.Command {
	var flagCollection string

	cmd := &cobra.Command{
		Use:         "inventory",
		Short:       "Show tag usage within collections and across the library",
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}
			if flagCollection != "" {
				if err := validateKeyArg("collection", flagCollection); err != nil {
					return err
				}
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
			if flagCollection != "" {
				found, err := db.QueryRaw(`SELECT 1 AS found FROM resources WHERE resource_type='collections' AND id=?`, flagCollection)
				if err != nil {
					return fmt.Errorf("checking collection %s: %w", flagCollection, err)
				}
				if len(found) == 0 {
					return notFoundErr(fmt.Errorf("collection %s not found", flagCollection))
				}
			}

			scopedRows, err := db.QueryRaw(`
SELECT
	i.id AS item_key,
	json_each_tags.value AS tag_json,
	json_each_colls.value AS coll_key_json
FROM resources i,
	json_each(json_extract(i.data,'$.data.tags')) AS json_each_tags,
	json_each(json_extract(i.data,'$.data.collections')) AS json_each_colls
WHERE i.resource_type='items'
	AND json_extract(i.data,'$.data.itemType') NOT IN ('attachment','note','annotation')
	AND ` + store.ItemNotTrashedSQL("i"))
			if err != nil {
				return fmt.Errorf("querying collection tag usage: %w", err)
			}
			libraryRows, err := db.QueryRaw(`
SELECT i.id AS item_key, t.value AS tag_json
FROM resources i, json_each(json_extract(i.data,'$.data.tags')) AS t
WHERE i.resource_type='items'
	AND json_extract(i.data,'$.data.itemType') NOT IN ('attachment','note','annotation')
	AND ` + store.ItemNotTrashedSQL("i"))
			if err != nil {
				return fmt.Errorf("querying library tag usage: %w", err)
			}

			inventory := buildTagInventory(scopedRows, libraryRows, flagCollection)
			data, err := json.Marshal(inventory)
			if err != nil {
				return err
			}
			return printMirrorRows(cmd, flags, json.RawMessage(data), localProvenance(rawDB, "tags", "local_only"))
		},
	}
	cmd.Flags().StringVar(&flagCollection, "collection", "", "Show only tags within this collection key")

	return cmd
}

func buildTagInventory(scopedRows, libraryRows []map[string]any, collection string) []tagInventoryItem {
	libraryCounts := make(map[string]int, len(libraryRows))
	seenLibraryItems := map[struct{ tag, key string }]struct{}{}
	for _, row := range libraryRows {
		tag := tagNameFromInventoryJSON(sqlStringValue(row["tag_json"]))
		if tag == "" {
			continue
		}
		item := struct{ tag, key string }{tag, sqlStringValue(row["item_key"])}
		if _, seen := seenLibraryItems[item]; !seen {
			seenLibraryItems[item] = struct{}{}
			libraryCounts[tag]++
		}
	}

	collectionCounts := map[string]int{}
	itemCounts := map[string]int{}
	seenItems := map[struct{ tag, key string }]struct{}{}
	for _, row := range scopedRows {
		tag := tagNameFromInventoryJSON(sqlStringValue(row["tag_json"]))
		collKey := collectionKeyFromInventoryJSON(sqlStringValue(row["coll_key_json"]))
		if tag == "" {
			continue
		}
		if collection != "" && collKey != collection {
			continue
		}
		collectionCounts[tag]++
		item := struct{ tag, key string }{tag, sqlStringValue(row["item_key"])}
		if _, seen := seenItems[item]; !seen {
			seenItems[item] = struct{}{}
			itemCounts[tag]++
		}
	}

	// Unscoped, the inventory covers the library: a tag carried only by
	// unfiled items is listed with no collection use.
	if collection == "" {
		for tag := range libraryCounts {
			collectionCounts[tag] += 0
		}
	}

	out := make([]tagInventoryItem, 0, len(collectionCounts))
	for tag, count := range collectionCounts {
		libraryCount := libraryCounts[tag]
		out = append(out, tagInventoryItem{
			Tag:             tag,
			CollectionCount: count,
			LibraryCount:    libraryCount,
			CollectionOnly:  itemCounts[tag] == libraryCount,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CollectionCount != out[j].CollectionCount {
			return out[i].CollectionCount > out[j].CollectionCount
		}
		if a, b := strings.ToLower(out[i].Tag), strings.ToLower(out[j].Tag); a != b {
			return a < b
		}
		return out[i].Tag < out[j].Tag
	})
	return out
}

func tagNameFromInventoryJSON(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var obj map[string]any
	if json.Unmarshal([]byte(raw), &obj) == nil {
		return strings.TrimSpace(fmt.Sprintf("%v", obj["tag"]))
	}
	var tag string
	if json.Unmarshal([]byte(raw), &tag) == nil {
		return strings.TrimSpace(tag)
	}
	return strings.Trim(raw, `"`)
}

func collectionKeyFromInventoryJSON(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var key string
	if json.Unmarshal([]byte(raw), &key) == nil {
		return strings.TrimSpace(key)
	}
	return strings.Trim(raw, `"`)
}
