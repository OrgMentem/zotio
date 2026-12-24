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

// tags audit fix can rename two aliases of different types on one item. Undo
// takes the last rename back first, so no canonical tag stays behind.
func TestTagsAuditFixUndoRestoresTwoAliasesOfOneItem(t *testing.T) {
	for _, before := range []string{
		`[{"tag":"data science","type":1},{"tag":"Data  Science"}]`,
		`[{"tag":"Data  Science"},{"tag":"data science","type":1}]`,
		`[{"tag":"data science"},{"tag":"Data  Science","type":1}]`,
	} {
		t.Run(before, func(t *testing.T) {
			seedTagsAuditFixStore(t, []json.RawMessage{
				json.RawMessage(`{"key":"C1","version":1,"data":{"key":"C1","tags":[{"tag":"Data Science"}]}}`),
				json.RawMessage(`{"key":"C2","version":1,"data":{"key":"C2","tags":[{"tag":"Data Science"}]}}`),
				json.RawMessage(`{"key":"K1","version":3,"data":{"key":"K1","tags":` + before + `}}`),
			})
			var mu sync.Mutex
			tags := json.RawMessage(before)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Last-Modified-Version", "3")
				if r.Method == http.MethodPatch {
					var body struct{ Tags json.RawMessage }
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("patch body: %v", err)
					}
					tags = body.Tags
					w.WriteHeader(http.StatusNoContent)
					return
				}
				_, _ = io.WriteString(w, `{"key":"K1","version":3,"data":{"key":"K1","tags":`+string(tags)+`}}`)
			}))
			t.Cleanup(srv.Close)
			mutationJournalRecorder = recordMutationJournal
			t.Cleanup(func() { mutationJournalRecorder = nil })
			live := func() []string {
				mu.Lock()
				defer mu.Unlock()
				var list []map[string]any
				if err := json.Unmarshal(tags, &list); err != nil {
					t.Fatalf("decode tags %s: %v", tags, err)
				}
				return typedTagNames(list)
			}
			want := live()

			env, _, err := runTagsAuditFixCmd(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, srv.URL)
			if err != nil || env.Result == nil || env.Result.Summary.Applied != 2 {
				t.Fatalf("tags audit fix = %+v, %v; want two renames", env.Result, err)
			}
			if got := live(); !reflect.DeepEqual(got, []string{"Data Science/0"}) {
				t.Fatalf("tags after fix = %v", got)
			}
			undoTagRunToCompletion(t, journalRunID(t, env))
			if got := live(); !reflect.DeepEqual(got, want) {
				t.Errorf("tags after undo = %v, want %v", got, want)
			}
		})
	}
}
