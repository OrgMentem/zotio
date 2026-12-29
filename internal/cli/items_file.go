// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Hand-written `items file` (not in the generated CLI). Resolves the on-disk
// location of an item's attachment via the Zotero local API's file endpoints
// (/items/<key>/file/view/url), complementing `items open` (which launches the app)
// by handing an agent/script the actual file path to read or process.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/client"
)

func newItemsFileCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "file <itemKey>",
		Short: "Resolve the on-disk path (file:// URL) of an item's attachment",
		Long: `Return the local filesystem location of an item's attachment via the Zotero
local API (/items/<key>/file/view/url). Accepts an attachment key directly, or a
regular item key whose PDF attachment is resolved automatically through its child
items.

This complements 'items open' (which launches the Zotero desktop app): 'items file'
hands you the actual file so an agent or script can read or process it. The local
API must be enabled (Settings → Advanced → "Allow other applications…").`,
		Example: `  # Path of an item's PDF
  zotio items file ABCD2345

  # JSON envelope (item key, resolved attachment key, url, path)
  zotio items file ABCD2345 --json`,
		// Reject a mirror-only request before preflight probes the desktop.
		Annotations: map[string]string{"mcp:read-only": "true", preflightAnnotationKey: preflightAnnotationSkip},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireLiveOnlySource(flags, cmd.CommandPath(), "the Zotero desktop API"); err != nil {
				return err
			}
			if err := runDeclaredCapabilityPreflight(cmd, flags); err != nil {
				return err
			}
			itemKey := args[0]
			c, err := flags.newClient()
			if err != nil {
				return err
			}

			attKey, fileURL, err := resolveAttachmentFileURL(c, itemKey)
			if err != nil {
				return classifyAPIError(err, flags)
			}
			if fileURL == "" {
				return notFoundErr(fmt.Errorf("no attachment file found for item %s", itemKey))
			}

			path := fileURLToPath(fileURL)
			if flags.asJSON {
				return printJSONFiltered(cmd.OutOrStdout(), map[string]any{
					"item_key":       itemKey,
					"attachment_key": attKey,
					"url":            fileURL,
					"path":           path,
				}, flags)
			}
			if isTerminal(cmd.OutOrStdout()) {
				// A pipe needs the exact path; a terminal must not act on it.
				path = sanitizeForTerminal(path)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), path)
			return err
		},
	}
	return cmd
}

// resolveAttachmentFileURL returns the attachment key and its file URL for an
// item. It first treats itemKey as an attachment directly; failing that, it
// resolves the item's PDF attachment via its child items. Returns an empty URL
// (no error) when no attachment file is available.
func resolveAttachmentFileURL(c *client.Client, itemKey string) (string, string, error) {
	// itemKey may itself be an attachment with a file.
	if fileURL, ok, err := fetchAttachmentFileURLError(c, itemKey); err != nil {
		return "", "", err
	} else if ok {
		return itemKey, fileURL, nil
	}
	// Otherwise resolve the item's PDF attachment among its children. The
	// Zotero local API answers children of an unknown key with the whole
	// library, so the parent must be proven to exist first and only its own
	// attachments may qualify.
	if _, err := c.Get(replacePathParam("/items/{itemKey}", "itemKey", itemKey), nil); err != nil {
		return "", "", err
	}
	// A missing local copy of one PDF says nothing about its siblings.
	var pdfKey, fileURL string
	err := eachParentPDFAttachment(c, itemKey, func(key string) (bool, error) {
		u, ok, err := fetchAttachmentFileURLError(c, key)
		if err != nil {
			return false, err
		}
		if pdfKey == "" || ok {
			pdfKey, fileURL = key, u
		}
		return ok, nil
	})
	if err != nil {
		return "", "", err
	}
	return pdfKey, fileURL, nil
}

// fetchAttachmentFileURLError GETs the local-API file URL for an attachment
// key. It distinguishes an unavailable endpoint or missing file from transient
// local API failures.
func fetchAttachmentFileURLError(c *client.Client, key string) (string, bool, error) {
	// replacePathParam encodes the attachment key as one Zotero path segment.
	path := replacePathParam("/items/{key}/file/view/url", "key", key)
	data, err := c.Get(path, nil)
	if err != nil {
		if !isLocalZoteroAPI(c.BaseURL) {
			return "", false, nil
		}
		var apiErr *client.APIError
		// Zotero answers 400 for an item that is not a file attachment.
		if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusBadRequest) {
			return "", false, nil
		}
		return "", false, err
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return "", false, nil
	}
	// Tolerate local API builds that return the URL as a quoted JSON string.
	if strings.HasPrefix(s, `"`) {
		var quoted string
		if err := json.Unmarshal([]byte(s), &quoted); err == nil {
			s = strings.TrimSpace(quoted)
		}
	}
	return s, s != "", nil
}

// fileURLToPath converts a file:// URL to a filesystem path, percent-decoding it.
// Non-file URLs (e.g. a linked web attachment) are returned unchanged.
func fileURLToPath(u string) string {
	// Normalize quoted URL strings even when callers supply the URL directly.
	if strings.HasPrefix(u, `"`) {
		var quoted string
		if err := json.Unmarshal([]byte(u), &quoted); err == nil {
			u = strings.TrimSpace(quoted)
		}
	}
	if !strings.HasPrefix(u, "file://") {
		return u
	}
	return localPathFromFileURL(runtime.GOOS, strings.TrimPrefix(u, "file://"))
}

// localPathFromFileURL turns the part of a file URL after "file://" into a path
// for goos. An empty or localhost authority names this machine. On Windows a
// drive letter loses its leading slash (/C:/x) and any other authority is a UNC
// server.
func localPathFromFileURL(goos, rest string) string {
	if decoded, err := url.PathUnescape(rest); err == nil {
		rest = decoded
	}
	host, path := rest, ""
	if i := strings.Index(rest, "/"); i >= 0 {
		host, path = rest[:i], rest[i:]
	}
	if strings.EqualFold(host, "localhost") {
		host = ""
	}
	if goos != "windows" {
		return host + path
	}
	isDrive := func(s string) bool {
		return len(s) >= 2 && s[1] == ':' && (s[0]|0x20 >= 'a' && s[0]|0x20 <= 'z')
	}
	switch {
	case host == "" && strings.HasPrefix(path, "/") && isDrive(path[1:]):
		path = path[1:]
	case host != "" && isDrive(host):
		path = host + path
	case host != "":
		path = "//" + host + path
	}
	return strings.ReplaceAll(path, "/", `\`)
}
