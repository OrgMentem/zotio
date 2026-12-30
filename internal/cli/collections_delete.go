// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
)

func newCollectionsDeleteCmd(flags *rootFlags) *cobra.Command {

	cmd := &cobra.Command{
		Use:     "delete <collectionKey>",
		Short:   "Permanently delete a collection and its subcollections (items stay in the library)",
		Long:    "Irreversible. Requires --allow-destructive; add --yes to apply. Preview first with --allow-destructive alone.\nWithout --allow-destructive the command is refused, not previewed.",
		Example: "  zotio collections delete ABCD2345 --allow-destructive\n  zotio collections delete ABCD2345 --allow-destructive --yes",
		Annotations: map[string]string{
			"zotio:endpoint": "collections.delete",
			"zotio:method":   "DELETE",
			"zotio:path":     "/collections/{collectionKey}",
		},
		// One key per run. Cobra's default for a command with no subcommands is
		// ArbitraryArgs, so `collections delete K1 K2` used to delete K1 and drop
		// K2 on the floor: the path, the op id and the whole envelope are built
		// from args[0] alone, and nothing reported the ignored keys. A
		// destructive command must not silently do less than it was asked, and a
		// missing key is a usage error, not a help request that exits 0.
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := replacePathParam("/collections/{collectionKey}", "collectionKey", args[0])
			// Preview and apply run the same read from the write plane. A 404 is
			// a hard failure by default, not a no-op: the response cannot
			// distinguish a genuinely absent key from a collection created moments
			// ago that has not yet propagated to this plane, and reporting success
			// in that window would falsely tell the caller a live collection is
			// gone (see N4-2, the identical bug in items delete). --ignore-missing
			// is the caller's explicit opt-in to accept that risk for idempotent
			// retries. A collection in the trash is not permanently deleted.
			c, err := flags.newWriteClient()
			if err != nil {
				return err
			}
			// What the delete destroys must not come from a cached page.
			c.NoCache = true
			// Each says why the planned subcollection count is only a minimum.
			var countWarnings []string
			// Add (not Remove) and a bool, not the key string: the mirror is keyed
			// by item key, so a non-string Add guarantees applyChangeToItemData
			// refuses to replay a collection key onto an item, and a bool never
			// satisfies reverse.go's string-scalar inversion check either.
			op := mutation.Op{
				ID:          "collections.delete:" + args[0],
				Key:         args[0],
				Kind:        "collection_delete",
				Changes:     []mutation.Change{{Field: "collection", Add: true}},
				Destructive: true,
			}
			body, version, err := c.GetWithVersion(path, nil)
			if err != nil {
				if !flags.ignoreMissing || !isNotFoundOrLag(err) {
					return classifyAPIError(err, flags)
				}
				op.Changes = nil
				op.Destructive = false
				op.NoOpReason = map[string]any{
					"code":    "already_deleted",
					"message": "collection does not exist on the write plane; --ignore-missing treats this as already done",
				}
			} else {
				if version <= 0 && resolveMutationMode(flags).Apply {
					return apiErr(fmt.Errorf("reading collection version for %s: response did not include a version", args[0]))
				}
				var collection struct {
					Data struct {
						Name string `json:"name"`
					} `json:"data"`
					Meta struct {
						NumItems       int  `json:"numItems"`
						NumCollections *int `json:"numCollections"`
					} `json:"meta"`
				}
				if decodeErr := json.Unmarshal(body, &collection); decodeErr != nil {
					return apiErr(fmt.Errorf("decoding collection: %w", decodeErr))
				}
				// The delete destroys the whole subtree. numCollections counts
				// direct children only and can leave out those in the trash, so
				// even a zero does not replace the listing.
				descendants, verified, countErr := fetchSubcollectionKeys(c, args[0], collection.Meta.NumCollections)
				if countErr != nil {
					return classifyAPIError(countErr, flags)
				}
				op.Changes = append(op.Changes,
					mutation.Change{Field: "name", Remove: collection.Data.Name},
					mutation.Change{Field: "items", Remove: collection.Meta.NumItems},
					mutation.Change{Field: "subcollections", Remove: len(descendants)})
				if isLocalZoteroAPI(c.BaseURL) {
					countWarnings = append(countWarnings, uncountedSubcollectionsWarning)
				}
				if !verified {
					countWarnings = append(countWarnings, unverifiedSubcollectionsWarning)
				}
				if len(countWarnings) > 0 {
					op.Detail = map[string]any{"subcollections_exact": false}
				}
			}
			// A successful preview read need not resolve the write precondition.
			op.ExpectedVersion = max(version, 0)
			op.Apply = func() (string, any, error) {
				// Zotero requires If-Unmodified-Since-Version on DELETE (HTTP 428
				// without it).
				_, _, status, detail, delErr := deleteWithVersionGuard(c, path, version)
				if delErr != nil {
					if flags.ignoreMissing && isNotFoundOrLag(delErr) {
						return "no_op", map[string]any{
							"code":    "already_deleted",
							"message": "collection was removed between the version read and the write; --ignore-missing treats this as already done",
						}, nil
					}
					return status, detail, delErr
				}
				return status, detail, nil
			}
			env, runErr := runMutation(cmd.Context(), flags, "collections.delete", []mutation.Op{op})
			env.Warnings = append(env.Warnings, countWarnings...)
			return renderMutationResult(cmd, flags, env, runErr, collectionWriteLine("delete", "deleted"))
		},
	}

	return cmd
}

// The desktop API leaves trashed subcollections out of numCollections and of
// every listing, and no parameter adds them. Its delete erases them all the
// same, so a count read there is only a lower bound. The Web API lists them.
const uncountedSubcollectionsWarning = "the subcollection count is a minimum: Zotero desktop does not list subcollections in the trash, and deleting the collection destroys them too; to count them, preview with a Zotero Web API key and without --via local"

// A listing without Total-Results cannot show that it is whole, and
// numCollections is no substitute because it can leave out the trash.
const unverifiedSubcollectionsWarning = "the subcollection count is a minimum: the server sent no Total-Results for at least one subcollection listing, so zotio cannot verify that the listing is complete, and deleting the collection also destroys any subcollection that is missing from it"

// fetchSubcollectionKeys returns every descendant that the plane lists, trashed
// ones included, for a permanent delete. verified is false when any listing of
// the subtree came without Total-Results. reported is the numCollections of key,
// nil when the server sent none. One walk keeps the same library version across
// the entire subtree. A listing shorter than the reported count, or a
// collection that occurs twice, would make the count wrong and is refused.
func fetchSubcollectionKeys(c collectionExportClient, key string, reported *int) (keys []string, verified bool, err error) {
	w := collectionWalk{c: c}
	verified = true
	seen := map[string]bool{key: true}
	queue := []string{key}
	counts := map[string]int{}
	if reported != nil {
		counts[key] = *reported
	}
	for i := 0; i < len(queue); i++ {
		parent := queue[i]
		children, complete, err := w.subcollections(parent)
		if err != nil {
			return nil, false, err
		}
		verified = verified && complete
		if len(children) < counts[parent] {
			return nil, false, preconditionErr(fmt.Errorf("collection %s reports %d subcollections but Zotero listed %d, so what the delete would destroy is unknown; the library may have changed, rerun the command", parent, counts[parent], len(children)))
		}
		for _, child := range children {
			childKey := subcollectionKey(child)
			if seen[childKey] {
				return nil, false, preconditionErr(fmt.Errorf("collection %s occurs twice in the tree below %s, so what the delete would destroy is unknown; the library may have changed, rerun the command", childKey, key))
			}
			seen[childKey] = true
			queue = append(queue, childKey)
			meta, _ := child["meta"].(map[string]any)
			if count, ok := meta["numCollections"].(float64); ok {
				counts[childKey] = int(count)
			}
		}
	}
	return queue[1:], verified, nil
}
