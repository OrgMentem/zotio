// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"zotio/internal/mutation"
)

const (
	snapshotItems       = "items"
	snapshotCollections = "collections"
	snapshotSearches    = "searches"
)

var snapshotImportResources = [...]string{snapshotCollections, snapshotItems, snapshotSearches}

type snapshotRef struct {
	resource string
	key      string
}

func (r snapshotRef) id() string { return r.resource + ":" + r.key }

func (a snapshotArchive) records(resource string) map[string]snapshotRecord {
	switch resource {
	case snapshotCollections:
		return a.collections
	case snapshotItems:
		return a.items
	default:
		return a.searches
	}
}

type snapshotGraph struct {
	parents  map[snapshotRef][]snapshotRef
	depths   map[snapshotRef]int
	excluded map[snapshotRef]string
}

// buildSnapshotGraph rejects invalid links and cycles before target I/O. A
// parent outside the archive is allowed: a scoped snapshot can reference a
// pre-existing target object that the archive does not include.
func buildSnapshotGraph(archive snapshotArchive) (snapshotGraph, error) {
	graph := snapshotGraph{parents: make(map[snapshotRef][]snapshotRef), depths: make(map[snapshotRef]int)}
	for _, resource := range snapshotImportResources {
		for _, record := range archive.records(resource) {
			ref := snapshotRef{resource, record.key}
			var err error
			graph.parents[ref], err = snapshotDependencies(ref, record)
			if err != nil {
				return graph, err
			}
		}
	}
	return graph, graph.order(archive)
}

func snapshotDependencies(ref snapshotRef, record snapshotRecord) ([]snapshotRef, error) {
	switch ref.resource {
	case snapshotSearches:
		var deps []snapshotRef
		conditions, _ := record.data["conditions"].([]any)
		for _, entry := range conditions {
			condition, _ := entry.(map[string]any)
			key := stringFromMap(condition, "value")
			if !validSnapshotKey(key) {
				continue // a different condition value form, not a bare key reference
			}
			var resource string
			switch stringFromMap(condition, "condition") {
			case "collection":
				resource = snapshotCollections
			case "savedSearch":
				resource = snapshotSearches
			default:
				continue
			}
			dep := snapshotRef{resource, key}
			if !slices.Contains(deps, dep) {
				deps = append(deps, dep)
			}
		}
		return deps, nil
	case snapshotCollections:
		return snapshotParent(ref, record.data["parentCollection"])
	default:
		if field := record.data["collections"]; field != nil {
			memberships, ok := field.([]any)
			if !ok {
				return nil, fmt.Errorf("item %s collections is not an array", ref.key)
			}
			for _, value := range memberships {
				key, ok := value.(string)
				if !ok || !validSnapshotKey(key) {
					return nil, fmt.Errorf("item %s has invalid collection key %v", ref.key, value)
				}
			}
		}
		parent, err := snapshotParent(ref, record.data["parentItem"])
		if err != nil {
			return nil, err
		}
		switch stringFromMap(record.data, "itemType") {
		case "annotation":
			if len(parent) == 0 {
				return nil, fmt.Errorf("annotation %s has no parent item", ref.key)
			}
		case "attachment", "note":
		default:
			if len(parent) > 0 {
				return nil, fmt.Errorf("item %s has a parent but is not an attachment, note or annotation", ref.key)
			}
		}
		return parent, nil
	}
}

func snapshotParent(ref snapshotRef, value any) ([]snapshotRef, error) {
	if value == nil || value == false || value == "" {
		return nil, nil
	}
	key, ok := value.(string)
	if !ok || !validSnapshotKey(key) {
		return nil, fmt.Errorf("%s %s has invalid parent key %v", ref.resource, ref.key, value)
	}
	return []snapshotRef{{ref.resource, key}}, nil
}

func (g *snapshotGraph) order(archive snapshotArchive) error {
	clear(g.depths)
	var depth func(snapshotRef) (int, error)
	depth = func(ref snapshotRef) (int, error) {
		if d, seen := g.depths[ref]; seen {
			if d < 0 {
				return 0, fmt.Errorf("%s %s has a dependency cycle", ref.resource, ref.key)
			}
			return d, nil
		}
		g.depths[ref] = -1
		level := 0
		if ref.resource == snapshotItems {
			if archive.items[ref.key].data["itemType"] == "annotation" {
				level = 2
			} else if len(g.parents[ref]) > 0 {
				level = 1
			}
		}
		for _, parent := range g.parents[ref] {
			if parent.resource != ref.resource {
				continue // resource order already guarantees this dependency
			}
			if _, included := g.parents[parent]; !included {
				continue
			}
			if ref.resource == snapshotItems {
				isAnnotation := archive.items[ref.key].data["itemType"] == "annotation"
				parentType := stringFromMap(archive.items[parent.key].data, "itemType")
				if isAnnotation && parentType != "attachment" || !isAnnotation && len(g.parents[parent]) > 0 {
					return 0, fmt.Errorf("item %s has an incompatible parent %s (%s)", ref.key, parent.key, parentType)
				}
			}
			d, err := depth(parent)
			if err != nil {
				return 0, err
			}
			level = max(level, d+1)
		}
		g.depths[ref] = level
		return level, nil
	}
	for ref := range g.parents {
		if _, err := depth(ref); err != nil {
			return err
		}
	}
	return nil
}

// Include existing collection edges only when an archived collection reaches
// them. These edges reveal cycles and required moves through target-only
// ancestors without turning the ancestors themselves into write operations.
func (g *snapshotGraph) orderTargetCollections(archive, target snapshotArchive) error {
	for key := range archive.collections {
		for ref := (snapshotRef{snapshotCollections, key}); len(g.parents[ref]) != 0; {
			ref = g.parents[ref][0]
			if _, known := g.parents[ref]; known {
				break // a later DFS follows this already indexed edge
			}
			record, present := target.collections[ref.key]
			if !present {
				break
			}
			parents, err := snapshotParent(ref, record.data["parentCollection"])
			if err != nil {
				return err
			}
			g.parents[ref] = parents
		}
	}
	return g.order(archive)
}

func (g *snapshotGraph) excludeItems(archive snapshotArchive, policy, target string) {
	g.excluded = make(map[snapshotRef]string)
	for key, item := range archive.items {
		if item.data["itemType"] != "attachment" {
			continue
		}
		switch {
		case policy == "skip":
			g.excluded[snapshotRef{snapshotItems, key}] = "attachment_policy"
		case archive.source != target && strings.HasPrefix(target, "groups/") && item.data["linkMode"] == "linked_file":
			g.excluded[snapshotRef{snapshotItems, key}] = "linked_file_target_unsupported"
		}
	}
	for key, item := range archive.items {
		if item.data["itemType"] != "annotation" {
			continue
		}
		ref := snapshotRef{snapshotItems, key}
		if g.excluded[snapshotRef{snapshotItems, stringFromMap(item.data, "parentItem")}] != "" {
			g.excluded[ref] = "parent_excluded"
		} else if policy == "skip" {
			g.excluded[ref] = "attachment_policy"
		}
	}
}

func (g *snapshotGraph) excludeMismatchedAttachments(archive, target snapshotArchive) {
	for key, desired := range archive.items {
		if desired.data["itemType"] != "attachment" {
			continue
		}
		ref := snapshotRef{snapshotItems, key}
		current := target.items[key]
		if g.excluded[ref] == "" && current.data["itemType"] == "attachment" &&
			stringFromMap(desired.data, "linkMode") != stringFromMap(current.data, "linkMode") {
			g.excluded[ref] = "attachment_mode_mismatch"
		}
	}
}

// Related-item links can point forward in the plan. Check the target item's
// known prerequisites before deciding whether the copy includes that link.
func (g snapshotGraph) itemExclusion(key string, targetItems map[string]snapshotRecord) string {
	ref := snapshotRef{snapshotItems, key}
	if reason := g.excluded[ref]; reason != "" {
		return reason
	}
	for len(g.parents[ref]) > 0 {
		ref = g.parents[ref][0]
		if g.excluded[ref] != "" {
			return "dependency_failed"
		}
		if _, archived := g.parents[ref]; !archived && targetItems[ref.key].data == nil {
			return "dependency_failed"
		}
	}
	return ""
}

type snapshotWrite struct {
	ref                snapshotRef
	action             string
	itemType           string
	body               map[string]any
	current            snapshotRecord
	changes            []mutation.Change
	blockedCollections []string
}

func planSnapshotWrites(archive, target snapshotArchive, graph snapshotGraph, summary *snapshotImportSummary) ([][]*snapshotWrite, map[snapshotRef]string, error) {
	var batches [][]*snapshotWrite
	states := make(map[snapshotRef]string, len(graph.parents))
	copyLibrary := summary.Mode == "copy"
	groupTarget := strings.HasPrefix(summary.Target, "groups/")
	if archive.collectionsCoverage != snapshotCoverageComplete {
		summary.warn("The archive has no usable collections section (%s).", archive.collectionsCoverage)
	}
	attachments := 0
	for _, resource := range snapshotImportResources {
		records := archive.records(resource)
		targetRecords := target.records(resource)
		keys := slices.Collect(maps.Keys(records))
		slices.SortFunc(keys, func(a, b string) int {
			if diff := graph.depths[snapshotRef{resource, a}] - graph.depths[snapshotRef{resource, b}]; diff != 0 {
				return diff
			}
			return strings.Compare(a, b)
		})
		var level []*snapshotWrite
		depth := 0
		for _, key := range keys {
			ref := snapshotRef{resource, key}
			record := records[key]
			itemType := stringFromMap(record.data, "itemType")
			if len(level) > 0 && depth != graph.depths[ref] {
				batches = append(batches, slices.Collect(slices.Chunk(level, zoteroBatchWriteMax))...)
				level = nil
			}
			depth = graph.depths[ref]
			if reason := graph.excluded[ref]; reason != "" {
				summary.count(resource, itemType, "skipped", 1)
				skip := snapshotImportSkip{Key: key, Resource: resource, Reason: reason}
				switch reason {
				case "parent_excluded":
					skip.ParentKey = stringFromMap(record.data, "parentItem")
					skip.ParentStatus = "excluded"
				case "attachment_mode_mismatch":
					skip.SourceLinkMode = stringFromMap(record.data, "linkMode")
					skip.TargetLinkMode = stringFromMap(targetRecords[key].data, "linkMode")
				}
				summary.Skips = append(summary.Skips, skip)
				states[ref] = "skipped"
				continue
			}
			if skip := snapshotBlockedParent(ref, archive, target, graph, states, false); skip != nil {
				summary.count(resource, itemType, "skipped", 1)
				summary.Skips = append(summary.Skips, *skip)
				states[ref] = "skipped"
				continue
			}
			current := targetRecords[key]
			if resource == snapshotItems && current.data != nil {
				currentType := stringFromMap(current.data, "itemType")
				if currentType != itemType && (snapshotStructuralItem(currentType) || snapshotStructuralItem(itemType)) {
					return nil, nil, fmt.Errorf("item %s: cannot replace target type %s with %s", key, currentType, itemType)
				}
			}
			if itemType == "attachment" {
				attachments++
			}
			if copyLibrary {
				record = rewriteSnapshotRelations(record, archive, target, graph, summary.Target, summary)
			}
			memberships, _ := record.data["collections"].([]any)
			filtered := filterSnapshotMemberships(key, memberships, archive, target, states, summary, false)
			if len(filtered) != len(memberships) {
				record.data = maps.Clone(record.data)
				record.data["collections"] = filtered
			}
			body, changes := projectSnapshotRecord(record, current, copyLibrary, groupTarget)
			if body == nil {
				summary.count(resource, itemType, "unchanged", 1)
				states[ref] = "unchanged"
				continue
			}
			action := "update"
			if current.data == nil {
				action = "create"
				title := stringFromMap(record.data, "title")
				if resource != snapshotItems {
					title = stringFromMap(record.data, "name")
				}
				changes = []mutation.Change{{Field: "snapshot_record", Add: snapshotCreateDescription{resource, itemType, title}}}
			}
			summary.count(resource, itemType, action, 1)
			states[ref] = "planned"
			level = append(level, &snapshotWrite{ref: ref, action: action, itemType: itemType, body: body, current: current, changes: changes})
		}
		batches = append(batches, slices.Collect(slices.Chunk(level, zoteroBatchWriteMax))...)
	}
	if attachments > 0 {
		summary.warn("The snapshot has metadata for %d attachment(s) in this plan. A snapshot does not contain file bytes.", attachments)
	}
	return batches, states, nil
}

func snapshotStructuralItem(itemType string) bool {
	return itemType == "note" || itemType == "attachment" || itemType == "annotation"
}

func snapshotBlockedParent(ref snapshotRef, archive, target snapshotArchive, graph snapshotGraph, states map[snapshotRef]string, applying bool) *snapshotImportSkip {
	parents := graph.parents[ref]
	for _, parent := range parents {
		// A target-only collection can depend transitively on an archived
		// collection move. Test that write's outcome as well as existence.
		for {
			status := states[parent]
			switch status {
			case "":
				if _, present := target.records(parent.resource)[parent.key]; !present {
					status = "missing"
				}
			case "unchanged", "applied", "no_op":
				status = ""
			case "planned":
				if !applying {
					status = ""
				}
			}
			if status != "" {
				return &snapshotImportSkip{Key: ref.key, Resource: ref.resource, Reason: "dependency_failed", ParentKey: parent.key, ParentStatus: status, ParentResource: parent.resource}
			}
			if parent.resource != snapshotCollections || archive.collections[parent.key].data != nil || len(graph.parents[parent]) == 0 {
				break
			}
			parent = graph.parents[parent][0]
		}
	}
	return nil
}

func filterSnapshotMemberships(key string, memberships []any, archive, target snapshotArchive, states map[snapshotRef]string, summary *snapshotImportSummary, applying bool) []any {
	var filtered []any
	for i, value := range memberships {
		collection := value.(string) // validated while building the archive graph
		reason := snapshotMembershipFailure(collection, archive, target, states, applying)
		if reason != "" {
			if filtered == nil {
				filtered = make([]any, 0, len(memberships)-1)
				filtered = append(filtered, memberships[:i]...)
			}
			summary.warn("%s: dropped collection %s; %s", key, collection, reason)
		} else if filtered != nil {
			filtered = append(filtered, value)
		}
	}
	if filtered == nil {
		return memberships
	}
	return filtered
}

func snapshotMembershipFailure(collection string, archive, target snapshotArchive, states map[snapshotRef]string, applying bool) string {
	if _, inTarget := target.collections[collection]; inTarget {
		return ""
	}
	status := states[snapshotRef{snapshotCollections, collection}]
	if status == "skipped" || applying && (status == "failed" || status == "conflict") {
		return "the collection create was " + status
	}
	if _, inArchive := archive.collections[collection]; !applying && !inArchive {
		return "the collection is absent from the archive and the target"
	}
	return ""
}
