// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"zotio/internal/client"
)

func snapshotWriteTarget(flags *rootFlags) (*client.Client, string, error) {
	cfg, err := flags.loadConfig()
	if err != nil {
		return nil, "", err
	}
	if cfg.AuthHeader() == "" {
		return nil, "", preconditionErr(errMissingWriteKey)
	}
	c, err := flags.newWriteClient()
	if err != nil {
		return nil, "", err
	}
	if isLocalZoteroAPI(c.BaseURL) {
		return nil, "", preconditionErr(fmt.Errorf("import snapshot could not resolve a Web API target library"))
	}
	kind, id, _ := baseURLLibraryPrefix(c.BaseURL)
	identity := kind + "/" + id
	if !snapshotLibraryPattern.MatchString(identity) {
		return nil, "", usageErr(fmt.Errorf("import snapshot needs one concrete Web API base ending in /users/<id> or /groups/<id>"))
	}
	c.NoCache = true
	return c, identity, nil
}

func readSnapshotTarget(c *client.Client, flags *rootFlags, target string, archive snapshotArchive, graph snapshotGraph) (snapshotArchive, error) {
	needCollections := len(archive.collections) > 0
	keys := make(map[string]struct{}, len(archive.items))
	for key, item := range archive.items {
		if graph.excluded[snapshotRef{"items", key}] != "" {
			continue
		}
		keys[key] = struct{}{}
		if parent := stringFromMap(item.data, "parentItem"); parent != "" {
			keys[parent] = struct{}{}
		}
		if memberships, _ := item.data["collections"].([]any); len(memberships) > 0 {
			needCollections = true
		}
	}
	for ref, parents := range graph.parents {
		if ref.resource != "searches" {
			continue
		}
		for _, parent := range parents {
			needCollections = needCollections || parent.resource == "collections"
		}
	}
	itemKeys := slices.Sorted(maps.Keys(keys))
	const maxRestarts = 2
	var err error
	for attempt := 0; attempt <= maxRestarts; attempt++ {
		var state snapshotArchive
		state, err = readSnapshotTargetOnce(c, flags, target, itemKeys, needCollections, len(archive.searches) > 0)
		if !errors.Is(err, errSnapshotTargetGeneration) {
			return state, err
		}
		if c.Context().Err() != nil {
			return snapshotArchive{}, c.Context().Err()
		}
	}
	return snapshotArchive{}, preconditionErr(fmt.Errorf("%w; wait for the target library to settle and re-run the preview", err))
}

var errSnapshotTargetGeneration = errors.New("cannot verify one target library version")

func readSnapshotTargetOnce(c *client.Client, flags *rootFlags, target string, keys []string, needCollections, needSearches bool) (snapshotArchive, error) {
	var state snapshotArchive
	generation := -1
	read := func(resource string) livePageFetch {
		return func(ctx context.Context, params map[string]string) livePage {
			data, headers, err := c.GetWithResponseHeadersContext(ctx, "/"+resource, params)
			return livePageFromHeaders(data, headers, err)
		}
	}
	if needCollections {
		state.collections = make(map[string]snapshotRecord)
		collections := newOffsetReadahead(c.Context(), c.Plane(), "/collections", 0, read("collections"))
		defer collections.close()
		if err := readSnapshotTargetPages(collections, flags, target, "collections", 100, nil, state.collections, &generation); err != nil {
			return state, err
		}
	}
	state.items = make(map[string]snapshotRecord, len(keys))
	// includeTrashed keeps active and trashed items in the same keyed read.
	// Later chunks are read ahead; each still reaches the version check below.
	chunk := func(i int) []string {
		return keys[i*zoteroBatchWriteMax : min((i+1)*zoteroBatchWriteMax, len(keys))]
	}
	chunks := (len(keys) + zoteroBatchWriteMax - 1) / zoteroBatchWriteMax
	items := newListReadahead(c.Context(), c.Plane(), chunks, func(i int) map[string]string {
		params := snapshotTargetParams(len(chunk(i)), chunk(i))
		params["start"] = "0"
		return params
	}, read("items"))
	defer items.close()
	for i := range chunks {
		batch := chunk(i)
		if err := readSnapshotTargetPages(items, flags, target, "items", len(batch), batch, state.items, &generation); err != nil {
			return state, err
		}
	}
	if needSearches {
		state.searches = make(map[string]snapshotRecord)
		searches := newOffsetReadahead(c.Context(), c.Plane(), "/searches", 0, read("searches"))
		defer searches.close()
		if err := readSnapshotTargetPages(searches, flags, target, "searches", 100, nil, state.searches, &generation); err != nil {
			return state, err
		}
	}
	return state, nil
}

// Page by offset rather than following a Link URL. A keyed item query must
// never see a key from another chunk. Repeated keys or shifting totals make
// the planning read unusable instead of silently turning rows into creates.
func readSnapshotTargetPages(read *pageReadahead, flags *rootFlags, target, resource string, limit int, keys []string, records map[string]snapshotRecord, generation *int) error {
	params := snapshotTargetParams(limit, keys)
	var totals pageTotals
	for start := 0; ; {
		params["start"] = strconv.Itoa(start)
		resp := read.get(params)
		data, headers, err := resp.body, resp.headers, resp.err
		if err != nil {
			return classifyAPIError(err, flags)
		}
		version, versionErr := strconv.Atoi(strings.TrimSpace(headers.Get("Last-Modified-Version")))
		if versionErr != nil || version < 0 {
			return fmt.Errorf("%w: %s %s page at offset %d has no valid Last-Modified-Version", errSnapshotTargetGeneration, target, resource, start)
		}
		if *generation < 0 {
			*generation = version
		} else if version != *generation {
			return fmt.Errorf("%w: %s %s page at offset %d reports version %d, expected %d", errSnapshotTargetGeneration, target, resource, start, version, *generation)
		}
		var rows []json.RawMessage
		if err := json.Unmarshal(data, &rows); err != nil || rows == nil || len(rows) > limit {
			return apiErr(fmt.Errorf("target %s %s page at offset %d is not a valid list of at most %d records", target, resource, start, limit))
		}
		if err := totals.observe(headers.Get("Total-Results"), start, len(rows)); err != nil {
			return apiErr(fmt.Errorf("target %s %s: %w", target, resource, err))
		}
		if !totals.verified() {
			return apiErr(fmt.Errorf("target %s %s page at offset %d is missing Total-Results", target, resource, start))
		}
		if keys != nil && (totals.total > len(keys) || start+len(rows) > len(keys)) {
			return apiErr(fmt.Errorf("target %s returned more items than the requested key set", target))
		}
		if keys != nil && len(rows) != totals.total {
			return apiErr(fmt.Errorf("target %s itemKey batch returned %d rows but Total-Results is %d", target, len(rows), totals.total))
		}
		for _, row := range rows {
			record, identity, err := decodeSnapshotRecord(resource, row, false)
			if err != nil {
				return apiErr(fmt.Errorf("target %s: %w", target, err))
			}
			if identity != "" && identity != target {
				return apiErr(fmt.Errorf("target %s returned %s %s from %s", target, resource, record.key, identity))
			}
			if keys != nil {
				if _, found := slices.BinarySearch(keys, record.key); !found {
					return apiErr(fmt.Errorf("target %s returned unrequested item %s", target, record.key))
				}
			}
			if _, seen := records[record.key]; seen {
				return apiErr(fmt.Errorf("target %s returned duplicate %s key %s", target, resource, record.key))
			}
			records[record.key] = record
		}
		start += len(rows)
		nextLink := strings.Contains(headers.Get("Link"), `rel="next"`)
		if nextLink && (keys != nil || start == totals.total || len(rows) == 0) {
			return apiErr(fmt.Errorf("target %s %s next link contradicts Total-Results at offset %d", target, resource, start))
		}
		if len(rows) == 0 || start == totals.total {
			if err := totals.finish(start); err != nil {
				return apiErr(fmt.Errorf("target %s %s: %w", target, resource, err))
			}
			return nil
		}
	}
}

func snapshotTargetParams(limit int, keys []string) map[string]string {
	params := map[string]string{"limit": strconv.Itoa(limit), "include": "data"}
	if keys != nil {
		params["itemKey"] = strings.Join(keys, ",")
		params["includeTrashed"] = "1"
	}
	return params
}
