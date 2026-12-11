// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"zotio/internal/client"
)

// resolveListRead is resolveRead for a list command that documents `--limit 0`
// as "no limit". Zotero serves one page per request (25 rows by default, 100 at
// most), so a single read would print a partial list as the authoritative
// answer. On the live plane a request that asks for everything (limit 0 or
// absent) or for more than one page (limit above 100) therefore walks pages
// from the requested start offset; a window of 1..100 rows stays one request.
// The local mirror is unaffected: it already honors limit 0.
func resolveListRead(ctx context.Context, c *client.Client, flags *rootFlags, resourceType string, isList bool, path string, params map[string]string) (json.RawMessage, DataProvenance, error) {
	return resolveReadViaClient(ctx, c, flags, resourceType, isList, path, params, func() (json.RawMessage, error) {
		return fetchLiveListPages(ctx, c, path, params)
	})
}

// fetchLiveListPages reads path page by page with limit=zoteroPageMax and
// advancing start offsets until a short page, then returns the rows as one
// JSON array. params carries the caller's filters plus an optional --limit and
// --start.
//
// A page that is null or not an array is an error, never the end of the list.
// A usable Total-Results must agree with the rows received. Web tag listings
// that contradict their zero total must confirm the end at a stable version.
func fetchLiveListPages(ctx context.Context, c *client.Client, path string, params map[string]string) (json.RawMessage, error) {
	limit, limitErr := strconv.Atoi(params["limit"])
	if params["limit"] == "" {
		limit, limitErr = 0, nil
	}
	start, startErr := strconv.Atoi(params["start"])
	if params["start"] == "" {
		start, startErr = 0, nil
	}
	// Only a plain JSON array can be walked: other export formats return an
	// opaque document or an object. A one-page window is one request.
	if limitErr != nil || startErr != nil || (params["format"] != "" && params["format"] != "json") ||
		(limit > 0 && limit <= zoteroPageMax) {
		data, err := c.GetWithHeadersContext(ctx, path, params, nil)
		if err == nil && isTagListing(path) && (params["format"] == "" || params["format"] == "json") {
			page, pageErr := decodeListPage[json.RawMessage](data, "tag listing")
			if pageErr != nil {
				return nil, pageErr
			}
			if err := validateTagRows(page, start, nil); err != nil {
				return nil, apiErr(err)
			}
		}
		return data, err
	}
	return walkLiveListPages(ctx, c, path, params, start, limit, nil)
}

// A client-side filter limits matches, not rows fetched from the server.
func walkLiveListPages(ctx context.Context, c *client.Client, path string, params map[string]string, start, limit int, match func(json.RawMessage) bool) (json.RawMessage, error) {
	var (
		rows    []json.RawMessage
		first   json.RawMessage
		prev    []byte
		totals  pageTotals
		tags    = isTagListing(path)
		tagWalk *zeroTotalTagWalk
		offset  = start
		natural bool
	)
	end := 0
	if limit > 0 && match == nil {
		end = start + limit
	}
	read := newOffsetReadahead(ctx, c.Plane(), path, end, func(ctx context.Context, params map[string]string) livePage {
		body, headers, err := c.GetWithResponseHeadersContext(ctx, path, params)
		return livePageFromHeaders(body, headers, err)
	})
	defer read.close()
	for pages := 0; ; pages++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		want := zoteroPageMax
		if limit > 0 && match == nil {
			if remaining := limit - len(rows); remaining < want {
				want = remaining
			}
		}
		pageParams := make(map[string]string, len(params)+2)
		for key, value := range params {
			pageParams[key] = value
		}
		pageParams["start"] = strconv.Itoa(offset)
		pageParams["limit"] = strconv.Itoa(want)

		var data json.RawMessage
		var totalHeader string
		var version int
		var err error
		if tags {
			data, version, totalHeader, err = c.GetWithVersionAndHeaderContext(ctx, path, pageParams, "Total-Results")
		} else {
			resp := read.get(pageParams)
			data, err = resp.body, resp.err
			totalHeader = resp.total
		}
		if err != nil {
			return nil, err
		}
		// Same fixed, body-free error every other live read reports.
		if err := validateJSONReadBody(data, params); err != nil {
			return nil, err
		}
		if tagWalk == nil && repeatedPage(prev, data) {
			return nil, apiErr(fmt.Errorf("pagination for %s ignored start %d", path, offset))
		}
		page, err := decodeListPage[json.RawMessage](data, fmt.Sprintf("%s page at start %d", path, offset))
		if err != nil {
			return nil, err
		}
		if pages == 0 {
			first = data
			if tags && zeroTagTotal(totalHeader) && (len(page) > 0 || !isLocalZoteroAPI(c.Plane())) {
				tagWalk = &zeroTotalTagWalk{version: version, seen: make(map[string]json.RawMessage)}
			}
		}
		if tagWalk != nil {
			done, err := tagWalk.observe(totalHeader, version, offset, want, page)
			if err != nil {
				return nil, degradedErr(fmt.Errorf("%s: %w", path, err))
			}
			if done {
				break
			}
		} else {
			// Desktop clamps a first offset past the end to a valid empty window.
			if pages == 0 && len(page) == 0 {
				if total, present, terr := parseTotalResults(totalHeader); terr == nil && present && offset >= total {
					return json.RawMessage("[]"), nil
				}
			}
			if err := totals.observe(totalHeader, offset, len(page)); err != nil {
				return nil, apiErr(fmt.Errorf("%s page at start %d: %w", path, offset, err))
			}
			if tags {
				if err := validateTagRows(page, offset, nil); err != nil {
					return nil, apiErr(err)
				}
			}
		}
		prev = data
		if match == nil {
			rows = append(rows, page...)
		} else {
			for _, row := range page {
				if match(row) {
					rows = append(rows, row)
					if limit > 0 && len(rows) == limit {
						return json.Marshal(rows)
					}
				}
			}
		}
		offset += len(page)
		if tagWalk == nil && len(page) < want {
			natural = true
			break
		}
		if limit > 0 && len(rows) >= limit {
			break
		}
	}
	if natural {
		if err := totals.finish(offset); err != nil {
			return nil, apiErr(fmt.Errorf("%s: %w", path, err))
		}
	}
	if len(rows) == 0 {
		return json.RawMessage("[]"), nil
	}
	// Reuse the bytes only when they contain the entire result, not a prefix.
	if tagWalk == nil && match == nil && len(rows) < zoteroPageMax && first != nil {
		return first, nil
	}
	return json.Marshal(rows)
}
