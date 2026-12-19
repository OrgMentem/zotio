// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"zotio/internal/store"
)

// seedDeletedCollectionStore mirrors a library whose items name a live
// collection, a trashed one, a descendant of the trashed one, and a key the
// mirror has no collection row for.
func seedDeletedCollectionStore(t *testing.T, syncCollections bool) localQueryStore {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	collections := []json.RawMessage{
		json.RawMessage(`{"key":"LIVE2345","version":1,"data":{"key":"LIVE2345","name":"Live","parentCollection":false}}`),
		json.RawMessage(`{"key":"TRSH2345","version":2,"data":{"key":"TRSH2345","name":"Old project","parentCollection":false,"deleted":true}}`),
		json.RawMessage(`{"key":"CHLD2345","version":2,"data":{"key":"CHLD2345","name":"Old child","parentCollection":"TRSH2345"}}`),
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"AAAA2345","version":1,"data":{"key":"AAAA2345","itemType":"journalArticle","title":"Live only","collections":["LIVE2345"]}}`),
		json.RawMessage(`{"key":"BBBB2345","version":1,"data":{"key":"BBBB2345","itemType":"journalArticle","title":"In the trashed one","collections":["LIVE2345","TRSH2345"]}}`),
		json.RawMessage(`{"key":"CCCC2345","version":1,"data":{"key":"CCCC2345","itemType":"journalArticle","title":"Under the trashed one","collections":["CHLD2345"]}}`),
		json.RawMessage(`{"key":"DDDD2345","version":1,"data":{"key":"DDDD2345","itemType":"journalArticle","title":"Unknown","collections":["UNKN2345"]}}`),
		json.RawMessage(`{"key":"EEEE2345","version":1,"data":{"key":"EEEE2345","itemType":"journalArticle","title":"Trashed item","collections":["TRSH2345"],"deleted":1}}`),
	}
	if _, _, err := db.UpsertBatch("collections", collections); err != nil {
		t.Fatalf("seed collections: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	if err := db.SaveSyncState("items", "", len(items)); err != nil {
		t.Fatalf("save items sync state: %v", err)
	}
	if syncCollections {
		if err := db.SaveSyncState("collections", "", len(collections)); err != nil {
			t.Fatalf("save collections sync state: %v", err)
		}
	}
	return localQueryStore{db}
}

func TestLibraryHealthItemInDeletedCollection(t *testing.T) {
	db := seedDeletedCollectionStore(t, true)
	report, err := assembleHealthReport(context.Background(), db, newHealthCtx("all", false), "all", healthPresets["all"], "", scopeResult{All: true, Expr: "library"})
	if err != nil {
		t.Fatalf("assembleHealthReport: %v", err)
	}
	got := map[string]Finding{}
	for _, f := range report.allFindings {
		if f.Kind == itemInDeletedCollectionKind {
			got[f.ItemKey] = f
		}
	}
	if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, []string{"BBBB2345", "CCCC2345", "DDDD2345"}) {
		t.Fatalf("reported items = %v, want BBBB2345, CCCC2345, DDDD2345 (a live membership and a trashed item are not findings)", keys)
	}
	for key, f := range got {
		if f.Severity != sevInfo {
			t.Errorf("%s severity = %q, want info", key, f.Severity)
		}
	}

	if ev := got["BBBB2345"].Evidence; !reflect.DeepEqual(ev["trashed_collections"], []staleCollectionRef{{Key: "TRSH2345", Name: "Old project"}}) || ev["unknown_collections"] != nil {
		t.Errorf("BBBB2345 evidence = %#v, want only the trashed TRSH2345 (LIVE2345 is live)", ev)
	}
	if ev := got["CCCC2345"].Evidence; !reflect.DeepEqual(ev["trashed_collections"], []staleCollectionRef{{Key: "CHLD2345", Name: "Old child", TrashedVia: "TRSH2345"}}) {
		t.Errorf("CCCC2345 evidence = %#v, want CHLD2345 trashed via its trashed parent", ev)
	}
	if ev := got["DDDD2345"].Evidence; !reflect.DeepEqual(ev["unknown_collections"], []string{"UNKN2345"}) || ev["trashed_collections"] != nil {
		t.Errorf("DDDD2345 evidence = %#v, want UNKN2345 reported as unknown", ev)
	}
	if a := got["BBBB2345"].RecommendedAction; a == nil || a.Command != "zotio items move BBBB2345 --from TRSH2345" {
		t.Errorf("BBBB2345 action = %+v, want the preview-first items move --from command", a)
	}
	if line := formatFindingLine(got["DDDD2345"]); !strings.Contains(line, "unknown collection UNKN2345") {
		t.Errorf("human line %q does not name the unknown collection", line)
	}

	steps := map[string]healthRemediationPlanStep{}
	for _, step := range report.RemediationPlan {
		if step.Kind == itemInDeletedCollectionKind {
			steps[step.Command] = step
		}
	}
	for command, keys := range map[string][]string{
		"zotio items move --from TRSH2345 --keys-from -": {"BBBB2345"},
		"zotio items move --from CHLD2345 --keys-from -": {"CCCC2345"},
		"zotio items move --from UNKN2345 --keys-from -": {"DDDD2345"},
	} {
		step, ok := steps[command]
		if !ok || !slices.Equal(step.Keys, keys) || !step.Preview || !step.Scoped {
			t.Errorf("remediation step %q = %+v, want scoped preview with keys %v", command, step, keys)
		}
	}
}

// Without a collections pass every membership would read as unknown, so the
// check must refuse loudly instead of reporting the whole library.
func TestLibraryHealthItemInDeletedCollectionSkipsWithoutCollectionsSync(t *testing.T) {
	db := seedDeletedCollectionStore(t, false)
	findings, skip, err := runItemInDeletedCollection(context.Background(), db, newHealthCtx("all", false))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if skip == nil || skip.Precondition != preconditionSyncedStore || len(skip.Remediation) == 0 {
		t.Fatalf("skip = %+v, want a synced_store skip with remediation", skip)
	}
	if len(findings) != 0 {
		t.Fatalf("findings = %+v, want none while collections are unsynced", findings)
	}
}

// The check is info: it runs in `all` with the other info checks and stays
// out of `quick`, which holds only critical/high checks.
func TestLibraryHealthItemInDeletedCollectionPresets(t *testing.T) {
	if !slices.Contains(healthPresets["all"], itemInDeletedCollectionKind) {
		t.Errorf("all preset lacks %s", itemInDeletedCollectionKind)
	}
	if slices.Contains(healthPresets["quick"], itemInDeletedCollectionKind) {
		t.Errorf("quick preset carries the info check %s", itemInDeletedCollectionKind)
	}
}
