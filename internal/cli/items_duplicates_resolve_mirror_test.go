// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"zotio/internal/store"
)

// dupMirrorFixture seeds the mirror with rows that name library users/<id>,
// as synced rows do, and installs the production mirror hook.
func dupMirrorFixture(t *testing.T, items map[string]map[string]any, libraryID int) *duplicateResolveTestServer {
	t.Helper()
	srv, rows := dupMergeState(t, items)
	for i, row := range rows {
		var obj map[string]any
		if err := json.Unmarshal(row, &obj); err != nil {
			t.Fatal(err)
		}
		obj["library"] = map[string]any{"type": "user", "id": libraryID}
		encoded, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		rows[i] = encoded
	}
	seedDuplicateResolveStore(t, rows)
	installMirrorWriteThrough(t)
	return srv
}

func dupMirrorOpen(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// dupMirrorRows returns every mirror row and pending marker, so a test can
// prove a run left the mirror exactly as it was.
func dupMirrorRows(t *testing.T) []string {
	t.Helper()
	db := dupMirrorOpen(t)
	var out []string
	for _, query := range []string{
		`SELECT resource_type || '/' || id || '=' || data AS row FROM resources ORDER BY resource_type, id`,
		`SELECT 'pending:' || resource_type || '/' || id || '=' || changes AS row FROM pending_writes ORDER BY resource_type, id`,
	} {
		rows, err := localQueryStore{Store: db}.QueryRaw(query)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			out = append(out, sqlStringValue(row["row"]))
		}
	}
	return out
}

func dupMirrorLocalKeys(t *testing.T, path string) []string {
	t.Helper()
	raw, _, err := resolveLocal(context.Background(), "items", true, path, nil, "test")
	if err != nil {
		t.Fatalf("local read %s: %v", path, err)
	}
	var rows []struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("decode local read %s: %v", path, err)
	}
	keys := make([]string, 0, len(rows))
	for _, row := range rows {
		keys = append(keys, row.Key)
	}
	slices.Sort(keys)
	return keys
}

func TestDuplicateResolveMergeUpdatesMirrorFromWebAPI(t *testing.T) {
	items := dupMergeRecords()
	dupMergeAddChildren(items)
	srv := dupMirrorFixture(t, items, 42)

	applied, err := dupMergeRun(t, srv, true)
	if err != nil || applied.Result == nil || applied.Result.Summary.Applied != 1 {
		t.Fatalf("apply = %+v, err = %v", applied, err)
	}
	if len(applied.Warnings) != 0 {
		t.Errorf("warnings = %v; the mirror was updated, so none apply", applied.Warnings)
	}
	wantRead := strings.Join([]string{resolveNote, resolveKept, resolveMarked, resolveSource}, ",")
	if !slices.Equal(srv.keyedReads, []string{wantRead}) {
		t.Errorf("keyed reads = %v, want one read of %s", srv.keyedReads, wantRead)
	}

	preview, err := dupMergeRun(t, srv, false)
	if err != nil || len(preview.Plan.Operations) != 0 {
		t.Fatalf("preview after the merge = %+v, err = %v; want no pair left to merge", preview.Plan.Operations, err)
	}

	raw, _, err := resolveLocal(context.Background(), "items", false, "/items/"+resolveSource, nil, "test")
	if err != nil {
		t.Fatalf("local get of the duplicate: %v", err)
	}
	var dup struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &dup); err != nil || !duplicateResolveTruthy(dup.Data["deleted"]) {
		t.Errorf("local get of the duplicate = %s (%v); want it in the trash", raw, err)
	}
	if _, err := dupMirrorOpen(t).Get("items-trash", resolveSource); err != nil {
		t.Errorf("trash mirror row of the duplicate: %v", err)
	}
	if children := dupMirrorLocalKeys(t, "/items/"+resolveKept+"/children"); !slices.Equal(children, []string{resolveNote, resolveKeptPDF, resolveMarked}) {
		t.Errorf("local children of the kept item = %v", children)
	}

	db := dupMirrorOpen(t)
	keptRaw, err := db.Get("items", resolveKept)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := duplicateResolveItemFromRaw(resolveKept, keptRaw)
	if err != nil {
		t.Fatal(err)
	}
	relations, _ := kept.Data["relations"].(map[string]any)
	if kept.Data["abstractNote"] != "Only abstract" || !slices.Contains(duplicateResolveRelationValues(relations["dc:replaces"]), resolveUserURI+resolveSource) {
		t.Errorf("mirrored kept item = %+v; want the Web API's merged copy", kept.Data)
	}
	pending, err := db.PendingWrites("items")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{resolveKept, resolveSource, resolveNote, resolveMarked} {
		if _, ok := pending[key]; !ok {
			t.Errorf("no pending-write marker for %s; the next sync could not confirm it", key)
		}
	}
	if _, ok := pending[resolvePlain]; ok {
		t.Errorf("pending-write marker for %s, which the merge did not change", resolvePlain)
	}
}

func TestDuplicateResolveMergeMirrorReadFailureLeavesRows(t *testing.T) {
	items := dupMergeRecords()
	dupMergeAddChildren(items)
	srv := dupMirrorFixture(t, items, 42)
	srv.keyedReadStatus = http.StatusForbidden
	before := dupMirrorRows(t)

	applied, err := dupMergeRun(t, srv, true)
	if err != nil || applied.Result == nil || applied.Result.Summary.Applied != 1 {
		t.Fatalf("apply = %+v, err = %v", applied, err)
	}
	if len(srv.keyedReads) != 1 {
		t.Errorf("keyed reads = %v, want one attempt", srv.keyedReads)
	}
	if after := dupMirrorRows(t); !slices.Equal(after, before) {
		t.Errorf("a failed read changed the mirror:\nbefore %v\nafter  %v", before, after)
	}
	if len(applied.Warnings) != 1 || !strings.Contains(applied.Warnings[0], resolveSource) ||
		!strings.Contains(applied.Warnings[0], resolveKept) || !strings.Contains(applied.Warnings[0], "zotio sync") {
		t.Errorf("warnings = %v; want one that names the pair and the sync", applied.Warnings)
	}
}

func TestDuplicateResolveMergeSkipsMirrorOfAnotherLibrary(t *testing.T) {
	items := dupMergeRecords()
	dupMergeAddChildren(items)
	srv := dupMirrorFixture(t, items, 99)
	before := dupMirrorRows(t)

	applied, err := dupMergeRun(t, srv, true)
	if err != nil || applied.Result == nil || applied.Result.Summary.Applied != 1 {
		t.Fatalf("apply = %+v, err = %v", applied, err)
	}
	if len(srv.keyedReads) != 0 {
		t.Errorf("keyed reads = %v; a mirror of another library needs none", srv.keyedReads)
	}
	if after := dupMirrorRows(t); !slices.Equal(after, before) {
		t.Errorf("the mirror of users/99 took rows of users/42:\nbefore %v\nafter  %v", before, after)
	}
	if len(applied.Warnings) != 1 || !strings.Contains(applied.Warnings[0], "users/99") || !strings.Contains(applied.Warnings[0], "users/42") {
		t.Errorf("warnings = %v; want one that names both libraries", applied.Warnings)
	}
}
