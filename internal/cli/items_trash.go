// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"time"

	"zotio/internal/client"

	"github.com/spf13/cobra"
)

func newItemsTrashCmd(flags *rootFlags) *cobra.Command {
	var flagLimit, flagStart int

	cmd := &cobra.Command{
		Use:         "trash",
		Short:       "List items in the trash",
		Example:     "  zotio items trash",
		Annotations: map[string]string{"zotio:endpoint": "items.trash", "zotio:method": "GET", "zotio:path": "/items/trash", "mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateLimitFlag("--limit", flagLimit); err != nil {
				return err
			}
			c, err := flags.newClient()
			if err != nil {
				return err
			}

			path := "/items/trash"
			var data json.RawMessage
			var prov DataProvenance
			if flags.dataSource == "local" {
				params := map[string]string{}
				if flagLimit != 0 {
					params["limit"] = fmt.Sprintf("%v", flagLimit)
				}
				if flagStart != 0 {
					params["start"] = fmt.Sprintf("%v", flagStart)
				}
				var readErr error
				data, prov, readErr = resolveRead(cmd.Context(), c, flags, "items-trash", true, path, params, nil)
				if readErr != nil {
					return classifyAPIError(readErr, flags)
				}
				// Local reads already paginate via QueryTrash; this only honors a
				// limit the API accepted but ignored (idempotent when honored).
				data = truncateJSONArray(data, flagLimit)
			} else {
				// Non-local: Zotero Web API defaults `limit` to 25 and caps at 100
				// (basics#sorting_and_pagination). An omitted limit is NOT unbounded.
				// Page explicitly with limit=100 and incrementing start before the
				// union. GetWithHeadersContext discards Link headers, so we terminate
				// on a short page and guard with a bounded iteration count plus a
				// no-progress check.
				ctx := cmd.Context()
				var fetchErr error
				data, prov, fetchErr = fetchAllLiveTrash(ctx, c, flags, path)
				if fetchErr != nil {
					return fetchErr
				}
				// The union is auto mode's self-healing answer for the
				// write-through window. Only an explicit --data-source live opts
				// out: resolveRead defines that mode as "the API only", so
				// merging mirror rows there returned trashed items the plane
				// never reported. An empty value is auto, matching resolveRead.
				if flags.dataSource == "live" {
					data = sortAndPaginateTrash(data, flagStart, flagLimit)
				} else {
					data, prov = unionMirroredTrash(ctx, cmd, flags, data, prov, flagStart, flagLimit)
				}
			}
			// Print provenance to stderr for human-facing output
			printProvenance(cmd, countResultItems(data), prov)
			// For JSON output, wrap with provenance envelope before passing through flags.
			// --select wins over --compact when both are set; --compact only runs when
			// no explicit fields were requested.
			if wantsJSONEnvelope(cmd.OutOrStdout(), flags) {
				if flags.quiet {
					return nil
				}
				filtered, err := applyFieldFlags(data, flags)
				if err != nil {
					return err
				}
				wrapped, wrapErr := wrapWithProvenance(filtered, prov)
				if wrapErr != nil {
					return wrapErr
				}
				return printOutput(cmd.OutOrStdout(), wrapped, true)
			}
			// For all other output modes (table, csv, plain, quiet), use the standard pipeline
			if wantsHumanTable(cmd.OutOrStdout(), flags) {
				var items []map[string]any
				if json.Unmarshal(data, &items) == nil && len(items) > 0 {
					if err := printAutoTable(cmd.OutOrStdout(), items); err != nil {
						return err
					}
					printListNarrowHint(cmd, len(items))
					return nil
				}
			}
			return printOutputWithFlags(cmd.OutOrStdout(), data, flags)
		},
	}
	cmd.Flags().IntVar(&flagLimit, "limit", 0, "Maximum number of items to return (0 = no limit)")
	cmd.Flags().IntVar(&flagStart, "start", 0, "Pagination offset (zero-based)")
	cmd.AddCommand(newItemsTrashEmptyCmd(flags))

	return cmd
}

// fetchAllLiveTrash is the display read. An unreachable first page may fall
// back to the mirror, but a later failure must not replace a partial live read.
func fetchAllLiveTrash(ctx context.Context, c *client.Client, flags *rootFlags, path string) (json.RawMessage, DataProvenance, error) {
	entries, firstPageReadFailed, err := fetchTrashPages(ctx, c, path)
	if err != nil {
		if firstPageReadFailed && flags.dataSource == "auto" && isNetworkError(err) {
			data, prov, fallbackErr := resolveLocal(ctx, "items-trash", true, path, map[string]string{}, "api_unreachable")
			if fallbackErr == nil {
				return data, attachFreshness(prov, flags), nil
			}
		}
		return nil, DataProvenance{}, classifyAPIError(err, flags)
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return nil, DataProvenance{}, err
	}
	prov := attachFreshness(DataProvenance{Source: "live"}, flags)
	if len(entries) > 0 && !flags.dryRun {
		writeThroughCacheForPath(ctx, c, "items-trash", path, data)
	}
	return data, prov, nil
}

// fetchTrashPages pages /items/trash with limit=100 until a short page.
// Neither a repeated page nor an unbounded number of pages can hang the walk.
func fetchTrashPages(ctx context.Context, c *client.Client, path string) (entries []json.RawMessage, firstPageReadFailed bool, err error) {
	const maxTrashPages = 500 // 50k rows; trash never approaches this
	seen := make(map[string]bool, zoteroPageMax)
	all := []json.RawMessage{}
	var totals pageTotals
	var firstVersion int
	for page := 0; ; page++ {
		start := page * zoteroPageMax
		params := map[string]string{
			"limit": strconv.Itoa(zoteroPageMax),
			"start": strconv.Itoa(start),
		}
		var pageData json.RawMessage
		var version int
		var total string
		if c.NoCache {
			// A permanent delete needs a complete selection from one snapshot.
			pageData, version, total, err = c.GetWithVersionAndHeaderContext(ctx, path, params, "Total-Results")
		} else {
			pageData, err = c.GetWithHeadersContext(ctx, path, params, nil)
		}
		if err != nil {
			return nil, page == 0, err
		}
		if err := validateJSONReadBody(pageData, params); err != nil {
			return nil, false, err
		}
		pageItems, err := decodeListPage[json.RawMessage](pageData, fmt.Sprintf("trash page at start %d", start))
		if err != nil {
			return nil, false, err
		}
		if page == 0 {
			firstVersion = version
		} else if version != firstVersion {
			return nil, false, preconditionErr(fmt.Errorf("the library changed while reading the trash; try again"))
		}
		if err := totals.observe(total, start, len(pageItems)); err != nil {
			return nil, false, err
		}
		if page == maxTrashPages && len(pageItems) > 0 {
			return nil, false, fmt.Errorf("trash listing exceeds %d items", maxTrashPages*zoteroPageMax)
		}
		for _, entry := range pageItems {
			key := jsonStringField(entry, "key")
			if key == "" || seen[key] {
				return nil, false, fmt.Errorf("trash page at start %d has a missing or repeated item key %q", start, key)
			}
			seen[key] = true
			all = append(all, entry)
		}
		if len(pageItems) < zoteroPageMax || totals.known && len(all) == totals.total {
			return all, false, totals.finish(len(all))
		}
	}
}

// unionMirroredTrash appends items the local mirror lists as trashed but the read
// plane has not reported yet, de-duplicated by key.
//
// Neither source alone is right: the read plane (the Zotero desktop local API)
// only learns about a trash once Zotero syncs it down from zotero.org, and the
// mirror only knows what the last sync or a write-through recorded. The union is
// the honest answer, and it self-heals as the read plane catches up. Only rows
// zotio's own writes recorded qualify: a row the read plane reported before and
// omits now was restored or purged there since the last sync.
//
// Best-effort: an unreadable mirror leaves the live result untouched. The merged
// view is sorted by dateModified descending (Zotero trash order) with key as a
// stable tie-breaker; rows with missing or unparseable dateModified sort last
// deterministically. Pagination (start/limit) is applied AFTER the merge and sort
// so a short live terminal page is not padded with out-of-page mirror rows.
func unionMirroredTrash(ctx context.Context, cmd *cobra.Command, flags *rootFlags, live json.RawMessage, prov DataProvenance, start, limit int) (json.RawMessage, DataProvenance) {
	var liveItems []json.RawMessage
	if err := json.Unmarshal(live, &liveItems); err != nil {
		// Not a list (an error envelope, say); nothing to union.
		return live, prov
	}
	seen := make(map[string]bool, len(liveItems))
	for _, entry := range liveItems {
		if key := jsonStringField(entry, "key"); key != "" {
			seen[key] = true
		}
	}

	mirrored, _, err := resolveLocal(ctx, "items-trash", true, "/items/trash", map[string]string{}, "trash_reconciliation")
	if err != nil {
		// No mirror — still sort and paginate the live set so ordering and
		// missing-date handling are consistent even without a union.
		return sortAndPaginateTrash(live, start, limit), prov
	}
	var mirroredItems []json.RawMessage
	if err := json.Unmarshal(mirrored, &mirroredItems); err != nil {
		return sortAndPaginateTrash(live, start, limit), prov
	}

	added := 0
	for _, entry := range mirroredItems {
		key := jsonStringField(entry, "key")
		if key == "" || seen[key] || trashRowFromReadPlane(entry) {
			continue
		}
		seen[key] = true
		liveItems = append(liveItems, entry)
		added++
	}
	// Deterministic Zotero order: dateModified descending, missing/invalid last,
	// key ascending as stable tie-breaker.
	liveItems = sortTrashItems(liveItems)
	liveItems = paginateTrashItems(liveItems, start, limit)
	if added == 0 {
		// No new rows — but the live set has been reconciled (sorted and
		// paginated) so callers still see the correct ordered page.
		merged, err := json.Marshal(liveItems)
		if err != nil {
			return live, prov
		}
		return merged, prov
	}
	merged, err := json.Marshal(liveItems)
	if err != nil {
		return live, prov
	}
	fmt.Fprintf(cmd.ErrOrStderr(),
		"note: %d trashed item(s) came from the local mirror; the Zotero read API has not caught up with them yet\n", added)
	prov.Source = "live+local"
	return merged, prov
}

// trashRowFromReadPlane reports whether a mirrored trash row is a copy of what
// an API listing returned: its own deleted flag and a version. A write-through
// row lacks one of them: mirrorTrashedItem copies the pre-trash item, which has
// no deleted flag, and a merge read-back has its version dropped.
func trashRowFromReadPlane(raw json.RawMessage) bool {
	var item map[string]any
	if json.Unmarshal(raw, &item) != nil {
		return false
	}
	data, _ := item["data"].(map[string]any)
	return trashEntryVersion(raw) != 0 && (deletedFlagTruthy(data["deleted"]) || deletedFlagTruthy(item["deleted"]))
}

// sortAndPaginateTrash applies the trash ordering and page window to a live
// result that is not being unioned with the mirror, so an explicit
// --data-source live sees the same ordering contract as auto mode. A payload
// that does not decode as a JSON array (an error envelope, say) is returned
// untouched. A literal `null` DOES decode, as a nil slice, and is normalized to
// `[]` — deliberately, because unionMirroredTrash coerces it the same way, and
// auto and live must not disagree about the shape of an empty trash.
func sortAndPaginateTrash(live json.RawMessage, start, limit int) json.RawMessage {
	var items []json.RawMessage
	if err := json.Unmarshal(live, &items); err != nil {
		return live
	}
	items = paginateTrashItems(sortTrashItems(items), start, limit)
	data, err := json.Marshal(items)
	if err != nil {
		return live
	}
	return data
}

// trashDateModified extracts dateModified (nested under data or flat) and parses
// it. Unparseable or missing values sort last deterministically and never panic.
func trashDateModified(raw json.RawMessage) (time.Time, bool) {
	s := jsonStringField(raw, "dateModified")
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	// Zotero sometimes emits date-only or space-separated variants; try the
	// common ones without failing the sort.
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, true
	}
	if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func sortTrashItems(items []json.RawMessage) []json.RawMessage {
	sort.SliceStable(items, func(i, j int) bool {
		ti, okI := trashDateModified(items[i])
		tj, okJ := trashDateModified(items[j])
		if okI && okJ {
			if !ti.Equal(tj) {
				return ti.After(tj)
			}
		} else if okI && !okJ {
			return true
		} else if !okI && okJ {
			return false
		}
		ki := jsonStringField(items[i], "key")
		kj := jsonStringField(items[j], "key")
		return ki < kj
	})
	return items
}

func paginateTrashItems(items []json.RawMessage, start, limit int) []json.RawMessage {
	if start < 0 {
		start = 0
	}
	if limit < 0 {
		limit = 0
	}
	if start >= len(items) {
		return []json.RawMessage{}
	}
	if start > 0 {
		items = items[start:]
	}
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	return items
}
