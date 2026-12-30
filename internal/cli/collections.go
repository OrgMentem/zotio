// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/mutation"
	"zotio/internal/store"
)

func newCollectionsCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "collections",
		Short: "Manage collections in your Zotero library",
		Long: `Manage collections in your Zotero library.

This group covers the collections themselves (create, update, move, delete,
list, export); it does not add items to a collection. To add an item, use
'zotio items move --to <collectionKey>' (by key, also --from and --keys-from
for many items at once) or 'zotio items add-to-collection <itemKey>
--collection-name <name>' (by name, creating the collection if it does not
exist yet).`,
	}

	cmd.AddCommand(newCollectionsCreateCmd(flags))
	cmd.AddCommand(newCollectionsDeleteCmd(flags))
	cmd.AddCommand(newCollectionsGetCmd(flags))
	cmd.AddCommand(newCollectionsItemsCmd(flags))
	cmd.AddCommand(newCollectionsListCmd(flags))
	cmd.AddCommand(newCollectionsBundleCmd(flags))
	// Register collection citation-gap discovery.
	cmd.AddCommand(newCollectionsGapsCmd(flags))
	cmd.AddCommand(newCollectionsExportCmd(flags))
	cmd.AddCommand(newCollectionsMoveCmd(flags))
	cmd.AddCommand(newCollectionsStatsCmd(flags))
	cmd.AddCommand(newCollectionsSubcollectionsCmd(flags))
	cmd.AddCommand(newCollectionsTagsCmd(flags))
	cmd.AddCommand(newCollectionsTopCmd(flags))
	cmd.AddCommand(newCollectionsUpdateCmd(flags))
	return cmd
}

func validateCollectionWindow(limit, start int) error {
	if err := validateLimitFlag("--limit", limit); err != nil {
		return err
	}
	if start < 0 {
		return usageErr(fmt.Errorf("invalid --start %d: must be 0 or greater", start))
	}
	return nil
}

// verifyCollectionExists reads /collections/<key> through the caller's data
// source and maps a miss to exit 3. Zotero's local API answers
// /collections/<bad>/items with the whole library instead of a 404, so every
// collection-scoped command runs this first. c may be nil under
// --data-source local, which never touches the client.
func verifyCollectionExists(ctx context.Context, c *client.Client, flags *rootFlags, key string) (context.Context, *rootFlags, error) {
	path := replacePathParam("/collections/{collectionKey}", "collectionKey", key)
	_, prov, err := resolveRead(ctx, c, flags, "collections", false, path, map[string]string{}, nil)
	if err == nil {
		// A fallback proved the key only in the mirror. If the desktop
		// comes back now it might not have that key at all.
		if prov.Source == "local" && flags.dataSource != "local" {
			// The live attempt can consume the deadline. Continue the
			// fallback without it, but never detach an explicit cancellation.
			if ctx.Err() == context.DeadlineExceeded {
				ctx = context.WithoutCancel(ctx)
			}
			local := *flags
			local.dataSource = "local"
			return ctx, &local, nil
		}
		return ctx, flags, nil
	}
	var typed *cliError
	if errors.As(err, &typed) {
		return ctx, nil, err
	}
	msg := err.Error()
	if strings.Contains(msg, "not found in local store") {
		return ctx, nil, notFoundErr(collectionMissingFromMirror(key))
	}
	if strings.Contains(msg, "no local data") {
		return ctx, nil, preconditionErr(err)
	}
	return ctx, nil, classifyAPIError(err, flags)
}

// verifyMirrorCollectionExists is verifyCollectionExists for the commands that
// read the local mirror only.
func verifyMirrorCollectionExists(ctx context.Context, db *store.Store, key string) error {
	if _, err := db.GetContext(ctx, "collections", key); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Same rule as a keyed mirror read: a key absent from a synced
			// mirror does not exist there (exit 3); collections that were
			// never synced say nothing about the key (exit 9).
			if _, lastSynced, _, syncErr := db.GetSyncStateContext(ctx, "collections"); syncErr != nil {
				return fmt.Errorf("checking the collections sync state: %w", syncErr)
			} else if lastSynced.IsZero() {
				return preconditionErr(fmt.Errorf("no local data for %q. Run '%s' first", "collections", syncCommandFor("zotio sync")))
			}
			return notFoundErr(collectionMissingFromMirror(key))
		}
		return fmt.Errorf("checking collection %s in the local mirror: %w", key, err)
	}
	return nil
}

func collectionMissingFromMirror(key string) error {
	return fmt.Errorf("collection %q not found in the local mirror; run '%s' if it was created recently", key, syncCommandFor("zotio sync"))
}

// printCollectionsRead renders a collection read for every output mode: the
// provenance envelope for JSON, a table on a terminal, the standard pipeline
// otherwise.
func printCollectionsRead(cmd *cobra.Command, flags *rootFlags, data json.RawMessage, prov DataProvenance) error {
	out := cmd.OutOrStdout()
	if flags.quiet {
		return nil
	}
	// The existence check may have pinned an automatic read to the mirror.
	// This is still a fallback, not an explicit --data-source local request.
	if prov.Source == "local" && flags.dataSource != "local" && prov.Reason == "user_requested" {
		prov.Reason = "api_unreachable"
	}
	printProvenance(cmd, countResultItems(data), prov)
	if wantsJSONEnvelope(out, flags) {
		filtered, err := applyFieldFlags(data, flags)
		if err != nil {
			return err
		}
		wrapped, err := wrapWithProvenance(filtered, prov)
		if err != nil {
			return err
		}
		return printOutput(out, wrapped, true)
	}
	if wantsHumanTable(out, flags) {
		var items []map[string]any
		if json.Unmarshal(data, &items) == nil && len(items) > 0 {
			if err := printAutoTable(out, items); err != nil {
				return err
			}
			printListNarrowHint(cmd, len(items))
			return nil
		}
	}
	return printOutputWithFlags(out, data, flags)
}

// collectionWriteLine words a one-operation collection write for a terminal.
func collectionWriteLine(wouldVerb, doneVerb string) func(mutation.Envelope) string {
	return func(env mutation.Envelope) string {
		key := ""
		if len(env.Plan.Operations) == 1 {
			key = env.Plan.Operations[0].Key
			if env.Plan.Operations[0].Kind == "collection_delete" {
				for _, change := range env.Plan.Operations[0].Changes {
					switch change.Field {
					case "name":
						key += fmt.Sprintf(" %q", change.Remove)
					case "items":
						key += fmt.Sprintf(" (%v items)", change.Remove)
					case "subcollections":
						qualifier := ""
						if env.Plan.Operations[0].Detail["subcollections_exact"] == false {
							qualifier = "at least "
						}
						key += fmt.Sprintf(" (%s%v subcollections)", qualifier, change.Remove)
					}
				}
			}
		}
		if env.Mode == "apply" && env.Result != nil && len(env.Result.Items) == 1 {
			item := env.Result.Items[0]
			if item.Key != "" {
				key = item.Key
			}
			if item.Status != "applied" {
				return fmt.Sprintf("%s collection %s", item.Status, key)
			}
			return fmt.Sprintf("%s collection %s", doneVerb, key)
		}
		if len(env.Plan.Operations) == 1 && env.Plan.Operations[0].NoOpReason != nil {
			return "no_op collection " + key
		}
		return fmt.Sprintf("would %s collection %s", wouldVerb, key)
	}
}

// readCollectionVersion reads one collection from the write plane and returns
// its version. Previews and applies both run it before the plan is built, so a
// missing collection is exit 3 and the plan carries the version the apply's
// If-Unmodified-Since-Version guard will use.
func readCollectionVersion(c *client.Client, flags *rootFlags, key string) (int, error) {
	_, version, err := readCollection(c, flags, key)
	return version, err
}

func readCollection(c *client.Client, flags *rootFlags, key string) (json.RawMessage, int, error) {
	path := replacePathParam("/collections/{collectionKey}", "collectionKey", key)
	data, version, err := c.GetWithVersion(path, nil)
	if err != nil {
		return nil, 0, classifyAPIError(err, flags)
	}
	if version <= 0 {
		return nil, 0, apiErr(fmt.Errorf("reading collection version for %s: response did not include a version", key))
	}
	return data, version, nil
}

// refuseTrashedTargets refuses to file items into a collection in the trash,
// where nobody would see them. missingOK leaves a collection the write plane
// does not have to the write itself. It reads the plane the write lands on, so
// it needs no running desktop and sees what the write would.
func refuseTrashedTargets(flags *rootFlags, missingOK bool, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	c, err := flags.newSelectionClient()
	if err != nil {
		return err
	}
	if missingOK && c.ResolveWriteBase != nil {
		return nil // no key: the create names what is missing
	}
	c.NoCache = true
	c.DryRun = false
	for _, target := range keys {
		// The Web API flags only the topmost trashed collection. Cache a
		// target only after its whole ancestry has passed the check.
		seen := map[string]bool{}
		for key := target; key != "" && !flags.checkedTargets[flags.group+"/"+key]; {
			if seen[key] {
				return collectionCycleErr(key)
			}
			seen[key] = true
			data, _, err := c.GetWithVersion(replacePathParam("/collections/{collectionKey}", "collectionKey", key), nil)
			if missingOK && key == target && isNotFoundOrLag(err) {
				break
			}
			if err != nil {
				return classifyAPIError(err, flags)
			}
			if itemAlreadyTrashed(data) {
				return trashedTargetErr(key)
			}
			key = jsonStringField(data, "parentCollection")
		}
		for key := range seen {
			flags.rememberTarget(key)
		}
	}
	return nil
}

func (flags *rootFlags) rememberTarget(key string) {
	if flags.checkedTargets == nil {
		flags.checkedTargets = map[string]bool{}
	}
	flags.checkedTargets[flags.group+"/"+key] = true
}

var errTrashedTarget = errors.New("is in the trash, so items filed there would be out of sight; restore it in Zotero first or name another collection")

func trashedTargetErr(key string) error {
	return usageErr(fmt.Errorf("collection %s %w", key, errTrashedTarget))
}

func collectionCycleErr(key string) error {
	return preconditionErr(fmt.Errorf("collection %s occurs twice in its parent chain; resolve the cycle in Zotero before writing", key))
}

func validateCollectionParentField(parent any) error {
	if parent == nil || parent == false {
		return nil
	}
	key, ok := parent.(string)
	if !ok {
		return usageErr(errors.New("parentCollection must be a collection key or false for top-level"))
	}
	return validateKeyArg("collection", key)
}

// checkCollectionParent reads parent and its ancestors on the write plane and
// refuses a move of moved under itself or a descendant: the server answers the
// latter by silently moving the descendant to the top level. A trashed
// collection anywhere on the way up is refused too. A create passes no moved.
func checkCollectionParent(c *client.Client, flags *rootFlags, moved, parent string) error {
	// A cached chain could predate the move that would close the cycle.
	c.NoCache = true
	seen := map[string]bool{}
	for key := parent; key != ""; {
		if seen[key] {
			return collectionCycleErr(key)
		}
		if key == moved {
			return usageErr(fmt.Errorf("cannot move collection %s under %s: the new parent is the collection itself or one of its descendants", moved, parent))
		}
		seen[key] = true
		data, _, err := readCollection(c, flags, key)
		if err != nil {
			return err
		}
		if itemAlreadyTrashed(data) {
			return usageErr(fmt.Errorf("collection %s is in the trash, so a collection under %s would be out of sight and go with it; restore it in Zotero first or name another parent", key, parent))
		}
		key = jsonStringField(data, "parentCollection")
	}
	return nil
}

// preferApplyErr keeps the classified error of the write that failed (its HTTP
// class, its message) over the engine's generic "mutation incomplete". Exit 13
// stays: it means part of the run applied, which only the engine knows. The
// journal barrier stays too (isJournalBarrier): it outranks the failed write.
func preferApplyErr(runErr, applyErr error) error {
	if runErr == nil || applyErr == nil || isJournalBarrier(runErr) {
		return runErr
	}
	var typed *cliError
	if errors.As(runErr, &typed) && typed.code == 13 {
		return degradedErr(applyErr)
	}
	return applyErr
}
