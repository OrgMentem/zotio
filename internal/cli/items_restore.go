// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"slices"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

func newItemsRestoreCmd(flags *rootFlags) *cobra.Command {
	var keysFrom string

	cmd := &cobra.Command{
		Use:         "restore <itemKey...> | --keys-from <file|->",
		Short:       "Restore one or more trashed items",
		Long:        "Restore trashed items. Pass one or more item keys, or --keys-from (a file or '-' for stdin). Each key is its own version-guarded write inside one plan and one journal run. Positional keys and --keys-from cannot be combined.",
		Example:     "  zotio items restore ABCD2345\n  zotio items restore --keys-from keys.txt --yes",
		Annotations: map[string]string{"zotio:method": "PATCH", "zotio:path": "/items/{itemKey}"},
		// Positional keys or --keys-from, never both and never none: resolveKeys
		// refuses the mix and an empty list as usage errors, so a restore cannot
		// silently do less than it was asked.
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			keys, keysErr := resolveTrashKeys(commandContext(cmd), args, keysFrom, cmd.InOrStdin())
			if keysErr != nil {
				return keysErr
			}

			// Route through the write target so the version GET and the PATCH hit the
			// same library under hybrid routing: an item just created on the web and
			// not yet synced locally still resolves. Preview and apply run the same
			// read, so a missing key exits 3 in both. The route is resolved without
			// persisting or announcing it unless this run applies.
			c, clientErr := flags.newWriteClient()
			if clientErr != nil {
				return clientErr
			}

			var applyErr error
			parents := map[string]string{} // target key to its parent
			ops := make([]mutation.Op, 0, len(keys))
			for _, key := range keys {
				path := replacePathParam("/items/{itemKey}", "itemKey", key)
				// Zotero requires If-Unmodified-Since-Version for key-based writes
				// (PATCH returns HTTP 428 without it). Unlike items delete, a 404
				// here is NOT a no-op: delete's target state ("gone") is already
				// satisfied when the item is missing, but restore's ("present and
				// undeleted") can never be reached, so it is a genuine error.
				body, version, verErr := c.GetWithVersion(path, nil)
				if verErr != nil {
					return classifyAPIError(verErr, flags)
				}
				if version <= 0 {
					return apiErr(fmt.Errorf("reading item version for %s: response did not include a version", key))
				}
				if link := parseItemLink(body); link.parent != "" {
					parents[key] = link.parent
				}
				// A live item must not report an applied restore: `journal undo`
				// inverts every applied restore and would trash it. A body that
				// does not say still gets the restore.
				if trashed, readable := itemTrashState(body); readable && !trashed {
					ops = append(ops, mutation.Op{
						ID:              "items.restore:" + key,
						Key:             key,
						Kind:            "item_restore",
						ExpectedVersion: version,
						NoOpReason: map[string]any{
							"code":    "not_trashed",
							"message": "item is not in the trash; there is nothing to restore",
						},
					})
					continue
				}
				ops = append(ops, mutation.Op{
					ID:              "items.restore:" + key,
					Key:             key,
					Kind:            "item_restore",
					ExpectedVersion: version,
					// Boolean on purpose: keeps the mirror from replaying the
					// restore and lets the field stay out of reverse.go's reversibleFields.
					Changes: []mutation.Change{{Field: "deleted", Remove: true}},
					Apply: func() (string, any, error) {
						status, detail, patchErr := patchWithVersionGuard(c, path, map[string]any{"deleted": 0}, version)
						if patchErr != nil {
							applyErr = classifyAPIError(patchErr, flags)
						}
						return status, detail, patchErr
					},
				})
			}
			hidden := stillHiddenAfterRestore(c, keys, parents)
			// Shared envelope, not a bespoke {action,resource,key,status,success}
			// shape: .result.items[i] works for every other mutation.
			env, runErr := runMutation(cmd.Context(), flags, "items.restore", ops)
			env.Warnings = append(env.Warnings, hidden...)
			return renderMutationResult(cmd, flags, env, preferApplyErr(runErr, applyErr), nil)
		},
	}
	cmd.Flags().StringVar(&keysFrom, "keys-from", "", "Read item keys from a file or '-' for stdin (lines or JSON), instead of positional keys")

	return cmd
}

// stillHiddenAfterRestore warns about each target whose parent, or the parent
// of its parent, is in the trash and not restored in the same run. Such an item
// is neither visible nor listed in the trash, and emptying the trash destroys
// it with that parent. A parent that cannot be read does not stop the restore.
func stillHiddenAfterRestore(c *client.Client, keys []string, parents map[string]string) []string {
	links := map[string]itemLink{}
	trashed := map[string]bool{}
	var warnings []string
	for _, key := range keys {
		// An annotation lies two levels down.
		for parent, depth := parents[key], 0; parent != "" && depth < 2; depth++ {
			if _, read := links[parent]; !read {
				body, _, err := c.GetWithVersion(replacePathParam("/items/{itemKey}", "itemKey", parent), nil)
				if err != nil && !isNotFoundOrLag(err) {
					warnings = append(warnings, fmt.Sprintf("could not check whether the parent %s of %s is in the trash: %v", parent, key, err))
				}
				links[parent] = parseItemLink(body)
				trashed[parent] = itemAlreadyTrashed(body)
			}
			if trashed[parent] && !slices.Contains(keys, parent) {
				warnings = append(warnings, fmt.Sprintf("%s stays out of sight because its parent %s is in the trash, and emptying the trash would destroy it; restore %s too", key, parent, parent))
				break
			}
			parent = links[parent].parent
		}
	}
	return warnings
}
