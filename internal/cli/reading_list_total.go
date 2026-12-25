// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"zotio/internal/client"
)

// resolveReadingQueue reads at most limit queue rows (0 = no limit) and the
// size of the whole queue. params must not carry the limit: only the live
// request gets it, so a mirror read returns the whole queue, which is counted
// here and then cut. The size is nil when the server does not report a usable
// one.
func resolveReadingQueue(ctx context.Context, c *client.Client, flags *rootFlags, params map[string]string, limit int) ([]map[string]any, *int, DataProvenance, error) {
	liveParams := make(map[string]string, len(params)+1)
	for key, value := range params {
		liveParams[key] = value
	}
	if limit > 0 {
		liveParams["limit"] = fmt.Sprintf("%d", limit)
	}
	var totalHeader string
	data, prov, err := resolveReadViaClient(ctx, c, flags, "items", true, "/items", params, func() (json.RawMessage, error) {
		if limit == 0 || limit > zoteroPageMax {
			return fetchLiveListPages(ctx, c, "/items", liveParams)
		}
		// Uncached: the response cache does not keep headers.
		body, header, err := c.GetWithHeaderContext(ctx, "/items", liveParams, "Total-Results")
		totalHeader = header
		return body, err
	})
	if err != nil {
		return nil, nil, DataProvenance{}, classifyAPIError(err, flags)
	}
	items, err := decodeZoteroItems(data)
	if err != nil {
		return nil, nil, DataProvenance{}, fmt.Errorf("parsing reading queue: %w", err)
	}
	if prov.Source == "local" {
		total := len(items)
		if limit > 0 && total > limit {
			items = items[:limit]
		}
		return items, &total, prov, nil
	}
	if totalHeader == "" {
		if limit == 0 || len(items) < limit {
			total := len(items) // the rows ran out, so they are the whole queue
			return items, &total, prov, nil
		}
		if limit > zoteroPageMax {
			// The page walk does not return the header, so ask for it. Like an
			// unusable header, a failure here only leaves the size unknown.
			liveParams["limit"] = "1"
			_, totalHeader, _ = c.GetWithHeaderContext(ctx, "/items", liveParams, "Total-Results")
		}
	}
	// A size below the rows received is wrong and is not reported.
	total, present, err := parseTotalResults(totalHeader)
	if err != nil || !present || total < len(items) {
		return items, nil, prov, nil
	}
	return items, &total, prov, nil
}

// readingQueueSize words the row count of the table header: "5 items" for the
// whole queue, "20 of 200 items" for a part of it.
func readingQueueSize(count int, total *int) string {
	switch {
	case total == nil:
		return fmt.Sprintf("%d items shown, total unknown", count)
	case *total > count:
		return fmt.Sprintf("%d of %d items", count, *total)
	}
	return fmt.Sprintf("%d items", count)
}
