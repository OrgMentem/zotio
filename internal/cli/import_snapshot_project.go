// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"zotio/internal/mutation"
)

// projectSnapshotRecord produces the version-guarded wire object and its
// field-level edits. The target and desired values share the same comparison
// rules, but wire values keep their API types and meaningful ordering.
func projectSnapshotRecord(desired, current snapshotRecord, copyLibrary, groupTarget bool) (map[string]any, []mutation.Change) {
	attachment := desired.data["itemType"] == "attachment"
	_, readTimePresent := desired.data["lastRead"]
	omitLastRead := attachment && (groupTarget || !readTimePresent)
	if current.data == nil {
		body := make(map[string]any, len(desired.data)+2)
		for field, value := range desired.data {
			if !ignoreSnapshotField(field, copyLibrary, attachment, false, omitLastRead) {
				body[field] = value
			}
		}
		body["key"], body["version"] = desired.key, 0
		return body, nil
	}

	var changes []mutation.Change
	var body map[string]any
	compare := func(field string, before, after any) {
		if ignoreSnapshotField(field, copyLibrary, attachment, true, omitLastRead) {
			return
		}
		if before == nil {
			before = emptySnapshotField(field, after)
		}
		if after == nil {
			after = emptySnapshotField(field, before)
		}
		if snapshotFieldEqual(field, before, after) {
			return
		}
		if body == nil {
			body = map[string]any{"key": desired.key, "version": current.version}
		}
		body[field] = after
		changes = append(changes, mutation.Change{Field: field, Remove: before, Add: after})
	}
	for field, after := range desired.data {
		compare(field, current.data[field], after)
	}
	for field, before := range current.data {
		if _, supplied := desired.data[field]; !supplied {
			compare(field, before, nil)
		}
	}
	slices.SortFunc(changes, func(a, b mutation.Change) int { return strings.Compare(a.Field, b.Field) })
	return body, changes
}

func snapshotFieldEqual(field string, before, after any) bool {
	if left, ok := before.(string); ok {
		if right, ok := after.(string); ok {
			if left == right {
				return true
			}
			left, right = normalizeSnapshotText(field, left), normalizeSnapshotText(field, right)
			if field == "annotationPosition" && left != right {
				var leftJSON, rightJSON any
				if json.Unmarshal([]byte(left), &leftJSON) == nil && json.Unmarshal([]byte(right), &rightJSON) == nil {
					return reflect.DeepEqual(leftJSON, rightJSON)
				}
			}
			return left == right
		}
	}
	return equalSnapshotValue(normalizeSnapshotField(field, before), normalizeSnapshotField(field, after))
}

// Zotero replaces the other C0 controls one for one, without folding Unicode
// or changing HTML. Notes and annotation fields retain surrounding whitespace.
func normalizeSnapshotText(field, value string) string {
	value = strings.Map(func(r rune) rune {
		if r < ' ' && r != '\t' && r != '\n' {
			return ' '
		}
		return r
	}, value)
	if field == "note" || strings.HasPrefix(field, "annotation") {
		return value
	}
	return strings.Trim(value, " \t\n")
}

func equalSnapshotValue(a, b any) bool {
	if a == nil && b == "" || b == nil && a == "" {
		return true
	}
	switch before := a.(type) {
	case map[string]any:
		after, ok := b.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range before {
			if !equalSnapshotValue(v, after[k]) {
				return false
			}
		}
		for k, v := range after {
			if _, present := before[k]; !present && !equalSnapshotValue(nil, v) {
				return false
			}
		}
		return true
	case []any:
		after, ok := b.([]any)
		return ok && slices.EqualFunc(before, after, equalSnapshotValue)
	default:
		return reflect.DeepEqual(a, b)
	}
}

func ignoreSnapshotField(field string, copyLibrary, attachment, update, omitLastRead bool) bool {
	switch field {
	case "key", "version", "md5", "mtime":
		return true
	case "dateAdded", "dateModified":
		return update
	case "inPublications":
		return copyLibrary
	case "linkMode":
		return update && attachment
	case "lastRead":
		return omitLastRead
	default:
		return false
	}
}

// Multi-object POST merges fields. To clear a field, send the empty value of
// its API type rather than leaving it out of the PATCH-shaped object.
func emptySnapshotField(field string, other any) any {
	switch field {
	case "parentCollection", "parentItem":
		return false
	case "deleted", "inPublications":
		return 0
	case "relations":
		return map[string]any{}
	default:
		switch other.(type) {
		case string:
			return ""
		case []any:
			return []any{}
		}
		return nil
	}
}

func normalizeSnapshotField(field string, value any) any {
	switch field {
	case "deleted", "inPublications":
		switch value {
		case true, float64(1), 1:
			return true
		case false, float64(0), 0, nil:
			return false
		}
	case "parentCollection", "parentItem":
		if value == false || value == "" {
			return nil
		}
	case "tags":
		list, ok := value.([]any)
		if !ok {
			return value
		}
		type tag struct {
			name string
			kind float64
		}
		set := make(map[tag]struct{}, len(list))
		for _, val := range list {
			fields, ok := val.(map[string]any)
			if !ok {
				return value
			}
			name, ok := fields["tag"].(string)
			if !ok {
				return value
			}
			kind, ok := fields["type"].(float64)
			if !ok && fields["type"] != nil {
				return value
			}
			set[tag{name, kind}] = struct{}{}
		}
		return set
	case "collections":
		if set, ok := snapshotStringSet(value); ok {
			return set
		}
	case "relations":
		relations, ok := value.(map[string]any)
		if !ok {
			return value
		}
		out := make(map[string]map[string]struct{}, len(relations))
		for predicate, uris := range relations {
			set, ok := snapshotStringSet(uris)
			if !ok {
				return value
			}
			if len(set) > 0 {
				out[predicate] = set
			}
		}
		return out
	}
	return value
}

func snapshotStringSet(value any) (map[string]struct{}, bool) {
	if s, ok := value.(string); ok {
		return map[string]struct{}{s: {}}, true
	}
	list, ok := value.([]any)
	if !ok {
		return nil, false
	}
	set := make(map[string]struct{}, len(list))
	for _, val := range list {
		s, ok := val.(string)
		if !ok {
			return nil, false
		}
		set[s] = struct{}{}
	}
	return set, true
}

// rewriteSnapshotRelations never dereferences a URI. Only dc:relation points
// to live related items; preserve merge history, same-as and other predicates.
func rewriteSnapshotRelations(record snapshotRecord, archive, target snapshotArchive, graph snapshotGraph, targetLibrary string, summary *snapshotImportSummary) snapshotRecord {
	relations, _ := record.data["relations"].(map[string]any)
	const predicate = "dc:relation"
	val := relations[predicate]
	uris, _ := val.([]any)
	_, scalar := val.(string)
	if scalar {
		uris = []any{val}
	}
	if len(uris) == 0 {
		return record
	}
	var next []any
	desktopAliases := (archive.plane == snapshotPlaneDesktop || archive.plane == snapshotPlaneMirror) && strings.HasPrefix(archive.source, "users/")
	for i, raw := range uris {
		uri, _ := raw.(string)
		parsed, err := url.Parse(uri)
		var key string
		var sourceItem bool
		if err == nil && strings.EqualFold(parsed.Host, "zotero.org") && parsed.User == nil &&
			(parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.RawQuery == "" && !parsed.ForceQuery && parsed.Fragment == "" {
			// Only a link into the archive's own library is rewritten; a link
			// to the same key in another library names another item and stays
			// verbatim. A desktop or mirror archive of the personal library
			// also names its items by the desktop aliases users/0 and
			// users/local/<id>. The path must be exactly /<library>/items/<KEY>:
			// a trailing slash, a zero-padded ID or an encoded key is left as
			// written.
			if ref, ok := parseZoteroItemURI(uri); ok && parsed.EscapedPath() == "/"+ref.Library+"/items/"+ref.Key {
				key = ref.Key
				sourceItem = ref.Library == archive.source ||
					(desktopAliases && (ref.Library == "users/0" || strings.HasPrefix(ref.Library, "users/local/")))
			}
		}
		if !sourceItem || !validSnapshotKey(key) {
			if next != nil {
				next = append(next, raw)
			}
			continue
		}
		if next == nil {
			next = make([]any, 0, len(uris))
			next = append(next, uris[:i]...)
		}
		if _, included := archive.items[key]; !included {
			summary.warn("%s: dropped %s relation to %s; the item is not in the archive", record.key, predicate, key)
			continue
		}
		if reason := graph.itemExclusion(key, target.items); reason != "" {
			summary.warn("%s: dropped %s relation to %s; the item is excluded (%s)", record.key, predicate, key, reason)
			continue
		}
		next = append(next, parsed.Scheme+"://zotero.org/"+targetLibrary+"/items/"+key)
	}
	if next == nil {
		return record
	}
	replacement := maps.Clone(relations)
	switch {
	case len(next) == 0:
		delete(replacement, predicate)
	case scalar:
		replacement[predicate] = next[0]
	default:
		replacement[predicate] = next
	}
	record.data = maps.Clone(record.data)
	record.data["relations"] = replacement
	return record
}
