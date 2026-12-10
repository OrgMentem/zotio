// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

func completeSnapshotResource(resource string, rows []json.RawMessage, branch string) (*snapshotResourceSection, error) {
	if resource == "collections" && branch != "" {
		var err error
		rows, err = snapshotCollectionBranch(rows, branch)
		if err != nil {
			return nil, err
		}
	}
	lock, err := buildExportLockfile("", "", rows)
	if err != nil {
		return nil, apiErr(fmt.Errorf("snapshot %s: %w", resource, err))
	}
	byKey := make(map[string]json.RawMessage, len(rows))
	for _, row := range rows {
		byKey[exportItemKey(row)] = row
	}
	for i, row := range lock.Items {
		rows[i] = byKey[row.Key]
	}
	return &snapshotResourceSection{Coverage: snapshotCoverageComplete, Count: len(rows), SHA256: lock.ContentSHA256, Objects: rows}, nil
}

func snapshotCollectionBranch(rows []json.RawMessage, root string) ([]json.RawMessage, error) {
	byKey := make(map[string]json.RawMessage, len(rows))
	children := make(map[string][]string)
	for _, row := range rows {
		var env struct {
			Key  string `json:"key"`
			Data struct {
				Parent json.RawMessage `json:"parentCollection"`
			} `json:"data"`
		}
		if err := json.Unmarshal(row, &env); err != nil {
			return nil, apiErr(fmt.Errorf("decoding snapshot collection: %w", err))
		}
		if env.Key == "" || byKey[env.Key] != nil {
			return nil, apiErr(fmt.Errorf("invalid or duplicate key %q in snapshot collection listing", env.Key))
		}
		byKey[env.Key] = row
		if len(env.Data.Parent) > 0 && env.Data.Parent[0] == '"' {
			var parent string
			if err := json.Unmarshal(env.Data.Parent, &parent); err != nil {
				return nil, apiErr(fmt.Errorf("decoding parent of snapshot collection %s: %w", env.Key, err))
			}
			children[parent] = append(children[parent], env.Key)
		}
	}
	if byKey[root] == nil {
		return nil, nil
	}
	queue := []string{root}
	seen := map[string]bool{}
	branch := make([]json.RawMessage, 0, 1)
	for i := 0; i < len(queue); i++ {
		key := queue[i]
		if seen[key] {
			return nil, apiErr(fmt.Errorf("snapshot collection %s has a parent cycle at %s", root, key))
		}
		seen[key] = true
		branch = append(branch, byKey[key])
		queue = append(queue, children[key]...)
	}
	return branch, nil
}

func snapshotResourceHasKey(section *snapshotResourceSection, key string) bool {
	if section.Coverage != snapshotCoverageComplete {
		return false
	}
	_, found := slices.BinarySearchFunc(section.Objects, key, func(row json.RawMessage, key string) int {
		return strings.Compare(exportItemKey(row), key)
	})
	return found
}
