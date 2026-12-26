// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// objectProperties are what an item object may hold beside the fields of its
// type. attachments, notes and seeAlso belong to the format that Zotero's
// connector reads; the other routes refuse them themselves or see them refused
// below.
var (
	objectProperties = []string{
		"itemType", "creators", "tags", "collections", "relations", "key", "version",
		"dateAdded", "dateModified", "deleted", "inPublications", "parentItem",
	}
	connectorProperties = []string{"attachments", "notes", "seeAlso"}
)

// refuseUnknownItemFields refuses a field that the item's type does not have,
// as the Web API does. Zotero desktop accepts such an item on both of its
// routes and moves the field into Extra without a word.
//
// The desktop's own schema decides. When it cannot be read there is no
// refusal: Zotero is closed, so the Web API judges the item, or the route
// reports the closed desktop itself.
func refuseUnknownItemFields(ctx context.Context, flags *rootFlags, items []map[string]any) error {
	if flags.via == "web" {
		return nil
	}
	cfg, err := flags.loadConfig()
	if err != nil {
		return err
	}
	if demoActive() || !isLocalZoteroAPI(cfg.BaseURL) {
		return nil
	}
	root, err := localAPIRoot(cfg.BaseURL)
	if err != nil {
		return err
	}
	known := make(map[string]map[string]any)
	for i, item := range items {
		itemType, _ := item["itemType"].(string)
		itemType = strings.TrimSpace(itemType)
		if itemType == "attachment" || itemType == "annotation" {
			continue // Their properties are not in the schema.
		}
		template, asked := known[itemType]
		if !asked {
			fields, valid, err := fetchDesktopFields(ctx, root, itemType, flags.timeout)
			if err != nil {
				return nil //nolint:nilerr // No schema, no refusal: see above.
			}
			if !valid {
				return usageErr(fmt.Errorf("%s: invalid item type %q", itemsCreatePosition(i, ""), itemType))
			}
			if itemType == "note" {
				fields = []string{"note"}
			}
			if len(fields) > 0 {
				template = make(map[string]any, len(fields)+len(objectProperties))
				for _, name := range fields {
					template[name] = ""
				}
			}
			known[itemType] = template
		}
		if template == nil {
			continue
		}
		rest := maps.Clone(item)
		for _, name := range objectProperties {
			delete(rest, name)
		}
		if !flags.localWrites {
			for _, name := range connectorProperties {
				delete(rest, name)
			}
		}
		if err := validateItemFields(template, rest); err != nil {
			key, _ := item["key"].(string)
			return usageErr(fmt.Errorf("%s: %w (Zotero desktop would move an unknown field of a %s into Extra)", itemsCreatePosition(i, key), err, itemType))
		}
	}
	return nil
}

// fetchDesktopFields reads the fields of an item type from the desktop's schema;
// valid is false for a type that Zotero does not know. It asks once: the retries
// of the API client would hold up a create for seconds when Zotero is closed.
func fetchDesktopFields(ctx context.Context, root, itemType string, timeout time.Duration) (fields []string, valid bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root+"itemTypeFields?itemType="+url.QueryEscape(itemType), nil)
	if err != nil {
		return nil, false, err
	}
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	resp, err := localAPIHTTPClient(timeout).Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest:
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("itemTypeFields returned HTTP %d", resp.StatusCode)
	}
	body, err := readCappedExternalBody(resp.Body, maxKeyMetadataResponseBytes)
	if err != nil {
		return nil, false, err
	}
	fields, err = decodeOrderedSchemaValues(body, "/itemTypeFields", "field")
	return fields, true, err
}
