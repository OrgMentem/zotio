// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"zotio/internal/client"

	"github.com/spf13/cobra"
)

// newItemsNewCmd creates schema-backed items from /items/new.
func newItemsNewCmd(flags *rootFlags) *cobra.Command {
	var flagItemType string
	var flagFields []string
	var flagStdin bool
	var flagCollection string

	cmd := &cobra.Command{
		Use:   "new --item-type <type>",
		Short: "Create a schema-validated item from Zotero's blank item template",
		Long: `Create a schema-validated item from Zotero's blank item template.

Fields are checked against the item type's template before anything is sent.
The item previews by default and is created only under --yes; --dry-run always
wins over --yes.

Zotero stores the tags of an item saved through the desktop connector as
automatic tags, and drops them when it is set not to tag items automatically.
Run 'zotio auth local' once to keep manual tags: an item that carries them then
goes through the Zotero 10 local API instead, as with --via local. --via web
keeps them too.`,
		Annotations: map[string]string{"zotio:method": "POST", "zotio:path": "/items"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			itemType := strings.TrimSpace(flagItemType)
			if itemType == "" {
				return usageErr(fmt.Errorf("required flag %q not set", "item-type"))
			}
			if cmd.Flags().Changed("to") {
				c := strings.TrimSpace(flagCollection)
				if c == "" {
					return usageErr(fmt.Errorf("--to must not be empty; pass a collection key or omit the flag"))
				}
				if err := validateKeyArg("collection", c); err != nil {
					return err
				}
			}

			template, err := fetchItemTemplate(cmd.Context(), flags, itemType)
			if err != nil {
				return err
			}
			item := make(map[string]any, len(template)+len(flagFields)+1)
			for key, value := range template {
				item[key] = value
			}

			for _, field := range flagFields {
				name, value, ok := strings.Cut(field, "=")
				name = strings.TrimSpace(name)
				if !ok || name == "" {
					return usageErr(fmt.Errorf("--field must be name=value, got %q", field))
				}
				item[name] = value
			}

			if flagStdin {
				stdinData, err := readStdinUTF8(cmd)
				if err != nil {
					return err
				}
				var stdinFields map[string]any
				if err := json.Unmarshal(stdinData, &stdinFields); err != nil {
					return usageErr(fmt.Errorf("parsing stdin JSON object: %w", err))
				}
				if stdinFields == nil {
					return usageErr(fmt.Errorf("--stdin must contain a JSON object of item fields"))
				}
				for key, value := range stdinFields {
					item[key] = value
				}
			}

			item["itemType"] = itemType
			if err := validateItemFields(template, item); err != nil {
				return usageErr(err)
			}
			if err := validateItemLists(item, "items.new"); err != nil {
				return err
			}
			addImportCollection(item, flagCollection)

			items := []map[string]any{item}
			if err := refuseConnectorUnsavable(flags, items); err != nil {
				return err
			}
			if _, reason := connectorUnsavable(items); reason != "" && !flags.localWrites {
				flags.via = "web"
			}
			return runSingleItemCreate(cmd, flags, singleItemCreate{
				operation: "items.new",
				key:       itemType,
				source:    "items new (" + itemType + ")",
				item:      item,
			})
		},
	}
	cmd.Flags().StringVar(&flagItemType, "item-type", "", "Zotero item type to create (e.g. journalArticle)")
	cmd.Flags().StringArrayVar(&flagFields, "field", nil, "Item field assignment name=value (repeatable)")
	cmd.Flags().BoolVar(&flagStdin, "stdin", false, "Read a JSON object of item fields from stdin")
	cmd.Flags().StringVar(&flagCollection, "to", "", "Collection key to add the item to (e.g. ABCD2345)")

	return cmd
}

// fetchItemTemplate retrieves Zotero Web API's schema-backed blank item template.
func fetchItemTemplate(ctx context.Context, flags *rootFlags, itemType string) (map[string]any, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	c, err := newSchemaClient(flags)
	if err != nil {
		return nil, err
	}
	if flags.localWrites {
		// The desktop serves the schema, but no /items/new.
		c.DryRun = false
		data, _, err := buildLocalItemTemplate(ctx, c, flags, itemType)
		if apiStatus(err) == http.StatusBadRequest {
			return nil, usageErr(fmt.Errorf("invalid item type %q", itemType))
		}
		if err != nil {
			return nil, classifyAPIError(err, flags)
		}
		var template map[string]any
		if err := json.Unmarshal(data, &template); err != nil {
			return nil, fmt.Errorf("reading the schema of %q: %w", itemType, err)
		}
		return template, nil
	}
	// The /items/new endpoint is global; the local API does not serve it. When
	// the CLI is pointed at the local API, redirect this template fetch to the Web
	// API using the same hybrid routing writes use (ResolveWriteBase), stripping
	// the library prefix since the endpoint is global. With no key,
	// ResolveWriteBase yields "" and the Get below fails into the precondition
	// error below.
	if c.ResolveWriteBase != nil {
		if base, rerr := c.ResolveWriteBase(ctx); rerr != nil {
			return nil, routeResolutionErr(rerr)
		} else if base != "" {
			c.BaseURL = stripLibraryPrefix(base)
		}
		c.ResolveWriteBase = nil
	}
	// The template fetch is a read prerequisite for validation; it must execute
	// even under --dry-run (which only previews the item creation, a write).
	c.DryRun = false
	data, err := c.Get("/items/new", map[string]string{"itemType": itemType})
	if err != nil {
		// A 400 is the server rejecting the client's value (for example an
		// unknown item type): usage error. A local base, or one without the
		// route, is a missing precondition. Every other answer, and a failure
		// to reach the Web API, keeps its usual exit code.
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == 400 {
			return nil, usageErr(fmt.Errorf("invalid item type %q: %s", itemType, strings.TrimSpace(apiErr.Body)))
		}
		if isLocalZoteroAPI(c.BaseURL) || isNoEndpointError(err) {
			return nil, preconditionErr(fmt.Errorf("schema-validated item creation needs the Zotero Web API (/items/new is not served by the local API); set an API key / run online: %w", err))
		}
		return nil, classifyAPIError(err, flags)
	}
	// Zotero's Web API GET /items/new returns a single template object.
	var template map[string]any
	if err := json.Unmarshal(data, &template); err != nil {
		return nil, fmt.Errorf("parsing /items/new response: %w", err)
	}
	if len(template) == 0 {
		return nil, fmt.Errorf("/items/new returned an empty template for %q", itemType)
	}
	return template, nil
}

// validateItemFields rejects fields absent from the schema template before POSTing.
func validateItemFields(template, item map[string]any) error {
	allowedSpecial := map[string]bool{
		"itemType":    true,
		"creators":    true,
		"tags":        true,
		"collections": true,
		"relations":   true,
	}
	var invalid []string
	for key := range item {
		if allowedSpecial[key] {
			continue
		}
		if _, ok := template[key]; !ok {
			invalid = append(invalid, key)
		}
	}
	if len(invalid) == 0 {
		return nil
	}
	sort.Strings(invalid)

	valid := make([]string, 0, len(template))
	for key := range template {
		if !allowedSpecial[key] {
			valid = append(valid, key)
		}
	}
	sort.Strings(valid)
	if len(valid) > 8 {
		valid = valid[:8]
	}

	return fmt.Errorf("unknown item field(s): %s; valid fields include: %s", strings.Join(invalid, ", "), strings.Join(valid, ", "))
}
