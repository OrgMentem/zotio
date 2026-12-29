// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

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
	if limitErr == nil && startErr == nil && (limit == 0 || limit > zoteroPageMax) &&
		isRenderedListFormat(params["format"]) && !isLocalZoteroAPI(c.Plane()) {
		return fetchRenderedListPages(ctx, c, path, params, start, limit)
	}
	// Only a plain JSON array can be walked here. The desktop API serves a
	// rendered format whole, and a one-page window is one request.
	if limitErr != nil || startErr != nil || (params["format"] != "" && params["format"] != "json") ||
		(limit > 0 && limit <= zoteroPageMax) {
		data, err := c.GetWithHeadersContext(ctx, path, params, nil)
		if err == nil && params["format"] == "csljson" && !isLocalZoteroAPI(c.Plane()) {
			if _, err := webCSLPage(data, path, start); err != nil {
				return nil, err
			}
		}
		if err == nil && (params["format"] == "" || params["format"] == "json") {
			// The caller checks JSON syntax. Check the list shape here too,
			// before null or an error object can become a successful window.
			if trimmed := bytes.TrimSpace(data); len(trimmed) == 0 || trimmed[0] != '[' {
				if err := validateJSONReadBody(data, params); err != nil {
					return nil, err
				}
				_, pageErr := decodeListPage[json.RawMessage](data, path)
				return nil, pageErr
			}
			if isTagListing(path) {
				page, pageErr := decodeListPage[json.RawMessage](data, "tag listing")
				if pageErr != nil {
					return nil, pageErr
				}
				if err := validateTagRows(page, start, nil); err != nil {
					return nil, apiErr(err)
				}
			}
		}
		return data, err
	}
	return walkLiveListPages(ctx, c, path, params, start, limit, nil)
}

// isRenderedListFormat reports a format whose records the Web API pages. keys
// and versions are not paged: an unlimited request returns all of them. bib
// ignores limit and start, so one request is all there is.
func isRenderedListFormat(format string) bool {
	switch format {
	case "", "json", "keys", "versions", "bib":
		return false
	}
	return true
}

// Like rewriteCSLJSONCiteKeys, accept an items envelope, a bare array or a
// single CSL entry. An empty items array is valid; a null array is not.
func webCSLPage(data json.RawMessage, path string, start int) ([]json.RawMessage, error) {
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '[' {
		return decodeListPage[json.RawMessage](data, path)
	}
	var page struct {
		ID    json.RawMessage   `json:"id"`
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(data, &page); err != nil {
		return nil, apiErr(fmt.Errorf("%s returned unusable csljson at start %d: %w", path, start, err))
	}
	if page.Items != nil {
		return page.Items, nil
	}
	if len(page.ID) != 0 && !bytes.Equal(page.ID, []byte("null")) {
		return []json.RawMessage{data}, nil
	}
	return nil, apiErr(fmt.Errorf("%s returned csljson without an items array at start %d", path, start))
}

// fetchRenderedListPages reads a rendered listing (bibtex, ris, csljson, ...)
// from the Web API, which returns 25 records unless asked for more and at most
// 100. The body is opaque, so Total-Results is the only evidence of what a page
// leaves out. Formats whose records stand alone are joined page by page; a
// format that is one document (atom, rdf, ...) cannot be joined, so a listing
// that does not fit one request is refused instead of printed cut off.
func fetchRenderedListPages(ctx context.Context, c *client.Client, path string, params map[string]string, start, limit int) (json.RawMessage, error) {
	format := params["format"]
	var (
		text         bytes.Buffer
		cslItems     = []json.RawMessage{}
		citekeys     = map[string]bool{}
		total        int
		firstVersion pageVersion
		pageParams   = make(map[string]string, len(params)+2)
		offset, end  = start, 0
	)
	for key, value := range params {
		pageParams[key] = value
	}
	for {
		want := zoteroPageMax
		if offset != start && limit > 0 {
			want = min(want, end-offset)
		}
		pageParams["start"], pageParams["limit"] = strconv.Itoa(offset), strconv.Itoa(want)
		data, headers, err := c.GetWithResponseHeadersContext(ctx, path, pageParams)
		if err != nil {
			return nil, err
		}
		pageTotal, present, err := parseTotalResults(headers.Get("Total-Results"))
		if err != nil {
			return nil, apiErr(fmt.Errorf("%s: %w", path, err))
		}
		if offset == start {
			total = pageTotal
			end = total
			if limit > 0 && limit < total-start {
				end = start + limit
			}
		} else if !present || pageTotal != total {
			return nil, apiErr(fmt.Errorf("%s changed while its pages were read (%d records, then %d); run the command again", path, total, pageTotal))
		}
		if err := firstVersion.check(path, headers.Get("Last-Modified-Version")); err != nil {
			return nil, err
		}
		var items []json.RawMessage
		if format == "csljson" {
			items, err = webCSLPage(data, path, offset)
			if err != nil {
				return nil, err
			}
		}
		if offset == start && (!present || end-start <= want) {
			return data, nil
		}
		switch format {
		case "csljson":
			cslItems = append(cslItems, items...)
		case "bibtex", "biblatex", "ris", "refer", "wikipedia", "coins":
			page := strings.TrimSpace(string(data))
			if format == "bibtex" || format == "biblatex" {
				// Zotero keeps citation keys unique within one response only.
				page = strings.TrimSpace(deduplicateBibTeXCitationKeys(page, citekeys))
			}
			if page != "" {
				if text.Len() > 0 {
					text.WriteString("\n\n")
				}
				text.WriteString(page)
			}
		default:
			return nil, usageErr(fmt.Errorf("--format %s is one document of at most %d records per request, and %d match; read it in parts with --limit (1-%d) and --start", format, zoteroPageMax, end-start, zoteroPageMax))
		}
		if want >= end-offset {
			break
		}
		offset += want
	}
	if format == "csljson" {
		return json.Marshal(map[string][]json.RawMessage{"items": cslItems})
	}
	text.WriteByte('\n')
	return text.Bytes(), nil
}

// Zotero 10 starts its local change counter at zero (ADR 0007).
type pageVersion struct {
	value    int
	reported bool
}

func readPageVersion(header string) pageVersion {
	n, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil {
		return pageVersion{}
	}
	return pageVersion{value: n, reported: true}
}

func (first *pageVersion) check(path, header string) error {
	next := readPageVersion(header)
	if !first.reported {
		*first = next
	} else if next.reported && first.value != next.value {
		return preconditionErr(fmt.Errorf("%s changed while its pages were read (Last-Modified-Version %d, then %d); run the command again", path, first.value, next.value))
	}
	return nil
}

// A client-side filter limits matches, not rows fetched from the server.
func walkLiveListPages(ctx context.Context, c *client.Client, path string, params map[string]string, start, limit int, match func(json.RawMessage) bool) (json.RawMessage, error) {
	var (
		rows         []json.RawMessage
		first        json.RawMessage
		prev         []byte
		totals       pageTotals
		tags         = isTagListing(path)
		tagWalk      *zeroTotalTagWalk
		offset       = start
		natural      bool
		firstVersion pageVersion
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
			if err == nil {
				err = firstVersion.check(path, resp.headers.Get("Last-Modified-Version"))
			}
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
