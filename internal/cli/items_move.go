// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"slices"

	"zotio/internal/client"
	"zotio/internal/mutation"

	"github.com/spf13/cobra"
)

func newItemsMoveCmd(flags *rootFlags) *cobra.Command {
	var flagTo string
	var flagFrom string
	var keysFrom string

	cmd := &cobra.Command{
		Use:   "move [itemKey...] [--to <collectionKey>] [--from <collectionKey>]",
		Short: "Add, remove, or move item collection memberships",
		Long: `Add, remove, or move item collection memberships by collection key.

Use --to to add, --from to remove, and both together to move between collections.
Accepts many item keys, or --keys-from to read them from a file or stdin.

To file an item into a collection you know by name rather than by key (creating
the collection when it does not exist), use 'zotio items add-to-collection
<itemKey> --collection-name <name>'. That command resolves the name to a key and
then delegates the membership change here, so guards and idempotency are shared.`,
		Annotations: map[string]string{
			"mcp:read-only": "false",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			// Key-valued flags are validated here, not in the shared runner,
			// which add-to-collection also calls with an already-resolved key.
			for name, collectionKey := range map[string]string{"to": flagTo, "from": flagFrom} {
				if collectionKey == "" {
					// An unset shell variable must not turn a move into a
					// plain removal or a plain add.
					if cmd.Flags().Changed(name) {
						return usageErr(fmt.Errorf("--%s must not be empty; pass a collection key or omit the flag", name))
					}
					continue
				}
				if err := validateKeyArg("collection", collectionKey); err != nil {
					return err
				}
			}
			return runItemsMoveMutation(cmd, flags, flagFrom, flagTo, keysFrom, args)
		},
	}
	cmd.Flags().StringVar(&flagTo, "to", "", "Collection key to add item into")
	cmd.Flags().StringVar(&flagFrom, "from", "", "Collection key to remove item from")
	cmd.Flags().StringVar(&keysFrom, "keys-from", "", "Read item keys from a file, '-' for stdin, or positional args when omitted")

	return cmd
}

func runItemsMoveMutation(cmd *cobra.Command, flags *rootFlags, fromCol, toCol, keysFrom string, args []string) error {
	if fromCol == "" && toCol == "" {
		return usageErr(fmt.Errorf("at least one of --to or --from is required"))
	}
	keys, err := resolveKeys(commandContext(cmd), args, keysFrom, cmd.InOrStdin())
	if err != nil {
		return usageErr(err)
	}

	// Preview and apply read each item through the write plane, so the plan
	// reports real no-ops and a missing item exits 3 in both. The client
	// resolves the Web route without persisting or announcing it unless this
	// run applies.
	c, err := flags.newWriteClient()
	if err != nil {
		return err
	}
	ops := make([]mutation.Op, 0, len(keys))
	for _, key := range keys {
		path := replacePathParam("/items/{itemKey}", "itemKey", key)
		data, version, err := c.GetWithVersion(path, nil)
		if err != nil {
			return classifyAPIError(err, flags)
		}
		collections, err := itemCollections(data)
		if err != nil {
			return err
		}
		// Removing needs no guard: a child has no collections, so it plans a no-op.
		if toCol != "" {
			if err := refuseChildFiling(key, data); err != nil {
				return err
			}
		}

		keyCopy := key
		pathCopy := path
		fromCopy := fromCol
		toCopy := toCol
		var landed []mutation.Change
		op := mutation.Op{
			ID:              "items.move:" + keyCopy,
			Key:             keyCopy,
			Kind:            itemCollectionMutationKind(fromCol, toCol),
			ExpectedVersion: version,
			Changes:         collectionMutationChanges(collections, fromCol, toCol),
			Destructive:     false,
			// An op planned with no changes never reaches Apply, so the reason
			// has to travel with the op: a bare {"status":"no_op"} is
			// indistinguishable from a missing item or collection.
			NoOpReason: itemCollectionNoOpReason(fromCol, toCol),
			// Another client can change a membership between plan and apply, so
			// the journal and mirror record what this write changed.
			Effective: func() []mutation.Change { return landed },
			Apply: func() (status string, reason any, err error) {
				status, reason, landed, err = applyItemCollectionMoveLanded(c, pathCopy, fromCopy, toCopy)
				return status, reason, err
			},
		}
		ops = append(ops, op)
	}

	if slices.ContainsFunc(ops, func(op mutation.Op) bool {
		return slices.ContainsFunc(op.Changes, func(ch mutation.Change) bool { return ch.Add != nil })
	}) {
		if err := refuseTrashedTargets(flags, false, toCol); err != nil {
			return err
		}
	}

	env, runErr := runMutation(cmd.Context(), flags, "items.move", ops)
	return renderMutationResult(cmd, flags, env, runErr, itemMoveSingleLine(fromCol, toCol))
}

func itemCollectionMutationKind(fromCol, toCol string) string {
	if fromCol != "" && toCol != "" {
		return "collection_move"
	}
	if fromCol != "" {
		return "collection_remove"
	}
	return "collection_add"
}

func collectionMutationChanges(current []string, fromCol, toCol string) []mutation.Change {
	next, removed, added := nextItemCollections(current, fromCol, toCol)
	if sameStringSlice(current, next) {
		return nil
	}
	changes := make([]mutation.Change, 0, 2)
	if removed {
		changes = append(changes, mutation.Change{Field: "collections", Remove: fromCol})
	}
	if added {
		changes = append(changes, mutation.Change{Field: "collections", Add: toCol})
	}
	return changes
}

func applyItemCollectionMove(c *client.Client, path, fromCol, toCol string) (string, any, error) {
	status, reason, _, err := applyItemCollectionMoveLanded(c, path, fromCol, toCol)
	return status, reason, err
}

// applyItemCollectionMoveLanded is applyItemCollectionMove that also returns
// the membership changes the PATCH carried (see mutation.Op.Effective).
func applyItemCollectionMoveLanded(c *client.Client, path, fromCol, toCol string) (string, any, []mutation.Change, error) {
	// Apply by re-reading memberships and using a version precondition.
	currentData, currentVersion, err := c.GetWithVersion(path, nil)
	if err != nil {
		return "failed", err.Error(), nil, err
	}
	currentCollections, err := itemCollections(currentData)
	if err != nil {
		return "failed", err.Error(), nil, err
	}
	nextCollections, _, _ := nextItemCollections(currentCollections, fromCol, toCol)
	if sameStringSlice(currentCollections, nextCollections) {
		return "no_op", itemCollectionNoOpReason(fromCol, toCol), nil, nil
	}
	if toCol != "" {
		if err := refuseChildFiling(jsonStringField(currentData, "key"), currentData); err != nil {
			return "failed", err.Error(), nil, err
		}
	}
	status, reason, err := patchItemCollections(c, path, currentVersion, nextCollections)
	return status, reason, collectionMutationChanges(currentCollections, fromCol, toCol), err
}

// refuseChildFiling rejects filing a child item. The server applies
// "parentItem: false" to a PATCH whose collections list is not empty, so filing
// a note or attachment would silently detach it from its parent.
func refuseChildFiling(key string, data json.RawMessage) error {
	parent := jsonStringField(data, "parentItem")
	if parent == "" {
		return nil
	}
	return usageErr(fmt.Errorf("item %s is a child of %s and filing it would detach it from that parent; file the parent %s instead", key, parent, parent))
}

func patchItemCollections(c *client.Client, path string, version int, collections []string) (string, any, error) {
	// Fail closed when the version read returned 0 — see patchItemTags for the
	// hazard. Pass through to the shared guard so 412/428 map to "conflict"
	// and the If-Unmodified-Since-Version header is always present on success.
	body := map[string]any{"collections": collections}
	status, reason, err := patchWithVersionGuard(c, path, body, version)
	if err != nil {
		return status, reason, err
	}
	return status, reason, nil
}

func nextItemCollections(current []string, fromCol, toCol string) ([]string, bool, bool) {
	if fromCol != "" && fromCol == toCol {
		return append([]string(nil), current...), false, false
	}
	next := make([]string, 0, len(current)+1)
	removed := false
	for _, collection := range current {
		if fromCol != "" && collection == fromCol {
			removed = true
			continue
		}
		next = append(next, collection)
	}

	added := false
	if toCol != "" && !stringSliceContains(next, toCol) {
		next = append(next, toCol)
		added = true
	}
	return next, removed, added
}
func stringSliceContains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func sameStringSlice(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

// itemCollectionNoOpReason explains why a move changed nothing. The code is the
// stable part agents branch on; the message is the human line.
func itemCollectionNoOpReason(fromCol, toCol string) map[string]any {
	switch {
	case fromCol != "" && toCol != "":
		return map[string]any{
			"code":    "already_moved",
			"message": "collection membership already matches requested move",
			"from":    fromCol,
			"to":      toCol,
		}
	case fromCol != "":
		return map[string]any{
			"code":    "not_in_source_collection",
			"message": "item not in source collection",
			"from":    fromCol,
		}
	default:
		return map[string]any{
			"code":    "already_member",
			"message": "already in target collection",
			"to":      toCol,
		}
	}
}

func itemMoveSingleLine(fromCol, toCol string) func(mutation.Envelope) string {
	return func(env mutation.Envelope) string {
		status := "would move"
		if fromCol != "" && toCol == "" {
			status = "would remove"
		}
		if env.Mode == "apply" {
			status = "moved"
			if fromCol != "" && toCol == "" {
				status = "removed"
			}
			if env.Result != nil && len(env.Result.Items) == 1 {
				switch env.Result.Items[0].Status {
				case "no_op":
					return itemMoveNoOpLine(env, fromCol, toCol)
				case "conflict", "failed", "not_attempted", "skipped":
					status = env.Result.Items[0].Status
				}
			}
		} else if len(env.Plan.Operations) == 1 && len(env.Plan.Operations[0].Changes) == 0 {
			return itemMoveNoOpLine(env, fromCol, toCol)
		}

		key := "item"
		if len(env.Plan.Operations) == 1 {
			key = env.Plan.Operations[0].Key
		}
		if fromCol != "" && toCol != "" {
			line := fmt.Sprintf("%s %s: %s → %s", status, key, fromCol, toCol)
			if len(env.Plan.Operations) == 1 && !movesOutOf(env.Plan.Operations[0].Changes) {
				line += fmt.Sprintf(" (it was not in %s)", fromCol)
			}
			return line
		}
		if fromCol != "" {
			return fmt.Sprintf("%s %s from %s", status, key, fromCol)
		}
		return fmt.Sprintf("%s %s → %s", status, key, toCol)
	}
}

func movesOutOf(changes []mutation.Change) bool {
	return slices.ContainsFunc(changes, func(ch mutation.Change) bool { return ch.Remove != nil })
}

func itemMoveNoOpLine(env mutation.Envelope, fromCol, toCol string) string {
	key := "item"
	if len(env.Plan.Operations) == 1 {
		key = env.Plan.Operations[0].Key
	}
	if fromCol != "" && toCol != "" {
		return fmt.Sprintf("%s already matches %s → %s", key, fromCol, toCol)
	}
	if fromCol != "" {
		return fmt.Sprintf("%s already absent from %s", key, fromCol)
	}
	return fmt.Sprintf("%s already in %s", key, toCol)
}

func itemCollections(data json.RawMessage) ([]string, error) {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, fmt.Errorf("parsing item response: %w", err)
	}
	dataObj, ok := obj["data"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("item response missing data object")
	}
	rawCollections, ok := dataObj["collections"].([]any)
	if !ok {
		return []string{}, nil
	}
	collections := make([]string, 0, len(rawCollections))
	for _, raw := range rawCollections {
		if collection, ok := raw.(string); ok && collection != "" {
			collections = append(collections, collection)
		}
	}
	return collections, nil
}
