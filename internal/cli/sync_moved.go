// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"

	"zotio/internal/store"
)

// A paged walk whose listing version moved, or was never reported, did not
// read one snapshot. A removal before a page boundary shifts an unchanged
// object into a page already read, and an insertion keeps Total-Results equal.
// The checkpoint would then pass that object for good, so it may advance only
// after every key of one complete key listing was read.

// listingKeyParam names the keyed-read parameter of a paged resource, or ""
// for a resource that has none.
func listingKeyParam(resource string) string {
	switch canonicalStoreResource(resource) {
	case "items", "items-trash":
		return "itemKey"
	case "collections":
		return "collectionKey"
	case "searches":
		return "searchKey"
	}
	return ""
}

// sinceHeaderClient applies a walk's since filter to its key listing.
type sinceHeaderClient struct {
	syncHeaderHTTPClient
	since int
}

func (c sinceHeaderClient) GetWithHeaderContext(ctx context.Context, path string, params map[string]string, header string) (json.RawMessage, string, error) {
	if c.since > 0 {
		params[determineSinceParam()] = strconv.Itoa(c.since)
	}
	return c.syncHeaderHTTPClient.GetWithHeaderContext(ctx, path, params, header)
}

// readListedKeys reads the complete key listing of path under the walk's since
// filter. The map is nil exactly when err is not.
func readListedKeys(ctx context.Context, c syncHTTPClient, path string, since int) (map[string]bool, error) {
	headerClient, ok := c.(syncHeaderHTTPClient)
	if !ok {
		return nil, errors.New("reading a key listing requires Total-Results support")
	}
	return readPlaneKeySet(ctx, sinceHeaderClient{headerClient, since}, path)
}

// unseenKeys returns the listed keys the walk did not report.
func unseenKeys(listed, seen map[string]bool) []string {
	var unseen []string
	for key := range listed {
		if !seen[key] {
			unseen = append(unseen, key)
		}
	}
	slices.Sort(unseen)
	return unseen
}

// storeUnseenKeys fetches by key the listed objects the walk did not see and
// stores them as pages. A key the plane no longer holds, or an item that left
// this listing for the trash or came back from it, moved after the listing: its
// version is above the checkpoint, so the next pass reads it.
//
// The desktop's trash listing is the exception: it also names the unflagged
// children of trashed items, so there the listing, not the object's flag, says
// what is in the trash.
func storeUnseenKeys(ctx context.Context, c syncHTTPClient, db *store.Store, resource, path string, unseen []string) (int, error) {
	storeResource := canonicalStoreResource(resource)
	items := storeResource == "items" || storeResource == "items-trash"
	var extra map[string]string
	if items {
		// One object lives at /items/KEY whichever listing named it.
		path, extra = "/items", map[string]string{"includeTrashed": "1"}
	}
	flagDecides := items && (storeResource != "items-trash" || !isLocalZoteroAPI(c.Plane()))
	total := 0
	for chunk := range slices.Chunk(unseen, keyedReadBatchSize) {
		found, err := readByKey(ctx, c, path, listingKeyParam(resource), extra, chunk, 0)
		if err != nil {
			return total, err
		}
		rows := make([]json.RawMessage, 0, len(found))
		for _, key := range chunk {
			raw, ok := found[key]
			if !ok || flagDecides && planeItemTrashed(raw) != (storeResource == "items-trash") {
				continue
			}
			rows = append(rows, raw)
		}
		if len(rows) == 0 {
			continue
		}
		stored, _, err := upsertResourceBatch(ctx, db, resource, rows)
		total += stored
		if err != nil {
			return total, err
		}
	}
	return total, nil
}
