// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"zotio/internal/client"
)

// storedReplayPresent checks a journal match against the uncached desktop
// plane. A false result permits another create, so an inconclusive read must
// return an error. An unsigned save has no account ID: both permanent keys,
// their relationship and the file digest together identify it instead.
func storedReplayPresent(c *client.Client, library, parentKey, attachmentKey, md5 string) (bool, error) {
	return checkStoredPair(c, library, parentKey, attachmentKey, md5, false)
}

// Blocking a replay may err on the side of caution. Reporting success needs
// explicit library evidence even when the receipt has no numeric account ID.
func checkStoredPair(c *client.Client, library, parentKey, attachmentKey, md5 string, reconcile bool) (bool, error) {
	if library != "" && (!strings.HasPrefix(library, "users/") || !snapshotLibraryPattern.MatchString(library)) {
		return false, fmt.Errorf("invalid stored import library %q", library)
	}
	parent, err := storedReplayItem(c, parentKey)
	if err != nil || parent == nil {
		return false, err
	}
	if library != "" {
		if parent.library == "" {
			return false, fmt.Errorf("cannot confirm desktop library %s for item %s", library, parentKey)
		}
		if parent.library != library {
			return false, nil
		}
	}
	switch parent.Data.ItemType {
	case "attachment", "annotation", "note":
		return false, fmt.Errorf("unexpected stored import parent type %q for %s", parent.Data.ItemType, parentKey)
	}
	if parent.Data.ParentItem != "" {
		return false, fmt.Errorf("stored import parent %s is not a top-level item", parentKey)
	}
	child, err := storedReplayItem(c, attachmentKey)
	if err != nil || child == nil {
		return false, err
	}
	if reconcile && (parent.Library == nil || child.Library == nil || parent.library != library) {
		return false, fmt.Errorf("cannot establish the original desktop library for this pair")
	}
	if child.library != parent.library {
		return false, fmt.Errorf("desktop items %s and %s report different libraries", parentKey, attachmentKey)
	}
	data := child.Data
	if data.ItemType != "attachment" || !isZoteroObjectKey(data.ParentItem) {
		return false, fmt.Errorf("cannot confirm attachment ownership for %s", attachmentKey)
	}
	if data.ParentItem != parentKey {
		return false, nil
	}
	if data.LinkMode != "imported_url" && data.LinkMode != "imported_file" {
		return false, fmt.Errorf("cannot confirm stored attachment mode for %s", attachmentKey)
	}
	if len(data.MD5) != 32 || strings.Trim(data.MD5, "0123456789abcdefABCDEF") != "" {
		return false, fmt.Errorf("missing or invalid MD5 for stored attachment %s", attachmentKey)
	}
	return strings.EqualFold(data.MD5, md5), nil
}

type storedReplayRow struct {
	Key     string `json:"key"`
	Library *struct {
		Type string `json:"type"`
		ID   *int64 `json:"id"`
	} `json:"library"`
	Data struct {
		Key        string          `json:"key"`
		ItemType   string          `json:"itemType"`
		ParentItem string          `json:"parentItem"`
		LinkMode   string          `json:"linkMode"`
		MD5        string          `json:"md5"`
		Deleted    json.RawMessage `json:"deleted"`
	} `json:"data"`
	library string
}

// Only a 404 or a confirmed trash flag means the requested item is gone.
func storedReplayItem(c *client.Client, key string) (*storedReplayRow, error) {
	body, err := c.Get("/items/"+key, nil)
	if isNotFoundOrLag(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading stored import item %s: %w", key, err)
	}
	var row storedReplayRow
	if err := json.Unmarshal(body, &row); err != nil {
		return nil, fmt.Errorf("decoding stored import item %s: %w", key, err)
	}
	if row.Key != key || (row.Data.Key != "" && row.Data.Key != key) {
		return nil, fmt.Errorf("desktop did not return the requested item %s", key)
	}
	switch string(row.Data.Deleted) {
	case "1", "true", `"1"`:
		return nil, nil
	case "", "0", "false", `"0"`:
	default:
		return nil, fmt.Errorf("invalid trash state for stored import item %s", key)
	}
	if strings.TrimSpace(row.Data.ItemType) == "" {
		return nil, fmt.Errorf("missing item type for stored import item %s", key)
	}
	if lib := row.Library; lib != nil {
		if lib.Type != "user" || lib.ID == nil || *lib.ID < 0 {
			return nil, fmt.Errorf("invalid desktop library for stored import item %s", key)
		}
		if *lib.ID > 0 {
			row.library = "users/" + strconv.FormatInt(*lib.ID, 10)
		}
	}
	return &row, nil
}
