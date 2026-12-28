// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/client"
)

type importReconciliation struct {
	Entry         int    `json:"entry"`
	Status        string `json:"status"`
	Key           string `json:"key,omitempty"`
	AttachmentKey string `json:"attachment_key,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

func newImportReconcileCmd(flags *rootFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "reconcile <manifest>",
		Short: "Check stored connector imports against Zotero desktop without creating another copy",
		Args:  cobra.ExactArgs(1),
		Long: `Check the original resolved create manifest and its PDF files after an
interrupted import apply --attach-mode stored. Use - to read the manifest from stdin.
This command never creates items, clears pending records or repairs the journal.

With --agent, inspect each results row by its one-based entry number. Only
status confirmed identifies a live key and attachment_key. Exit 0 means the
report is available. An unconfirmed row never means that a retry is safe.

A pending record needs the original numeric library and a unique matching
parent and stored attachment. Older records can lack that evidence. On an
unsigned desktop, only a completed receipt with both permanent keys can
confirm delivery. The check compares Zotero's file digest with the source PDF;
it does not download the stored file or verify collection membership.`,
		Annotations: map[string]string{"mcp:read-only": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireLiveOnlySource(flags, "import reconcile", "Zotero desktop"); err != nil {
				return err
			}
			c, err := localClientForRoute(cmd.Context(), flags)
			if err != nil {
				return err
			}
			kind, id, ok := baseURLLibraryPrefix(c.BaseURL)
			if flags.group != "" || !isLocalZoteroAPI(c.BaseURL) || !ok || kind != "users" || id != "0" {
				return preconditionErr(fmt.Errorf("import reconcile requires a personal local Zotero base URL ending in /users/0"))
			}
			m, err := readImportManifest(args[0], cmd.InOrStdin())
			if err != nil {
				return err
			}
			if len(m.Entries) == 0 {
				return usageErr(fmt.Errorf("the manifest contains no entries"))
			}
			dir, err := journalDir()
			if err != nil {
				return err
			}
			c.NoCache = true
			results := make([]importReconciliation, len(m.Entries))
			sources := make(map[string]int)
			owners := make(map[string]int)
			for i, e := range m.Entries {
				if !importApplyCreates(e) {
					return usageErr(fmt.Errorf("manifest entry %d: expected a resolved create", i+1))
				}
				fingerprint, source := storedEntryIdentity(e.Item, sources)
				entry := &importApplyStoredEntry{number: i + 1, item: e.Item, path: e.Path,
					title: importApplyEntryTitle(e, e.Item), sourceURL: importEntrySourceURL(e, e.Item),
					fingerprint: fingerprint, source: source}
				pair, err := reconcileStoredEntry(c, dir, m.Library, entry)
				if cmd.Context().Err() != nil {
					return cmd.Context().Err()
				}
				if err != nil {
					results[i] = unconfirmedImport(i, err.Error())
					continue
				}
				results[i] = importReconciliation{Entry: i + 1, Status: "confirmed", Key: pair.ParentKey, AttachmentKey: pair.AttachmentKey}
				if prior, exists := owners[pair.ParentKey]; exists {
					const reason = "multiple entries match the same parent"
					results[prior], results[i] = unconfirmedImport(prior, reason), unconfirmedImport(i, reason)
				} else {
					owners[pair.ParentKey] = i
				}
			}
			if flags.asJSON || flags.agent {
				return printJSONFiltered(cmd.OutOrStdout(), map[string]any{"results": results}, flags)
			}
			rows := make([][]string, len(results))
			for i, r := range results {
				rows[i] = []string{strconv.Itoa(r.Entry), r.Status, r.Key, r.AttachmentKey, r.Reason}
			}
			return flags.printTable(cmd, []string{"ENTRY", "STATUS", "ITEM", "ATTACHMENT", "REASON"}, rows)
		},
	}
}

func unconfirmedImport(i int, reason string) importReconciliation {
	return importReconciliation{Entry: i + 1, Status: "unconfirmed", Reason: sanitizeErrorForTerminal(reason)}
}

func reconcileStoredEntry(c *client.Client, dir, library string, entry *importApplyStoredEntry) (storedImportReceipt, error) {
	var match storedImportReceipt
	pending, err := readReconcileIntent(dir, entry)
	if err != nil {
		return match, err
	}
	h, err := readStoredImportHistory(dir, entry.fingerprint)
	if err != nil {
		return match, err
	}
	if pending == nil && len(h.Receipts) == 0 {
		return match, fmt.Errorf("no stored import record for this item")
	}
	req, err := entry.prepare()
	if err != nil {
		return match, err
	}
	// A pending reimport supersedes older successes. Only a receipt from
	// that session can bridge the gap between publication and retirement.
	candidates := h.Receipts
	if pending != nil {
		if !strings.EqualFold(req.MD5, pending.FileMD5) || (library != "" && pending.Library != "" && library != pending.Library) {
			return match, fmt.Errorf("the file or library differs from the pending import")
		}
		candidates = nil
		for _, r := range h.Receipts {
			if r.Session == pending.Session && strings.EqualFold(r.FileMD5, req.MD5) {
				if pending.Library != "" && r.Library != pending.Library {
					return match, fmt.Errorf("the receipt and pending import name different libraries")
				}
				candidates = append(candidates, r)
			}
		}
		if len(candidates) == 0 {
			if pending.Library == "" {
				return match, fmt.Errorf("the pending import lacks a numeric library ID")
			}
			r, err := reconcilePendingPair(c, entry, pending)
			if err != nil {
				return match, err
			}
			candidates = []storedImportReceipt{r}
		}
	}
	for _, r := range candidates {
		if !strings.EqualFold(r.FileMD5, req.MD5) || (library != "" && r.Library != library) {
			continue
		}
		present, err := checkStoredPair(c, r.Library, r.ParentKey, r.AttachmentKey, req.MD5, true)
		if err != nil {
			return storedImportReceipt{}, err
		}
		if !present {
			continue
		}
		if match.ParentKey != "" && (match.ParentKey != r.ParentKey || match.AttachmentKey != r.AttachmentKey) {
			return storedImportReceipt{}, fmt.Errorf("multiple live item and attachment pairs match this file")
		}
		match = r
	}
	if match.ParentKey == "" {
		return match, fmt.Errorf("no live pair matches this file and library")
	}
	// A pending session must prove its own delivery first. Older receipts
	// cannot prove it, but a second live copy still defeats uniqueness.
	if pending != nil {
		for _, r := range h.Receipts {
			if r.Library != match.Library || !strings.EqualFold(r.FileMD5, req.MD5) ||
				(r.ParentKey == match.ParentKey && r.AttachmentKey == match.AttachmentKey) {
				continue
			}
			present, err := checkStoredPair(c, r.Library, r.ParentKey, r.AttachmentKey, req.MD5, true)
			if err != nil {
				return storedImportReceipt{}, err
			}
			if present {
				return storedImportReceipt{}, fmt.Errorf("an earlier import also has a live copy of this file")
			}
		}
	}
	if err := reconcileUniqueAttachment(c, match); err != nil {
		return storedImportReceipt{}, err
	}
	return match, nil
}
