// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"zotio/internal/client"
)

func liveItemChildren(ctx context.Context, c *client.Client, path string, params map[string]string, key string) (json.RawMessage, error) {
	data, err := fetchLiveListPages(ctx, c, path, params)
	if err != nil || !isLocalZoteroAPI(c.Plane()) {
		return data, err
	}
	// A type filter can select grandchildren. A different parentItem can
	// also mean that the parent vanished mid-read and desktop returned the
	// whole library. Recheck the parent without reusing its cached response.
	var rows []struct {
		Data struct {
			Parent string `json:"parentItem"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, apiErr(err)
	}
	for _, row := range rows {
		if row.Data.Parent == key {
			continue
		}
		parent, _, err := c.GetWithResponseHeadersContext(ctx, replacePathParam("/items/{itemKey}", "itemKey", key), nil)
		if err != nil {
			return nil, err
		}
		if err := validateJSONReadBody(parent, nil); err != nil {
			return nil, err
		}
		if _, err := singleItemPayload(parent); err != nil {
			return nil, err
		}
		break
	}
	return data, nil
}

func newItemsChildrenCmd(flags *rootFlags) *cobra.Command {
	var flagItemType string

	cmd := &cobra.Command{
		Use:   "children <itemKey>",
		Short: "Get child items (attachments and notes) for an item",
		// Use an item key placeholder, not a token.
		Example:     "  zotio items children ABCD2345",
		Annotations: map[string]string{"zotio:endpoint": "items.children", "zotio:method": "GET", "zotio:path": "/items/{itemKey}/children", "mcp:read-only": "true"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := flags.newClient()
			if err != nil {
				return err
			}

			source, err := requireParentItem(cmd.Context(), c, flags, args[0])
			if err != nil {
				return err
			}
			path := "/items/{itemKey}/children"
			path = replacePathParam(path, "itemKey", args[0])
			params := map[string]string{}
			if flagItemType != "" {
				params["itemType"] = fmt.Sprintf("%v", flagItemType)
			}
			ctx, read := itemReadContinuation(cmd.Context(), flags, source)
			data, prov, err := resolveReadViaClient(ctx, c, read, "items", false, path, params, func() (json.RawMessage, error) {
				return liveItemChildren(ctx, c, path, params, args[0])
			})
			if err != nil {
				return classifyAPIError(err, flags)
			}
			if prov.Source != source {
				return errSourceChanged()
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
				filtered, ferr := applyFieldFlags(data, flags)
				if ferr != nil {
					return ferr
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
	cmd.Flags().StringVar(&flagItemType, "item-type", "", "Filter by type (attachment or note)")

	return cmd
}

// requireParentItem verifies that an item exists before its children are read.
// The Zotero local API answers /items/<unknown>/children with the whole
// library, so a missing parent must be detected with a separate read (404 ->
// exit 3).
func requireParentItem(ctx context.Context, c *client.Client, flags *rootFlags, itemKey string) (string, error) {
	path := replacePathParam("/items/{itemKey}", "itemKey", itemKey)
	_, prov, err := resolveItemRead(ctx, c, flags, path, nil)
	if err != nil {
		return "", classifyAPIError(err, flags)
	}
	return prov.Source, nil
}
