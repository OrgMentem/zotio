// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
)

func newCreatorsRenameCmd(flags *rootFlags) *cobra.Command {
	var flagFrom string
	var flagTo string
	var flagScope string

	cmd := &cobra.Command{
		Use:   "rename --from <oldName> --to <newName>",
		Short: "Rename a creator display name across matching items",
		Long: `Rename a creator's display name across every item in scope that carries it.

This is the fix half of creators audit: run creators audit first to find variant
groups, then apply the rename it suggests (or any alias/canonical pair of your
own choosing) with this command.

The rename PATCHes each affected item with its full creators array and a
version precondition, preserving creatorType, creator order, and unrelated
creators. It handles both creator shapes: firstName/lastName and a single name
field.

A display name does not say where the surname starts. Write --to as
"Last, First" to set the split. Otherwise a record takes the split that records
already named --to store, then keeps its own surname when --to ends with it. A
single-field or surname-only name stays in one field, where a
comma reads as "Last, First" the next time. Renaming a name to itself
changes nothing.`,
		Example: `  # Without --allow-destructive the preview is refused (ok:false, destructive_opt_in_required)
  zotio creators rename --from "Adam J Rock" --to "Adam J. Rock" --allow-destructive
  zotio creators rename --from "Adam J Rock" --to "Adam J. Rock" --allow-destructive --yes
  zotio creators rename --from "Adam J Rock" --to "Adam J. Rock" --scope collection:ABCD2345 --allow-destructive`,
		Args:    cobra.NoArgs,
		PreRunE: func(cmd *cobra.Command, _ []string) error { return validateCreatorsRenameUsage(cmd) },
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireMirrorOnlySource(flags, cmd.CommandPath()); err != nil {
				return err
			}

			rawDB, err := openStoreForRead(cmd.Context(), "zotio")
			if err != nil {
				return fmt.Errorf("opening local database: %w", err)
			}
			if rawDB == nil {
				return preconditionErr(fmt.Errorf("no local data. Run '%s' first", syncCommandFor("zotio sync")))
			}
			defer rawDB.Close()
			db := localQueryStore{rawDB}

			spec, err := parseScopeSpec(flagScope)
			if err != nil {
				return usageErr(err)
			}
			scope, err := resolveScopeLive(cmd.Context(), flags, db, spec)
			if err != nil {
				return err
			}
			if scope.Precondition != "" {
				return scopePreconditionErr(cmd.Context(), cmd.OutOrStdout(), flags, commandRegistryPath(cmd), scope)
			}

			itemKeys, err := creatorRenameCandidateItems(db, scope, flagFrom)
			if err != nil {
				return fmt.Errorf("finding items for creator %q: %w", flagFrom, err)
			}

			plans := []creatorAuditFixPlan{{alias: flagFrom, canonical: flagTo, itemKeys: itemKeys}}
			// The whole library says how --to divides, not only --scope.
			library, err := queryCreatorAuditOccurrences(db, scopeResult{All: true})
			if err != nil {
				return fmt.Errorf("querying creators: %w", err)
			}
			var renameApply func(creatorRenameUpdate) (string, any, error)
			ops, err := buildCreatorAuditFixOps(db, plans, creatorNameSplits(library), func(update creatorRenameUpdate) (string, any, error) {
				if renameApply == nil {
					err := errors.New("write client not initialized")
					return "failed", err.Error(), err
				}
				return renameApply(update)
			})
			if err != nil {
				return err
			}

			if resolveMutationMode(flags).Apply && len(ops) > 0 {
				c, err := flags.newWriteClient()
				if err != nil {
					return err
				}
				renameApply = func(update creatorRenameUpdate) (string, any, error) {
					return applyCreatorRenameUpdate(c, update)
				}
			}
			if len(itemKeys) == 0 {
				ops = []mutation.Op{{
					ID:   "creators.rename:" + flagFrom,
					Key:  flagFrom,
					Kind: "creator_rename",
					NoOpReason: map[string]any{
						"code":    "creator_not_found",
						"message": fmt.Sprintf("no item in scope %s has a creator displayed as %q; creators audit prints the exact display names", flagScope, flagFrom),
						"from":    flagFrom,
					},
				}}
			}

			env, runErr := runMutation(cmd.Context(), flags, "creators.rename", ops)
			if len(itemKeys) == 0 {
				env.Warnings = append(env.Warnings, fmt.Sprintf("creator_not_found: no item in scope %s has a creator displayed as %q; creators audit prints the exact display names", flagScope, flagFrom))
			}
			if scope.LocalEvaluation != "" {
				env.Warnings = append(env.Warnings, scope.LocalEvaluation)
			}
			return renderMutationResult(cmd, flags, env, runErr, creatorRenameSingleLine(flagFrom, flagTo))
		},
	}
	cmd.Flags().StringVar(&flagFrom, "from", "", "Old creator display name")
	cmd.Flags().StringVar(&flagTo, "to", "", "New creator display name")
	cmd.Flags().StringVar(&flagScope, "scope", scopeFlagDefaultLibrary, scopeFlagUsage)
	return cmd
}

// creatorRenameCandidateItems finds every item in scope with a creator whose
// display name exactly matches name, reusing the same occurrence query and
// name-parsing rules creators audit groups against, so `creators rename`
// finds precisely what `creators audit` reported.
func creatorRenameCandidateItems(db localQueryStore, scope scopeResult, name string) (map[string]bool, error) {
	occurrences, err := queryCreatorAuditOccurrences(db, scope)
	if err != nil {
		return nil, err
	}
	itemKeys := make(map[string]bool)
	for _, occ := range occurrences {
		if occ.DisplayName == name {
			itemKeys[occ.ItemKey] = true
		}
	}
	return itemKeys, nil
}

func creatorRenameSingleLine(oldName, newName string) func(mutation.Envelope) string {
	return func(env mutation.Envelope) string {
		if len(env.Plan.Operations) == 1 && env.Plan.Operations[0].NoOpReason != nil {
			return fmt.Sprintf("creator_not_found: no item has a creator displayed as %q; creators audit prints the exact display names", oldName)
		}
		if line, ok := oneOpOutcome(env); ok {
			return line
		}
		action := "would rename"
		if env.Mode == "apply" {
			action = "renamed"
		}
		return fmt.Sprintf("%s creator %s -> %s in %d item(s)", action, oldName, newName, env.Plan.Summary.Planned)
	}
}
