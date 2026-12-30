// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// map Zotero Web API collection keys to desktop Connector tree targets.

package cli

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"zotio/internal/config"
	"zotio/internal/connector"
)

type connectorTargetInfo struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Path          string `json:"path"`
	Level         int    `json:"level"`
	FilesEditable bool   `json:"files_editable"`
}

type apiCollectionRow struct {
	Key  string `json:"key"`
	Data struct {
		Key              string `json:"key"`
		Name             string `json:"name"`
		ParentCollection any    `json:"parentCollection"`
	} `json:"data"`
}

func connectorCollectionKeyFromItem(item map[string]any) string {
	raw, ok := item["collections"]
	if !ok {
		return ""
	}
	switch collections := raw.(type) {
	case []string:
		if len(collections) > 0 {
			return strings.TrimSpace(collections[0])
		}
	case []any:
		for _, rawCollection := range collections {
			if collection, ok := rawCollection.(string); ok && strings.TrimSpace(collection) != "" {
				return strings.TrimSpace(collection)
			}
		}
	}
	return ""
}

// refuseConnectorTargetOnWebRoute refuses --connector-target for a create that
// goes through the Web API: it has no save targets, so the item would land in
// the library root instead.
func refuseConnectorTargetOnWebRoute(flags *rootFlags, via string) error {
	if via != "web" || strings.TrimSpace(flags.connectorTarget) == "" {
		return nil
	}
	reason := "the desktop connector did not answer"
	switch {
	case flags.via == "web":
		reason = "--via web"
	case flags.group != "":
		reason = "--group, which the connector cannot honor"
	default:
		if cfg, err := config.Load(flags.configPath); err == nil && !isLocalZoteroAPI(cfg.BaseURL) {
			reason = "the base URL is not a local Zotero API"
		}
	}
	return usageErr(fmt.Errorf("--connector-target needs the desktop connector, but this create goes through the Web API (%s); start Zotero desktop, or use --to KEY", reason))
}

// refuseUnusableConnectorTarget applies refuseConnectorTargetOnWebRoute before
// a command plans or writes anything. It resolves the route only when
// --connector-target is set, so a preview refuses what apply would.
func refuseUnusableConnectorTarget(ctx context.Context, flags *rootFlags) error {
	if strings.TrimSpace(flags.connectorTarget) == "" {
		return nil
	}
	via, err := flags.resolveCreateVia(ctx, true)
	if err != nil {
		return err
	}
	return refuseConnectorTargetOnWebRoute(flags, via)
}

// connectorDropsCollections reports whether a connector create would lose some
// of item's collections. A save session files into one target; only
// --connector-target replaces the item's own collections altogether.
func connectorDropsCollections(flags *rootFlags, item map[string]any) bool {
	if strings.TrimSpace(flags.connectorTarget) != "" {
		return false
	}
	keys := importItemCollectionKeys(item)
	return slices.ContainsFunc(keys, func(key string) bool { return key != keys[0] })
}

func resolveConnectorTargetForItem(ctx context.Context, flags *rootFlags, conn *connector.Client, item map[string]any, collectionRequested bool) (string, error) {
	if target := strings.TrimSpace(flags.connectorTarget); target != "" {
		return target, refuseUnlistedConnectorTarget(ctx, conn, target)
	}
	if !collectionRequested {
		return connectorUnfiledTarget(ctx, flags, conn)
	}
	collectionKey := connectorCollectionKeyFromItem(item)
	if collectionKey == "" {
		return "", fmt.Errorf("a destination (--to) was requested but no collection key was present on the item")
	}
	return resolveConnectorTarget(ctx, flags, conn, collectionKey)
}

// connectorLibraryRootTarget names the personal library's root as a connector
// save target. Desktop lists editable libraries in its target tree with the
// personal library first ("L1"); group libraries follow.
func connectorLibraryRootTarget(ctx context.Context, flags *rootFlags, conn *connector.Client) (string, error) {
	group, err := namesGroupLibrary(flags)
	if err != nil {
		return "", err
	}
	if group {
		return "", fmt.Errorf("cannot name a group library's root as a connector target; use --via web or --connector-target ID")
	}
	selected, err := conn.SelectedCollection(ctx)
	if err != nil {
		return "", fmt.Errorf("reading the desktop's save targets to file into the library root: %w", err)
	}
	return personalRootTarget(selected)
}

// personalRootTarget is the personal library's row in desktop's target tree.
func personalRootTarget(selected connector.SelectedCollection) (string, error) {
	for _, target := range selected.Targets {
		if strings.HasPrefix(target.ID, "L") {
			return target.ID, nil
		}
	}
	return "", fmt.Errorf("Zotero desktop listed no library save target; pass --to KEY or --connector-target ID")
}

// namesGroupLibrary reports whether --group or a /groups/<id> base URL points
// the command at a group library.
func namesGroupLibrary(flags *rootFlags) (bool, error) {
	if strings.TrimSpace(flags.group) != "" {
		return true, nil
	}
	cfg, err := config.Load(flags.configPath)
	if err != nil {
		return false, configErr(err)
	}
	kind, _, ok := baseURLLibraryPrefix(cfg.BaseURL)
	return ok && kind == "groups", nil
}

// personalLibraryTargets cuts desktop's target tree to the personal library:
// its row, listed first, and the collections before the next library's row.
func personalLibraryTargets(targets []connector.SelectedTarget) []connector.SelectedTarget {
	start := -1
	for i, target := range targets {
		if !strings.HasPrefix(target.ID, "L") {
			continue
		}
		if start >= 0 {
			return targets[start:i]
		}
		start = i
	}
	return targets
}

// connectorUnfiledTarget is the save target of a connector create that names no
// destination. A session without a target files into desktop's selection, so
// this returns "" to keep it while the personal library is selected, and the
// personal library root when another library is: the connector route is for
// the personal library only, and that is where zotio looks for the item.
func connectorUnfiledTarget(ctx context.Context, flags *rootFlags, conn *connector.Client) (string, error) {
	group, err := namesGroupLibrary(flags)
	if err != nil {
		return "", err
	}
	if group {
		return "", fmt.Errorf("the desktop connector route saves into the personal library only; use --group ID --via web for a group library")
	}
	selected, err := conn.SelectedCollection(ctx)
	if err != nil {
		return "", fmt.Errorf("reading which library is selected in Zotero desktop: %w", err)
	}
	root, err := personalRootTarget(selected)
	if err != nil {
		return "", err
	}
	if root == "L"+strconv.Itoa(selected.LibraryID) {
		return "", nil
	}
	return root, nil
}

// refuseMoveBetweenLibraries refuses to import into desktop's selected library
// and then file into another one: Zotero moves an item between libraries by
// copying it, so the keys the import reported would name erased items. It also
// refuses a target that desktop does not list, before anything is saved.
func refuseMoveBetweenLibraries(ctx context.Context, conn *connector.Client, target string) error {
	if target == "" {
		return nil
	}
	selected, err := conn.SelectedCollection(ctx)
	if err != nil {
		return fmt.Errorf("reading which library is selected in Zotero desktop: %w", err)
	}
	library := ""
	for _, row := range selected.Targets {
		if strings.HasPrefix(row.ID, "L") {
			library = row.ID
		}
		if row.ID != target {
			continue
		}
		if library != "L"+strconv.Itoa(selected.LibraryID) {
			return preconditionErr(fmt.Errorf("Zotero desktop has %q selected, but this import goes to another library; select that library in Zotero and run again", selected.LibraryName))
		}
		return nil
	}
	return unlistedConnectorTargetErr(target)
}

func unlistedConnectorTargetErr(target string) error {
	return usageErr(fmt.Errorf("Zotero desktop lists no save target %q; run 'zotio import targets' for the valid ones", target))
}

// refuseUnlistedConnectorTarget refuses a target that desktop does not list.
// Zotero reports that only when it files the items, after it has created them.
func refuseUnlistedConnectorTarget(ctx context.Context, conn *connector.Client, target string) error {
	selected, err := conn.SelectedCollection(ctx)
	if err != nil {
		return fmt.Errorf("reading Zotero desktop's save targets: %w", err)
	}
	if !slices.ContainsFunc(selected.Targets, func(row connector.SelectedTarget) bool { return row.ID == target }) {
		return unlistedConnectorTargetErr(target)
	}
	return nil
}

func resolveConnectorTarget(ctx context.Context, flags *rootFlags, conn *connector.Client, collectionKey string) (string, error) {
	group, err := namesGroupLibrary(flags)
	if err != nil {
		return "", err
	}
	if group {
		return "", fmt.Errorf("cannot map group library collection %s to a desktop connector target; use --via web or --connector-target C<n>", collectionKey)
	}
	apiPath, err := apiCollectionPath(ctx, flags, collectionKey)
	if err != nil {
		return "", err
	}
	selected, err := conn.SelectedCollection(ctx)
	if err != nil {
		return "", err
	}
	// A group may hold a collection of the same path.
	selected.Targets = personalLibraryTargets(selected.Targets)
	targets := connectorTargetPaths(selected)
	var matches []connectorTargetInfo
	for _, target := range targets {
		if target.Path == apiPath {
			matches = append(matches, target)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0].ID, nil
	case 0:
		return "", fmt.Errorf("collection %s maps to path %q, but no desktop connector target matched it; run 'zotio import targets --agent' and pass --connector-target C<n>", collectionKey, apiPath)
	default:
		ids := make([]string, 0, len(matches))
		for _, match := range matches {
			ids = append(ids, match.ID)
		}
		return "", fmt.Errorf("collection %s maps to ambiguous connector path %q (%s); pass --connector-target C<n>", collectionKey, apiPath, strings.Join(ids, ", "))
	}
}

// connectorTargetCollection returns the one of items' own collections that an
// explicit --connector-target stands for, or "" when none does or the match
// cannot be proven. Paths identify a collection on the two sides, so a path
// that either side lists twice proves nothing. Call it only when the target
// outranks the items' collections; it makes no request when they name none.
func connectorTargetCollection(ctx context.Context, flags *rootFlags, conn *connector.Client, target string, items ...map[string]any) string {
	if !itemsCreateHasCollections(items) {
		return ""
	}
	if group, err := namesGroupLibrary(flags); err != nil || group {
		return ""
	}
	selected, err := conn.SelectedCollection(ctx)
	if err != nil {
		return ""
	}
	selected.Targets = personalLibraryTargets(selected.Targets)
	targets := connectorTargetPaths(selected)
	at := slices.IndexFunc(targets, func(row connectorTargetInfo) bool { return row.ID == target })
	if at < 0 || targets[at].Path == "" {
		return ""
	}
	path := targets[at].Path
	for i, row := range targets {
		if i != at && row.Path == path {
			return ""
		}
	}
	paths, err := liveCollectionPaths(ctx, flags)
	if err != nil {
		return ""
	}
	match := ""
	for key, candidate := range paths {
		if candidate != path {
			continue
		}
		if match != "" {
			return ""
		}
		match = key
	}
	if slices.ContainsFunc(items, func(item map[string]any) bool {
		return slices.Contains(importItemCollectionKeys(item), match)
	}) {
		return match
	}
	return ""
}

func apiCollectionPath(ctx context.Context, flags *rootFlags, collectionKey string) (string, error) {
	paths, err := liveCollectionPaths(ctx, flags)
	if err != nil {
		return "", err
	}
	path, found := paths[collectionKey]
	if !found {
		return "", fmt.Errorf("collection key %s was not found in the live Zotero collection list", collectionKey)
	}
	if path == "" {
		return "", fmt.Errorf("cannot resolve the full path of collection %s; check its name and parent collections", collectionKey)
	}
	return path, nil
}

// liveCollectionPaths reads the library's collections and maps each key to its
// full path, "" where an ancestor is missing.
func liveCollectionPaths(ctx context.Context, flags *rootFlags) (map[string]string, error) {
	c, err := flags.newClient()
	if err != nil {
		return nil, err
	}
	c.NoCache = true
	var rows []apiCollectionRow
	for start := 0; ; start += 100 {
		data, err := c.GetContext(ctx, "/collections", map[string]string{"limit": "100", "start": fmt.Sprintf("%d", start)})
		if err != nil {
			return nil, classifyAPIError(err, flags)
		}
		page, err := decodeListPage[apiCollectionRow](data, "collections for connector target resolution")
		if err != nil {
			return nil, err
		}
		rows = append(rows, page...)
		if len(page) < 100 {
			break
		}
	}
	return apiCollectionPaths(rows), nil
}

func apiCollectionPaths(rows []apiCollectionRow) map[string]string {
	byKey := make(map[string]apiCollectionRow, len(rows))
	for _, row := range rows {
		key := strings.TrimSpace(row.Key)
		if key == "" {
			key = strings.TrimSpace(row.Data.Key)
		}
		if key != "" {
			row.Key = key
			byKey[key] = row
		}
	}
	paths := make(map[string]string, len(rows))
	var build func(string) string
	build = func(key string) string {
		if path, seen := paths[key]; seen {
			return path
		}
		row, ok := byKey[key]
		if !ok {
			return ""
		}
		// An unresolved ancestor must never turn a nested destination into
		// a same-named root collection. An empty entry also breaks cycles.
		paths[key] = ""
		name := strings.TrimSpace(row.Data.Name)
		if name == "" {
			return ""
		}
		parent := collectionParentKey(row.Data.ParentCollection)
		if parent == "" {
			paths[key] = name
			return name
		}
		parentPath := build(parent)
		if parentPath == "" {
			return ""
		}
		paths[key] = parentPath + "/" + name
		return paths[key]
	}
	for key := range byKey {
		build(key)
	}
	return paths
}

func collectionParentKey(raw any) string {
	if raw == nil || raw == false {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(raw))
}

// connectorTargetPaths gives each collection in desktop's target tree its full
// path. The path is empty when desktop did not list every ancestor with a
// name: a shorter path would name another collection.
func connectorTargetPaths(selected connector.SelectedCollection) []connectorTargetInfo {
	paths := make([]connectorTargetInfo, 0, len(selected.Targets))
	ancestors := map[int]string{} // level -> full path, "" when unresolved
	for _, target := range selected.Targets {
		if strings.HasPrefix(target.ID, "L") {
			clear(ancestors)
			continue
		}
		name := strings.TrimSpace(target.Name)
		level := max(target.Level, 1)
		path := name
		if level > 1 {
			parent := ancestors[level-1]
			if parent == "" || name == "" {
				path = ""
			} else {
				path = parent + "/" + name
			}
		}
		for stale := range ancestors {
			if stale > level {
				delete(ancestors, stale)
			}
		}
		ancestors[level] = path
		paths = append(paths, connectorTargetInfo{ID: target.ID, Name: name, Path: path, Level: target.Level, FilesEditable: target.FilesEditable})
	}
	return paths
}
