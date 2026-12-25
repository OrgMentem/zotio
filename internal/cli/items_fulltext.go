// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"zotio/internal/client"
	"zotio/internal/store"

	"github.com/spf13/cobra"
)

func newItemsFulltextCmd(flags *rootFlags) *cobra.Command {
	var flagSearch string
	// Prefer locally-synced full text unless --refresh.
	var refresh bool

	cmd := &cobra.Command{
		Use:         "fulltext <itemKey>",
		Short:       "Get full text from an item's PDF attachment",
		Annotations: map[string]string{"zotio:endpoint": "items.fulltext", "zotio:method": "GET", "zotio:path": "/items/{itemKey}/fulltext", "mcp:read-only": "true"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			itemKey := args[0]

			if refresh && flags.dataSource == "local" {
				return usageErr(fmt.Errorf("--refresh cannot be used with --data-source local"))
			}

			// Local-only reads must not fall through to the API when the mirror
			// lacks this attachment's full text. In auto mode, a local miss may
			// still use the live API below.
			useLocal := flags.dataSource == "local" || (flags.dataSource == "auto" && !refresh)
			if useLocal {
				db, err := openStoreForRead(cmd.Context(), "zotio")
				if err != nil || db == nil {
					if flags.dataSource == "local" {
						if err != nil {
							return preconditionErr(fmt.Errorf("opening local database: %w\nRun '%s' first.", err, syncCommandFor("zotio sync --fulltext")))
						}
						return preconditionErr(fmt.Errorf("no local data. Run '%s' first", syncCommandFor("zotio sync --fulltext")))
					}
				} else {
					defer db.Close()
					data, ok, lerr := localPDFFulltext(cmd.Context(), db, itemKey)
					if lerr != nil {
						return fmt.Errorf("reading local fulltext: %w", lerr)
					}
					if ok {
						if flagSearch != "" {
							filtered, ferr := filterFulltextLines(data, flagSearch)
							if ferr != nil {
								return ferr
							}
							data = filtered
						}
						return printFulltext(cmd.OutOrStdout(), data, flags)
					}
					if flags.dataSource == "local" {
						return notFoundErr(fmt.Errorf("no local full text for item %s. Run '%s' first", itemKey, syncCommandFor("zotio sync --fulltext")))
					}
				}
			}
			c, err := flags.newClient()
			if err != nil {
				return err
			}

			item, err := c.Get(replacePathParam("/items/{itemKey}", "itemKey", itemKey), nil)
			if err != nil {
				return classifyAPIError(err, flags)
			}
			// As on the local path, a PDF without indexed text does not hide
			// a later PDF that has it.
			var data json.RawMessage
			var unindexed []string
			read := func(pdfKey string) (bool, error) {
				got, err := c.Get(replacePathParam("/items/{pdfKey}/fulltext", "pdfKey", pdfKey), nil)
				if apiStatus(err) == http.StatusNotFound {
					unindexed = append(unindexed, pdfKey)
					return false, nil
				}
				if err != nil {
					return false, err
				}
				data = got
				return true, nil
			}
			if jsonStringField(item, "itemType") == "attachment" {
				_, err = read(itemKey)
			} else {
				err = eachParentPDFAttachment(c, itemKey, read)
			}
			if err != nil {
				return classifyAPIError(err, flags)
			}
			if data == nil {
				if len(unindexed) == 0 {
					return notFoundErr(fmt.Errorf("no PDF attachment found for item %s", itemKey))
				}
				// The item and its PDFs were just read, so each 404 means
				// Zotero holds no indexed text, not a missing key.
				subject := fmt.Sprintf("item %s has a PDF attachment (%s) but", itemKey, strings.Join(unindexed, ", "))
				if unindexed[0] == itemKey {
					subject = "attachment " + itemKey + " was found but"
				}
				return notFoundErr(fmt.Errorf("%s Zotero has no indexed full text for it"+
					"\nhint: open the PDF in Zotero desktop, or right-click the attachment and choose Reindex Item; Zotero indexes only PDF and EPUB files that carry a text layer, so a scanned PDF needs OCR first", subject))
			}
			if flagSearch != "" {
				data, err = filterFulltextLines(data, flagSearch)
				if err != nil {
					return err
				}
			}
			return printFulltext(cmd.OutOrStdout(), data, flags)
		},
	}
	cmd.Flags().StringVar(&flagSearch, "search", "", "Return only full-text lines containing this string")
	// Bypass the local store and fetch live.
	cmd.Flags().BoolVar(&refresh, "refresh", false, "Fetch live from the API instead of the local store")

	return cmd
}

// printFulltext renders a full-text response. The global compact default that
// --agent sets is dropped here: compaction blocklists the "content" field of a
// single object, and content is the result this command exists to return, so
// an agent would get a successful exit with only indexing counters and could
// not tell matching text from none. --select still applies as written.
func printFulltext(w io.Writer, data json.RawMessage, flags *rootFlags) error {
	rendered := *flags
	rendered.compact = false
	return printOutputWithFlags(w, data, &rendered)
}

// localPDFFulltext resolves an item's PDF full text from the local store.
// It first treats itemKey as an attachment key directly; failing that, it
// queries only the item's PDF children for stored full text. Returns false when
// nothing is available locally.
func localPDFFulltext(ctx context.Context, db *store.Store, itemKey string) (json.RawMessage, bool, error) {
	if ft, ok, err := db.Fulltext(itemKey); err != nil {
		return nil, false, err
	} else if ok {
		return ft, true, nil
	}
	ft, ok, err := fulltextForPDFAttachment(ctx, db, itemKey)
	if err != nil {
		return nil, false, err
	}
	return ft, ok, nil
}

// findParentPDFAttachmentKey returns the first PDF attachment key under
// parentKey, or "" when none exists.
func findParentPDFAttachmentKey(c *client.Client, parentKey string) (string, error) {
	var first string
	err := eachParentPDFAttachment(c, parentKey, func(key string) (bool, error) {
		first = key
		return true, nil
	})
	return first, err
}

// eachParentPDFAttachment pages the children of parentKey and calls visit for
// each PDF attachment key until visit reports done. Zotero serves 25 children
// by default, so a single unpaged read would miss a PDF that sits past the
// first page of a heavily annotated or multi-attachment item.
func eachParentPDFAttachment(c *client.Client, parentKey string, visit func(key string) (done bool, err error)) error {
	// replacePathParam encodes the user-supplied key as one Zotero path segment.
	childrenPath := replacePathParam("/items/{itemKey}/children", "itemKey", parentKey)
	var prev []byte
	for start := 0; ; start += connectorChildrenPageSize {
		data, err := c.Get(childrenPath, map[string]string{
			"limit": strconv.Itoa(connectorChildrenPageSize),
			"start": strconv.Itoa(start),
		})
		if err != nil {
			return err
		}
		if repeatedPage(prev, data) {
			return apiErr(fmt.Errorf("pagination for the children of %s ignored start %d", parentKey, start))
		}
		prev = data
		page, err := decodeListPage[json.RawMessage](data, fmt.Sprintf("children of %s at start %d", parentKey, start))
		if err != nil {
			return err
		}
		if len(page) > 0 {
			keys, err := pdfAttachmentKeys(data, parentKey)
			if err != nil {
				return err
			}
			for _, key := range keys {
				if done, err := visit(key); err != nil || done {
					return err
				}
			}
		}
		if len(page) < connectorChildrenPageSize {
			return nil
		}
	}
}

func findPDFAttachmentKey(data json.RawMessage) (string, error) {
	keys, err := pdfAttachmentKeys(data, "")
	if len(keys) == 0 {
		return "", err
	}
	return keys[0], nil
}

// pdfAttachmentKeys returns the PDF attachment keys in data. When parentKey is
// not empty, only attachments whose parentItem equals parentKey qualify, so a
// response that lists other items' attachments (the Zotero local API does this
// for an unknown parent) cannot leak their text.
func pdfAttachmentKeys(data json.RawMessage, parentKey string) ([]string, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("parsing child items response: %w", err)
	}
	var keys []string
	for _, item := range items {
		if jsonStringField(item, "itemType") != "attachment" {
			continue
		}
		if jsonStringField(item, "contentType") != "application/pdf" {
			continue
		}
		if parentKey != "" && jsonStringField(item, "parentItem") != parentKey {
			continue
		}
		if key := jsonStringField(item, "key"); key != "" {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

func filterFulltextLines(data json.RawMessage, query string) (json.RawMessage, error) {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, fmt.Errorf("parsing fulltext response: %w", err)
	}
	content, ok := obj["content"].(string)
	if !ok {
		return data, nil
	}
	query = strings.ToLower(query)
	lines := strings.Split(content, "\n")
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.Contains(strings.ToLower(line), query) {
			filtered = append(filtered, line)
		}
	}
	obj["content"] = strings.Join(filtered, "\n")
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	return out, nil
}
