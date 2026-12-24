// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sort"
	"sync"
	"testing"

	"zotio/internal/mutation"
)

// typedTagNames renders tags as "name/type" so order does not matter.
func typedTagNames(tags []map[string]any) []string {
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		out = append(out, fmt.Sprintf("%v/%d", tag["tag"], itemTagType(tag)))
	}
	sort.Strings(out)
	return out
}

// A merge is manual if either side was manual, whatever the tag order, the
// mirror agrees with what was sent, and undo restores both earlier types.
func TestTagsRenameMergeKeepsManualTypeAndUndoRestores(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before string
	}{
		{"automatic target first", `[{"tag":"ML","type":1},{"tag":"machine learning"}]`},
		{"automatic alias first", `[{"tag":"machine learning","type":1},{"tag":"ML"}]`},
		{"manual alias first", `[{"tag":"machine learning"},{"tag":"ML","type":1}]`},
		{"manual target first", `[{"tag":"ML"},{"tag":"machine learning","type":1}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
			dbPath := helpersTestDefaultDBPath(t, "zotio")
			itemsUpdateSeedMirrorRow(t, dbPath, `{"key":"K1","version":3,"data":{"key":"K1","itemType":"book","tags":`+tc.before+`}}`)
			var mu sync.Mutex
			tags := json.RawMessage(tc.before)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				item := `{"key":"K1","version":3,"data":{"key":"K1","tags":` + string(tags) + `}}`
				w.Header().Set("Last-Modified-Version", "3")
				switch {
				case r.Method == http.MethodPatch:
					var body struct{ Tags json.RawMessage }
					raw, _ := io.ReadAll(r.Body)
					if err := json.Unmarshal(raw, &body); err != nil {
						t.Errorf("patch body: %v", err)
					}
					tags = body.Tags
					w.WriteHeader(http.StatusNoContent)
				case r.URL.Path == "/users/0/items":
					_, _ = io.WriteString(w, "["+item+"]")
				default:
					_, _ = io.WriteString(w, item)
				}
			}))
			t.Cleanup(srv.Close)
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			mutationJournalRecorder = recordMutationJournal
			mirrorWriteThrough = applyMirrorWriteThrough
			t.Cleanup(func() { mutationJournalRecorder, mirrorWriteThrough = nil, nil })

			parse := func(raw []byte) []string {
				var list []map[string]any
				if err := json.Unmarshal(raw, &list); err != nil {
					t.Fatalf("decode tags %s: %v", raw, err)
				}
				return typedTagNames(list)
			}
			server := func() []string {
				mu.Lock()
				defer mu.Unlock()
				return parse(tags)
			}
			mirror := func() []string { return typedTagNames(itemsUpdateMirroredTags(t, dbPath, "K1")) }
			before := parse([]byte(tc.before))

			env := writePlaneTestMustRunMutationCmd(t, "rename", newTagsRenameCmd, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "--from", "machine learning", "--to", "ML")
			merged := []string{"ML/0"}
			if got := server(); !reflect.DeepEqual(got, merged) {
				t.Fatalf("server after rename = %v, want %v", got, merged)
			}
			if got := mirror(); !reflect.DeepEqual(got, merged) {
				t.Errorf("mirror after rename = %v, want %v", got, merged)
			}

			runID := journalRunID(t, env)
			undoTagRunToCompletion(t, runID)
			if got := server(); !reflect.DeepEqual(got, before) {
				t.Errorf("server after undo = %v, want %v", got, before)
			}
			if got := mirror(); !reflect.DeepEqual(got, before) {
				t.Errorf("mirror after undo = %v, want %v", got, before)
			}

			// Undoing the undo may refuse, but must never drop the merged tag.
			entries, err := mutation.ListEntries(helpersTestJournalDir(t))
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.Undoes != runID {
					continue
				}
				redo := newJournalCmd(&rootFlags{asJSON: true, yes: true, maxChanges: -1})
				redo.SilenceErrors, redo.SilenceUsage = true, true
				redo.SetArgs([]string{"undo", entry.RunID})
				redo.SetOut(io.Discard)
				redo.SetErr(io.Discard)
				_ = redo.ExecuteContext(context.Background())
			}
			hasTarget := false
			for _, got := range server() {
				hasTarget = hasTarget || got == "ML/0" || got == "ML/1"
			}
			if !hasTarget {
				t.Errorf("undoing the undo dropped the target tag: %v", server())
			}
		})
	}
}
