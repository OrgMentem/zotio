// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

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

// readByKey reads one batch of at most keyedReadBatchSize keys and returns the
// rows of those keys. A key without a row is gone.
//
// The Web API returns exactly the requested objects, so any other row proves
// the response is not an answer to the request. The desktop API also returns
// the children of a requested item, and ignores collectionKey and searchKey:
// it then lists the whole resource, which is complete only without a limit
// (the desktop has no default one).
func readByKey(ctx context.Context, c syncHTTPClient, path, keyParam, storeResource string, keys []string) ([]json.RawMessage, error) {
	params := map[string]string{keyParam: strings.Join(keys, ",")}
	desktop := isLocalZoteroAPI(c.Plane())
	if !desktop {
		params["limit"] = strconv.Itoa(keyedReadBatchSize)
	}
	data, _, err := c.GetWithVersionContext(ctx, path, params)
	if err != nil {
		return nil, fmt.Errorf("GET %s?%s=…: %w", path, keyParam, err)
	}
	rows, err := decodeListPage[json.RawMessage](data, "keyed read of unseen keys")
	if err != nil {
		return nil, err
	}
	requested := rows[:0]
	for _, raw := range rows {
		key := pendingWriteID(storeResource, raw)
		switch {
		case key != "" && slices.Contains(keys, key):
			requested = append(requested, raw)
		case key == "" || !desktop:
			return nil, fmt.Errorf("GET %s?%s=… returned object %q that was not requested", path, keyParam, key)
		}
	}
	return requested, nil
}

// storeUnseenKeys fetches by key the listed objects the walk did not see and
// stores them as pages. A key the keyed read no longer returns was removed
// after the listing, which is not a failure.
func storeUnseenKeys(ctx context.Context, c syncHTTPClient, db *store.Store, resource, path string, unseen []string) (int, error) {
	keyParam := listingKeyParam(resource)
	storeResource := canonicalStoreResource(resource)
	total := 0
	for chunk := range slices.Chunk(unseen, keyedReadBatchSize) {
		rows, err := readByKey(ctx, c, path, keyParam, storeResource, chunk)
		if err != nil {
			return total, err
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
