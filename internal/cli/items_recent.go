// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"zotio/internal/client"

	"github.com/spf13/cobra"
)

func newItemsRecentCmd(flags *rootFlags) *cobra.Command {
	var flagLimit int
	var flagDays int
	var flagItemType string

	cmd := &cobra.Command{
		Use:         "recent",
		Short:       "List recently added items",
		Annotations: map[string]string{"zotio:endpoint": "items.recent", "zotio:method": "GET", "zotio:path": "/items", "mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateLimitFlag("--limit", flagLimit); err != nil {
				return err
			}
			if flagDays < 0 {
				return usageErr(fmt.Errorf("--days must be 0 or greater"))
			}
			c, err := flags.newClient()
			if err != nil {
				return err
			}

			data, prov, err := fetchRecentItems(cmd.Context(), c, flags, flagLimit, flagDays, flagItemType)
			if err != nil {
				return classifyAPIError(err, flags)
			}
			printProvenance(cmd, countResultItems(data), prov)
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
	cmd.Flags().IntVar(&flagLimit, "limit", 20, "Maximum number of items to return (0 = no limit)")
	cmd.Flags().IntVar(&flagDays, "days", 0, "Return only items added in the last N days (0 = no date filter)")
	cmd.Flags().StringVar(&flagItemType, "item-type", "", "Filter by Zotero item type")

	return cmd
}

func fetchRecentItems(ctx context.Context, c *client.Client, flags *rootFlags, limit, days int, itemType string) (json.RawMessage, DataProvenance, error) {
	const pageSize = 100

	params := map[string]string{
		"sort":      "dateAdded",
		"direction": "desc",
	}
	if itemType != "" {
		params["itemType"] = itemType
	}
	var cutoff time.Time
	if days > 0 {
		cutoff = time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	}

	filtered := make([]map[string]any, 0)
	// accept keeps the rows the filters allow and reports when no later row can
	// be wanted: the limit is reached, or the newest-first order passed the cutoff.
	accept := func(data json.RawMessage) (bool, int, error) {
		var items []map[string]any
		if err := json.Unmarshal(data, &items); err != nil {
			return false, 0, fmt.Errorf("parsing items response: %w", err)
		}
		for _, item := range items {
			if itemType != "" && jsonStringFieldFromMap(item, "itemType") != itemType {
				continue
			}
			if days > 0 {
				added, err := time.Parse(time.RFC3339, jsonStringFieldFromMap(item, "dateAdded"))
				if err != nil {
					continue
				}
				if added.Before(cutoff) {
					return true, len(items), nil
				}
			}
			filtered = append(filtered, item)
			if limit > 0 && len(filtered) >= limit {
				return true, len(items), nil
			}
		}
		return false, len(items), nil
	}

	if limit > 0 && days == 0 {
		// Bounds a mirror read; the live walk below sets its own page size.
		params["limit"] = strconv.Itoa(limit)
	}
	// The whole walk is one live fetch, so auto mode picks one source: a page
	// that fails falls back to the mirror for the whole result, never a mix.
	data, prov, err := resolveReadViaClient(ctx, c, flags, "items", false, "/items", params, func() (json.RawMessage, error) {
		for start := 0; ; {
			pageParams := cloneStringMap(params)
			pageParams["start"] = strconv.Itoa(start)
			pageParams["limit"] = strconv.Itoa(pageSize)
			page, err := c.GetWithHeadersContext(ctx, "/items", pageParams, nil)
			if err != nil {
				return nil, err
			}
			done, rows, err := accept(page)
			if err != nil {
				return nil, err
			}
			if done || rows < pageSize {
				return json.Marshal(filtered)
			}
			start += rows
		}
	})
	if err != nil {
		return nil, DataProvenance{}, err
	}
	// The mirror answers every match at once, so it still needs the filters.
	if prov.Source != "live" {
		filtered = filtered[:0]
		if _, _, err := accept(data); err != nil {
			return nil, DataProvenance{}, err
		}
		data, err = json.Marshal(filtered)
	}
	return data, prov, err
}
