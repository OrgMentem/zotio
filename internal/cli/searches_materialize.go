// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"zotio/internal/client"
	"zotio/internal/mutation"

	"github.com/spf13/cobra"
)

func newSearchesMaterializeCmd(flags *rootFlags) *cobra.Command {
	var toCollection string
	var prune bool

	cmd := &cobra.Command{
		Use:   "materialize <searchKey> --to <collectionKey> [--prune]",
		Short: "Refresh a collection from a saved search, optionally removing stale members",
		Long: `Refresh a collection from a saved search. Add only missing items; report
unchanged and stale members. By default, leave stale members in the collection.
Use --prune to remove stale members; writes still require --yes. Refuse to prune
when no fileable search items would empty a non-empty collection. Child items
cannot be filed; add their parents to the saved search instead.

No search-to-collection binding is stored. For a scheduled refresh, put this
command in refresh.json, then run 'zotio watch --workflow refresh.json --yes'
after each sync (or run 'zotio workflow run refresh.json --yes').`,
		Annotations: map[string]string{
			"mcp:read-only": "false",
		},
		Args:    cobra.ExactArgs(1),
		PreRunE: validateSearchesMaterializeUsage,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSearchesMaterializeMutation(cmd, flags, args[0], toCollection, prune)
		},
	}
	cmd.Flags().StringVar(&toCollection, "to", "", "Collection key to refresh from saved-search items")
	cmd.Flags().BoolVar(&prune, "prune", false, "Remove collection members absent from the saved search (requires --yes to apply)")
	return cmd
}

func runSearchesMaterializeMutation(cmd *cobra.Command, flags *rootFlags, searchKey, toCollection string, prune bool) error {
	readClient, err := flags.newClient()
	if err != nil {
		return err
	}
	// Both memberships decide what the apply removes, so a cached page (up to
	// 5 minutes old) would plan a removal against a cohort that has since
	// changed in Zotero desktop, which no zotio mutation invalidates. Set
	// here, as resolveScopeLive does for the same endpoint.
	readClient.NoCache = true

	// Both sets come from the configured read plane. /collections/{key}/items
	// covers every item the collection endpoint returns; /items/top would
	// omit child rows and cannot scope to this collection. Zotero can return
	// child attachments despite their empty data.collections; only explicit
	// memberships count. Apply-time reads and PATCHes use the write plane.
	searchPath := "/searches/" + url.PathEscape(searchKey) + "/items"
	search, err := searchesFetchAllItems(cmd.Context(), readClient, searchPath, "saved search "+searchKey)
	if err != nil {
		if isAPIStatus(err, http.StatusNotFound) {
			// A missing search is not a missing Zotero: the desktop answered.
			return classifyAPIError(fmt.Errorf("saved search %s not found: %w", searchKey, err), flags)
		}
		if isNetworkError(err) {
			return emitPreconditionUnmetWithRemediation(cmd.OutOrStdout(), flags, "searches materialize", preconditionLiveLocalAPI,
				fmt.Sprintf("saved search %s could not be executed, so no membership is known to materialize: %v", searchKey, err),
				remediationFor(cmd.Context(), flags, preconditionLiveLocalAPI))
		}
		return classifyAPIError(err, flags)
	}
	// The local API answers /collections/<unknown>/items with the whole
	// library, so a mistyped target would read as an empty collection and
	// every search hit would be planned as an add. Ask for the collection
	// itself first: a missing one exits 3.
	target, err := readClient.GetContext(cmd.Context(), "/collections/"+url.PathEscape(toCollection), nil)
	if err != nil {
		return classifyAPIError(fmt.Errorf("cannot read target collection %s; refusing refresh: %w", toCollection, err), flags)
	}
	trashed, readable := itemTrashState(target)
	if !readable || jsonStringField(target, "key") != toCollection {
		return apiErr(fmt.Errorf("cannot read target collection %s: invalid collection response; refusing refresh", toCollection))
	}
	collectionPath := "/collections/" + url.PathEscape(toCollection) + "/items"
	collection, err := searchesFetchAllItems(cmd.Context(), readClient, collectionPath, "collection "+toCollection)
	if err != nil {
		return classifyAPIError(fmt.Errorf("cannot read target collection %s membership; refusing refresh: %w", toCollection, err), flags)
	}
	// Even two individually stable walks can straddle a change. An item that
	// just joined both sets would look stale and --prune would remove it.
	if search.version.reported && collection.version.reported && search.version.value != collection.version.value {
		return preconditionErr(fmt.Errorf("the library changed between saved search %s and collection %s (versions %d and %d); run the command again", searchKey, toCollection, search.version.value, collection.version.value))
	}
	allKeys := make([]string, 0, len(search.items))
	skippedChildren := make([]string, 0)
	for _, item := range search.items {
		if item.Data.ParentItem != "" {
			skippedChildren = append(skippedChildren, item.Key)
			continue
		}
		allKeys = append(allKeys, item.Key)
	}
	currentKeys := make([]string, 0, len(collection.items))
	for _, item := range collection.items {
		if stringSliceContains(item.Data.Collections, toCollection) {
			currentKeys = append(currentKeys, item.Key)
		}
	}
	if prune && len(allKeys) == 0 && len(currentKeys) != 0 {
		return preconditionErr(fmt.Errorf("refusing --prune: saved search %s returned zero fileable items; pruning would empty collection %s (%d members), possibly because Zotero is closed or the search is broken", searchKey, toCollection, len(currentKeys)))
	}

	current := make(map[string]bool, len(currentKeys))
	for _, key := range currentKeys {
		current[key] = true
	}
	matched := make(map[string]bool, len(allKeys))
	adds := make([]string, 0, len(allKeys))
	unchanged := 0
	for _, key := range allKeys {
		matched[key] = true
		if current[key] {
			unchanged++
		} else {
			adds = append(adds, key)
		}
	}
	stale := make([]string, 0)
	for _, key := range currentKeys {
		if !matched[key] {
			stale = append(stale, key)
		}
	}

	if len(adds) != 0 && trashed {
		return trashedTargetErr(toCollection)
	}

	var writeClient *client.Client
	if resolveMutationMode(flags).Apply && (len(adds) != 0 || (prune && len(stale) != 0)) {
		writeClient, err = flags.newWriteClient()
		if err != nil {
			return err
		}
	}
	ops := make([]mutation.Op, 0, len(adds)+len(stale))
	for _, key := range adds {
		keyCopy := key
		pathCopy := replacePathParam("/items/{itemKey}", "itemKey", keyCopy)
		ops = append(ops, mutation.Op{
			ID:          "searches.materialize:" + keyCopy,
			Key:         keyCopy,
			Kind:        "collection_add",
			Changes:     []mutation.Change{{Field: "collections", Add: toCollection}},
			Destructive: false,
			Apply: func() (string, any, error) {
				return applyItemCollectionMove(writeClient, pathCopy, "", toCollection)
			},
		})
	}
	if prune {
		for _, key := range stale {
			keyCopy := key
			pathCopy := replacePathParam("/items/{itemKey}", "itemKey", keyCopy)
			ops = append(ops, mutation.Op{
				ID:          "searches.materialize:" + keyCopy,
				Key:         keyCopy,
				Kind:        "collection_remove",
				Changes:     []mutation.Change{{Field: "collections", Remove: toCollection}},
				Destructive: false, // As with items move --from, membership removal is reversible.
				Apply: func() (string, any, error) {
					return applyItemCollectionMove(writeClient, pathCopy, toCollection, "")
				},
			})
		}
	}
	env, runErr := runMutation(cmd.Context(), flags, "searches.materialize", ops)
	// Merge into the journal object rather than replace it: after an applied
	// run it already carries the run_id that journal undo and workflow steps
	// read, and --prune removals must stay undoable by that ID.
	journal, _ := env.Journal.(map[string]any)
	if journal == nil {
		journal = map[string]any{}
	}
	journal["unchanged_count"] = unchanged
	journal["stale_count"] = len(stale)
	journal["stale_keys"] = stale
	journal["skipped_child_count"] = len(skippedChildren)
	journal["skipped_child_keys"] = skippedChildren
	if len(skippedChildren) != 0 {
		journal["skipped_child_hint"] = "Child items cannot be filed; include their parents in the saved search to file them."
	}
	if len(stale) != 0 && !prune {
		journal["prune_hint"] = "Run again with --prune to remove stale members (and --yes to apply)."
	}
	if len(allKeys) == 0 {
		journal["message"] = "saved search returned no fileable items"
	}
	env.Journal = journal
	renderErr := renderMutation(cmd, flags, env, searchesMaterializeSingleLine(toCollection))
	if renderErr != nil {
		return renderErr
	}
	if (flags == nil || !flags.asJSON) && isTerminal(cmd.OutOrStdout()) {
		w := bufio.NewWriter(cmd.OutOrStdout())
		fmt.Fprintf(w, "%d unchanged; %d stale", unchanged, len(stale))
		if len(stale) != 0 {
			fmt.Fprintf(w, " (%s)", strings.Join(stale, ", "))
		}
		fmt.Fprintln(w)
		if hint, ok := journal["prune_hint"]; ok {
			fmt.Fprintln(w, hint)
		}
		if len(skippedChildren) != 0 {
			fmt.Fprintf(w, "Skipped %d child item(s) (%s): %s\n", len(skippedChildren), strings.Join(skippedChildren, ", "), journal["skipped_child_hint"])
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	return markRendered(runErr)
}

// searchesMaterializeItems reads every page and refuses a cross-page repeat.
// A duplicate within one page is harmless and produces only one item.
func searchesMaterializeItems(ctx context.Context, c *client.Client, path, label string) ([]searchMaterializeItem, error) {
	listing, err := searchesFetchAllItems(ctx, c, path, label)
	return listing.items, err
}

type searchItemListing struct {
	items   []searchMaterializeItem
	raws    []json.RawMessage
	version pageVersion
}

// searchesFetchAllItems walks every page of an item listing, returning the
// parsed rows together with each row's raw payload, in server order. The
// default page is 25 rows, so a single unpaginated read silently truncates a
// large result.
//
// A result that changes between two pages shifts the offsets, so a row that
// still matches can fall between them; --prune would then remove it from the
// collection. Such a walk starts over, and a result that keeps changing is a
// failed precondition (exit 9: run it again), never a partial list.
func searchesFetchAllItems(ctx context.Context, c *client.Client, path, label string) (searchItemListing, error) {
	for attempt := 1; ; attempt++ {
		listing, err := searchesWalkItems(ctx, c, path, label)
		if !errors.Is(err, errSearchResultChanged) {
			return listing, err
		}
		if attempt == searchesWalkAttempts {
			return searchItemListing{}, preconditionErr(err)
		}
	}
}

const searchesWalkAttempts = 3

var errSearchResultChanged = errors.New("the result changed while its pages were read; run the command again")

func searchesWalkItems(ctx context.Context, c *client.Client, path, label string) (searchItemListing, error) {
	var totals pageTotals
	var firstVersion pageVersion
	var allItems []searchMaterializeItem
	raws := []json.RawMessage{}
	seen := make(map[string]bool, zoteroPageMax)
	for start := 0; ; start += zoteroPageMax {
		data, headers, err := c.GetWithResponseHeadersContext(ctx, path, map[string]string{
			"limit": strconv.Itoa(zoteroPageMax),
			"start": strconv.Itoa(start),
		})
		if err != nil {
			return searchItemListing{}, fmt.Errorf("fetching %s items at start %d: %w", label, start, err)
		}
		items, err := searchMaterializeItems(data)
		if err != nil {
			return searchItemListing{}, fmt.Errorf("parsing %s items at start %d: %w", label, start, err)
		}
		version := readPageVersion(headers.Get("Last-Modified-Version"))
		if start == 0 {
			firstVersion = version
		} else if version.value != firstVersion.value {
			return searchItemListing{}, fmt.Errorf("fetching %s items at start %d: %w", label, start, errSearchResultChanged)
		} else if version.reported {
			firstVersion.reported = true
		}
		if err := totals.observe(headers.Get("Total-Results"), start, len(items)); errors.Is(err, errTotalResultsChanged) {
			return searchItemListing{}, fmt.Errorf("fetching %s items at start %d: %w", label, start, errSearchResultChanged)
		} else if err != nil {
			return searchItemListing{}, apiErr(fmt.Errorf("fetching %s items: %w", label, err))
		}
		var pageRaw []json.RawMessage
		if err := json.Unmarshal(data, &pageRaw); err != nil || len(pageRaw) != len(items) {
			return searchItemListing{}, fmt.Errorf("parsing %s items at start %d: payload does not match its rows", label, start)
		}
		pageSeen := make(map[string]bool, len(items))
		for i, item := range items {
			if seen[item.Key] {
				return searchItemListing{}, fmt.Errorf("pagination for %s ignored start %d (duplicate key %s)", label, start, item.Key)
			}
			if !pageSeen[item.Key] {
				pageSeen[item.Key] = true
				allItems = append(allItems, item)
				raws = append(raws, pageRaw[i])
			}
		}
		for key := range pageSeen {
			seen[key] = true
		}
		if len(items) < zoteroPageMax {
			if err := totals.finish(start + len(items)); err != nil {
				return searchItemListing{}, apiErr(fmt.Errorf("fetching %s items: %w", label, err))
			}
			break
		}
	}
	return searchItemListing{items: allItems, raws: raws, version: firstVersion}, nil
}

type searchMaterializeItem struct {
	Key  string `json:"key"`
	Data struct {
		Collections []string `json:"collections"`
		ParentItem  string   `json:"parentItem"`
	} `json:"data"`
}

func searchMaterializeItems(data json.RawMessage) ([]searchMaterializeItem, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, fmt.Errorf("expected an item array, not an empty or malformed response")
	}
	var items []searchMaterializeItem
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("parsing saved search items: %w", err)
	}
	for i, item := range items {
		if item.Key == "" {
			return nil, fmt.Errorf("saved search item %d missing key", i)
		}
	}
	return items, nil
}

func searchesMaterializeSingleLine(toCollection string) func(mutation.Envelope) string {
	return func(env mutation.Envelope) string {
		op := env.Plan.Operations[0]
		key := op.Key
		if op.Kind == "collection_remove" {
			if env.Mode == "apply" {
				if env.Result != nil && len(env.Result.Items) == 1 {
					switch env.Result.Items[0].Status {
					case "no_op":
						return fmt.Sprintf("%s no longer in %s", key, toCollection)
					case "conflict", "failed", "not_attempted", "skipped":
						return fmt.Sprintf("%s %s removing from %s", env.Result.Items[0].Status, key, toCollection)
					}
				}
				return fmt.Sprintf("removed %s from %s", key, toCollection)
			}
			return fmt.Sprintf("would remove %s from %s", key, toCollection)
		}
		if env.Mode == "apply" {
			if env.Result != nil && len(env.Result.Items) == 1 {
				switch env.Result.Items[0].Status {
				case "no_op":
					return fmt.Sprintf("%s already in %s", key, toCollection)
				case "conflict", "failed", "not_attempted", "skipped":
					return fmt.Sprintf("%s %s adding to %s", env.Result.Items[0].Status, key, toCollection)
				}
			}
			return fmt.Sprintf("added %s → %s", key, toCollection)
		}
		return fmt.Sprintf("would add %s → %s", key, toCollection)
	}
}
