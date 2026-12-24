// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"zotio/internal/mutation"
)

type cascadeItem struct{ parent, itemType string }

// newCascadePlane is a write plane where deleting an item also deletes its
// descendants, as Zotero does. Keys in hidden exist but are not trashed.
func newCascadePlane(t *testing.T, items map[string]cascadeItem, hidden ...string) *[]string {
	t.Helper()
	var mu sync.Mutex
	writes := new([]string)
	order := []string{"PARENTA2", "ATTACHA2", "ANNOTAA2", "OTHERAA2"}
	row := func(key string) map[string]any {
		data := map[string]any{"key": key, "version": 1, "deleted": 1, "itemType": items[key].itemType}
		if parent := items[key].parent; parent != "" {
			data["parentItem"] = parent
		}
		// Newest first, so the trash listing puts each parent before its child.
		data["dateModified"] = fmt.Sprintf("2020-01-0%dT00:00:00Z", len(order)-slices.Index(order, key))
		if items[key].itemType == "attachment" {
			data["contentType"] = "application/pdf"
		}
		return map[string]any{"key": key, "version": 1, "data": data}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/users/0/items/")
		if r.Method == http.MethodGet && key == "trash" {
			rows := []any{}
			for _, k := range order {
				if _, ok := items[k]; ok && !slices.Contains(hidden, k) {
					rows = append(rows, row(k))
				}
			}
			_ = json.NewEncoder(w).Encode(rows)
			return
		}
		if parent, ok := strings.CutSuffix(key, "/children"); ok {
			rows := []any{}
			for _, k := range order {
				if it, ok := items[k]; ok && it.parent == parent {
					rows = append(rows, row(k))
				}
			}
			_ = json.NewEncoder(w).Encode(rows)
			return
		}
		if _, ok := items[key]; !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if r.Method == http.MethodGet {
			w.Header().Set("Last-Modified-Version", "1")
			_ = json.NewEncoder(w).Encode(row(key))
			return
		}
		*writes = append(*writes, key)
		gone := []string{key}
		for i := 0; i < len(gone); i++ {
			for k, it := range items {
				if it.parent == gone[i] {
					gone = append(gone, k)
				}
			}
		}
		for _, k := range gone {
			delete(items, k)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	return writes
}

func cascadeFixture() map[string]cascadeItem {
	return map[string]cascadeItem{
		"PARENTA2": {itemType: "book"},
		"ATTACHA2": {parent: "PARENTA2", itemType: "attachment"},
		"ANNOTAA2": {parent: "ATTACHA2", itemType: "annotation"},
		"OTHERAA2": {itemType: "book"},
	}
}

func planKeys(env mutation.Envelope) []string {
	var keys []string
	for _, op := range env.Plan.Operations {
		keys = append(keys, op.Key)
	}
	return keys
}

func TestPermanentDeletesRunDescendantsFirst(t *testing.T) {
	run := func(t *testing.T, trash bool, hidden []string, args, want []string) {
		t.Helper()
		for _, yes := range []bool{false, true} {
			writes := newCascadePlane(t, cascadeFixture(), hidden...)
			flags := &rootFlags{asJSON: true, yes: yes, allowDestructive: true, maxChanges: -1}
			cmd := newItemsDeleteCmd(flags)
			if trash {
				cmd = newItemsTrashEmptyCmd(flags)
			}
			env, err := runKeyed(t, cmd, "", args...)
			if err != nil {
				t.Fatalf("yes=%v: %v; result %+v", yes, err, env.Result)
			}
			if got := planKeys(env); !slices.Equal(got, want) {
				t.Fatalf("yes=%v: plan = %v, want %v", yes, got, want)
			}
			if yes && !slices.Equal(*writes, want) {
				t.Fatalf("writes = %v, want %v", *writes, want)
			}
		}
	}
	t.Run("delete chain", func(t *testing.T) {
		run(t, false, nil, []string{"--permanent", "PARENTA2", "OTHERAA2", "ATTACHA2", "ANNOTAA2"},
			[]string{"ANNOTAA2", "ATTACHA2", "PARENTA2", "OTHERAA2"})
	})
	t.Run("delete grandchild only", func(t *testing.T) {
		run(t, false, nil, []string{"--permanent", "PARENTA2", "ANNOTAA2"}, []string{"ANNOTAA2", "PARENTA2"})
	})
	t.Run("delete keeps a child already first", func(t *testing.T) {
		run(t, false, nil, []string{"--permanent", "ATTACHA2", "OTHERAA2", "PARENTA2"}, []string{"ATTACHA2", "OTHERAA2", "PARENTA2"})
	})
	t.Run("trash empty", func(t *testing.T) {
		run(t, true, nil, nil, []string{"ANNOTAA2", "ATTACHA2", "PARENTA2", "OTHERAA2"})
	})
	t.Run("trash empty with a live attachment between", func(t *testing.T) {
		run(t, true, []string{"ATTACHA2"}, nil, []string{"ANNOTAA2", "PARENTA2", "OTHERAA2"})
	})
}
