// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
)

var olderThanDaysRe = regexp.MustCompile(`^(\d+)d$`)

// parseOlderThan reads a trash age: whole days ("30d") or a Go duration
// ("720h"). A zero or negative age is refused, since it would select the
// whole trash while looking like a filter.
func parseOlderThan(raw string) (time.Duration, error) {
	if m := olderThanDaysRe.FindStringSubmatch(raw); m != nil {
		days, err := strconv.Atoi(m[1])
		if err == nil && days > 0 && days <= int(math.MaxInt64/(24*time.Hour)) {
			return time.Duration(days) * 24 * time.Hour, nil
		}
	} else if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d, nil
	}
	return 0, usageErr(fmt.Errorf("invalid --older-than %q: use a positive age such as 30d or 720h", raw))
}

func newItemsTrashEmptyCmd(flags *rootFlags) *cobra.Command {
	var olderThan, keysFrom string

	cmd := &cobra.Command{
		Use:   "empty [--older-than DUR] [--keys-from <file|->]",
		Short: "Permanently delete items from the trash",
		Long: `Permanently delete items that are already in the trash. This cannot be undone
by 'items restore' or 'journal undo', so it is previewed by default and applying
needs --yes and --allow-destructive.

The command pages the whole live trash and plans one permanent delete per item.
--older-than keeps only items whose dateModified is older than the age (30d or
720h); an item with no readable dateModified is never selected by an age filter.
--keys-from (a file or '-' for stdin) keeps only the listed keys, and a key that
is not in the trash is a usage error. Without a filter the whole trash is
selected, so read the count in the preview first.

The plan shows each item's title, type, dateModified and number of child items.
Deleting an item also destroys its child notes, attachments and annotations,
even those that are not in the trash. --max-changes counts only the selected
items, not these children.

The notes under a trashed item go with it. A Zotero API key without notes access
cannot see them, so the command refuses such a key (exit 9).

Each permanent delete updates the local mirror as 'items delete --permanent'
does.`,
		Example: "  zotio items trash empty --older-than 30d\n  zotio items trash empty --older-than 30d --yes --allow-destructive",
		Args:    cobra.NoArgs,
		Annotations: map[string]string{
			"mcp:read-only": "false",
			"zotio:method":  "DELETE",
			"zotio:path":    "/items/{itemKey}",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			var cutoff time.Time
			// Changed, not non-empty: an unset shell variable must not widen
			// the selection to the whole trash.
			if cmd.Flags().Changed("older-than") {
				age, err := parseOlderThan(olderThan)
				if err != nil {
					return err
				}
				cutoff = time.Now().Add(-age)
			}
			var wanted map[string]bool
			if cmd.Flags().Changed("keys-from") {
				if keysFrom == "" {
					return usageErr(fmt.Errorf("--keys-from needs a file or '-' for stdin; got an empty value"))
				}
				keys, err := resolveKeys(commandContext(cmd), nil, keysFrom, cmd.InOrStdin())
				if err != nil {
					return err
				}
				wanted = make(map[string]bool, len(keys))
				for _, key := range keys {
					wanted[key] = true
				}
			}

			// Only fresh versions from the write plane can guard these deletes.
			// The display listing may serve stale cache or mirror data.
			c, clientErr := flags.newWriteClient()
			if clientErr != nil {
				return clientErr
			}
			c.NoCache = true
			entries, _, fetchErr := fetchTrashPages(cmd.Context(), c, "/items/trash")
			if fetchErr != nil {
				return classifyAPIError(fetchErr, flags)
			}

			// Parent links come from the whole listing: an unselected trashed
			// item can sit between a selected child and its selected ancestor.
			links := make(map[string]itemLink, len(entries))
			for _, entry := range entries {
				links[jsonStringField(entry, "key")] = parseItemLink(entry)
			}

			// The desktop's trash listing also names the unflagged children of
			// trashed items (ADR 0007). They are not in the trash.
			desktop := isLocalZoteroAPI(c.BaseURL)
			ops := make([]mutation.Op, 0, len(entries))
			for _, entry := range sortTrashItems(entries) {
				key := jsonStringField(entry, "key")
				trashed, readable := itemTrashState(entry)
				if desktop && readable && !trashed {
					continue
				}
				if wanted != nil {
					if !wanted[key] {
						continue
					}
					delete(wanted, key)
				}
				if !cutoff.IsZero() {
					modified, ok := trashDateModified(entry)
					if !ok || !modified.Before(cutoff) {
						continue
					}
				}
				if desktop && !readable {
					return preconditionErr(fmt.Errorf("Zotero did not say whether %s is in the trash, so nothing was deleted; check the item in Zotero", key))
				}
				version := trashEntryVersion(entry)
				if version <= 0 && resolveMutationMode(flags).Apply {
					return apiErr(fmt.Errorf("reading item version for %s: response did not include a version", key))
				}
				path := replacePathParam("/items/{itemKey}", "itemKey", key)
				ops = append(ops, mutation.Op{
					ID:              "items.trash.empty:" + key,
					Key:             key,
					Kind:            "item_delete",
					Destructive:     true,
					ExpectedVersion: version,
					Changes:         []mutation.Change{{Field: "deleted", Add: true}},
					Apply: func() (string, any, error) {
						// The version came from the trash listing just read, so
						// an ambiguous delete reconciles like items delete does.
						_, _, status, detail, writeErr := deleteWithVersionGuard(c, path, version)
						return status, detail, writeErr
					},
				})
			}
			if len(wanted) > 0 {
				missing := make([]string, 0, len(wanted))
				for key := range wanted {
					missing = append(missing, key)
				}
				sort.Strings(missing)
				return usageErr(fmt.Errorf("not in the trash, nothing was planned: %s", strings.Join(missing, ", ")))
			}
			ops, orderErr := orderDescendantsFirst(c, ops, links)
			if orderErr != nil {
				return classifyAPIError(orderErr, flags)
			}
			for _, op := range ops {
				switch links[op.Key].itemType {
				case "note", "annotation", "attachment":
					continue
				}
				if err := requireNoteAccess(cmd.Context(), c, flags); err != nil {
					return err
				}
				break
			}
			unlisted, attachments, describeErr := describeTrashDeletes(c, ops, entries)
			if describeErr != nil {
				return classifyAPIError(describeErr, flags)
			}

			if len(ops) == 0 {
				ops = []mutation.Op{{
					ID:   "items.trash.empty:none",
					Key:  "trash",
					Kind: "item_delete",
					NoOpReason: map[string]any{
						"code":    "nothing_to_empty",
						"message": "no trashed item matches the selection",
					},
				}}
			} else if !flags.quiet {
				fmt.Fprintf(cmd.ErrOrStderr(), "%d trashed item(s) selected for permanent deletion\n", len(ops))
				if unlisted > 0 {
					fmt.Fprintf(cmd.ErrOrStderr(), "%d child item(s) outside this selection will be destroyed with them\n", unlisted)
				}
			}
			env, runErr := runMutation(cmd.Context(), flags, "items.trash.empty", ops)
			if attachments && desktop {
				env.Warnings = append(env.Warnings, uncountedAnnotationsWarning)
			}
			if env.Mode == "preview" && wantsHumanTable(cmd.OutOrStdout(), flags) {
				printTrashDeletePreview(cmd.OutOrStdout(), ops)
			}
			return renderMutationResult(cmd, flags, env, runErr, nil)
		},
	}
	cmd.Flags().StringVar(&olderThan, "older-than", "", "Only items whose dateModified is older than this age (e.g. 30d, 720h)")
	cmd.Flags().StringVar(&keysFrom, "keys-from", "", "Only these keys, read from a file or '-' for stdin (lines or JSON); each must be in the trash")
	return cmd
}

// trashEntryVersion reads the version a delete must carry from a trash row,
// whether the API nests it under data or puts it at the top.
func trashEntryVersion(raw json.RawMessage) int {
	var head struct {
		Version any `json:"version"`
		Data    struct {
			Version any `json:"version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return 0
	}
	if v := snapshotVersion(head.Version); v != 0 {
		return v
	}
	return snapshotVersion(head.Data.Version)
}
