// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"zotio/internal/mutation"
	"zotio/internal/store"
)

func seedTagsAuditFixStore(t *testing.T, items []json.RawMessage) {
	t.Helper()
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	cliTestSeedItemsStore(t, items)
}

func duplicateTagAuditItems() []json.RawMessage {
	return []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":1,"data":{"key":"K1","tags":[{"tag":"Data Science","type":0}]}}`),
		json.RawMessage(`{"key":"K2","version":2,"data":{"key":"K2","tags":[{"tag":"Data Science","type":0},{"tag":"data science","type":0}]}}`),
		json.RawMessage(`{"key":"K3","version":3,"data":{"key":"K3","tags":[{"tag":"Data  Science","type":0}]}}`),
	}
}

// serveTagAuditFixItem answers the single-item read apply performs to resolve
// the write plane's precondition version. Returns false for non-GET so callers
// keep their own PATCH handling.
func serveTagAuditFixItem(w http.ResponseWriter, r *http.Request, items []json.RawMessage) bool {
	if r.Method != http.MethodGet {
		return false
	}
	key := strings.TrimPrefix(r.URL.Path, "/users/0/items/")
	for _, item := range items {
		if jsonStringField(item, "key") == key {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(item)
			return true
		}
	}
	http.Error(w, "unknown item "+key, http.StatusNotFound)
	return true
}

func runTagsAuditFixCmd(t *testing.T, flags *rootFlags, baseURL string) (mutation.Envelope, string, error) {
	t.Helper()
	t.Setenv("ZOTERO_BASE_URL", baseURL+"/users/0")
	cmd := newTagsAuditCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"fix"})
	err := cmd.Execute()
	var env mutation.Envelope
	if out.Len() > 0 {
		if decodeErr := json.Unmarshal(out.Bytes(), &env); decodeErr != nil {
			t.Fatalf("decode envelope %q: %v", out.String(), decodeErr)
		}
	}
	return env, out.String(), err
}

func TestTagsAuditFixPreviewPlansRenamesWithoutWrites(t *testing.T) {
	seedTagsAuditFixStore(t, duplicateTagAuditItems())
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, "preview must not call Zotero", http.StatusInternalServerError)
	}))
	defer srv.Close()

	env, _, err := runTagsAuditFixCmd(t, &rootFlags{asJSON: true, maxChanges: -1}, srv.URL)
	if err != nil {
		t.Fatalf("tags audit fix preview: %v", err)
	}
	if requests != 0 {
		t.Fatalf("preview made %d Zotero request(s), want 0", requests)
	}
	if !env.OK || env.Mode != "preview" || env.PreviewReason != "default" || env.Result != nil {
		t.Fatalf("preview envelope = %+v, want ok preview without result", env)
	}
	if env.Plan.Summary.Planned != 2 || len(env.Plan.Operations) != 2 {
		t.Fatalf("planned ops = summary %+v len %d, want 2", env.Plan.Summary, len(env.Plan.Operations))
	}
	for _, op := range env.Plan.Operations {
		if op.Kind != "tag_rename" || op.Destructive {
			t.Errorf("op = %+v, want non-destructive tag_rename", op)
		}
		// "tags" (plural) is the field name applyChangeToItemData special-cases
		// for membership replay; "tag" (singular) used to fall through to the
		// fail-open scalar-set branch and corrupt the local mirror.
		if len(op.Changes) != 1 || op.Changes[0].Field != "tags" || op.Changes[0].Add != "Data Science" {
			t.Errorf("changes = %+v, want tag rename to canonical Data Science", op.Changes)
		}
		if remove, ok := op.Changes[0].Remove.(string); !ok || (remove != "data science" && remove != "Data  Science") {
			t.Errorf("changes = %+v, want Remove to be the alias being renamed", op.Changes)
		}
	}
}

// The other half of New-1: a mirror row with no version (write-through strips it
// from rows it replays) aborted the WHOLE batch with "item <key> missing
// version", so one freshly-written item took down every planned group. The batch
// must plan straight through it.
func TestTagsAuditFixPlansThroughVersionlessMirrorRows(t *testing.T) {
	// K2 carries the alias and has NO version field, exactly as write-through
	// leaves a row it has just replayed.
	seedTagsAuditFixStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":1,"data":{"key":"K1","tags":[{"tag":"Data Science","type":0}]}}`),
		json.RawMessage(`{"key":"K2","data":{"key":"K2","tags":[{"tag":"Data Science","type":0},{"tag":"data science","type":0}]}}`),
	})
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, "preview must not call Zotero", http.StatusInternalServerError)
	}))
	defer srv.Close()

	env, out, err := runTagsAuditFixCmd(t, &rootFlags{asJSON: true, maxChanges: -1}, srv.URL)
	if err != nil {
		t.Fatalf("tags audit fix aborted on a version-less mirror row: %v (out %s)", err, out)
	}
	if requests != 0 {
		t.Fatalf("preview made %d Zotero request(s), want 0", requests)
	}
	if env.Plan.Summary.Planned == 0 {
		t.Fatalf("planned nothing: the version-less row was skipped. envelope = %+v", env)
	}
	for _, op := range env.Plan.Operations {
		if op.Key == "K2" {
			return
		}
	}
	t.Fatalf("no op planned for the version-less item K2: operations = %+v", env.Plan.Operations)
}

func TestTagsAuditFixApplyRenamesEachAlias(t *testing.T) {
	seedTagsAuditFixStore(t, duplicateTagAuditItems())
	patches := map[string]map[string]any{}
	items := duplicateTagAuditItems()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveTagAuditFixItem(w, r, items) {
			return
		}
		switch r.Method {
		case http.MethodPatch:
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			patches[r.URL.Path] = body
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	env, _, err := runTagsAuditFixCmd(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, srv.URL)
	if err != nil {
		t.Fatalf("tags audit fix apply: %v", err)
	}
	if len(patches) != 2 {
		t.Fatalf("patches=%d, want 2", len(patches))
	}
	for _, path := range []string{"/users/0/items/K2", "/users/0/items/K3"} {
		body, ok := patches[path]
		if !ok {
			t.Fatalf("missing PATCH for %s; got %#v", path, patches)
		}
		tags, ok := body["tags"].([]any)
		if !ok || len(tags) == 0 {
			t.Fatalf("PATCH %s tags = %#v, want non-empty array", path, body["tags"])
		}
		for _, raw := range tags {
			tag, ok := raw.(map[string]any)
			if !ok {
				t.Fatalf("PATCH %s tag entry = %#v", path, raw)
			}
			if tag["tag"] == "Data  Science" || tag["tag"] == "data science" {
				t.Fatalf("PATCH %s left alias tag in %#v", path, tags)
			}
		}
	}
	if !env.OK || env.Mode != "apply" || env.Result == nil {
		t.Fatalf("apply envelope = %+v, want ok apply with result", env)
	}
	if env.Result.Summary.Applied != 2 || len(env.Result.Items) != 2 {
		t.Fatalf("apply result = %+v, want two applied", env.Result)
	}
	for _, item := range env.Result.Items {
		if item.Status != "applied" {
			t.Errorf("result item = %+v, want applied", item)
		}
	}
}

// smallTagAuditItems is the smallest fixture that still proves the
// max-changes cap boundary: two canonical items plus four alias spellings
// plan four renames, so a cap of 3 refuses and a cap of 4 applies.
func smallTagAuditItems() []json.RawMessage {
	return []json.RawMessage{
		json.RawMessage(`{"key":"C1","version":1,"data":{"key":"C1","tags":[{"tag":"Data Science","type":0}]}}`),
		json.RawMessage(`{"key":"C2","version":2,"data":{"key":"C2","tags":[{"tag":"Data Science","type":0}]}}`),
		json.RawMessage(`{"key":"A1","version":3,"data":{"key":"A1","tags":[{"tag":"data science","type":0}]}}`),
		json.RawMessage(`{"key":"A2","version":4,"data":{"key":"A2","tags":[{"tag":"data science","type":0}]}}`),
		json.RawMessage(`{"key":"B1","version":5,"data":{"key":"B1","tags":[{"tag":"Data  Science","type":0}]}}`),
		json.RawMessage(`{"key":"B2","version":6,"data":{"key":"B2","tags":[{"tag":"Data  Science","type":0}]}}`),
	}
}

func TestTagsAuditFixMaxChangesCountsItemWrites(t *testing.T) {
	fastRetryBackoff(t)
	items := smallTagAuditItems()
	seedTagsAuditFixStore(t, items)
	patches := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveTagAuditFixItem(w, r, items) {
			return
		}
		if r.Method != http.MethodPatch {
			http.Error(w, "unexpected request", http.StatusMethodNotAllowed)
			return
		}
		patches++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	refused, refusedJSON, err := runTagsAuditFixCmd(t, &rootFlags{asJSON: true, yes: true, maxChanges: 3}, srv.URL)
	if err == nil {
		t.Fatal("tags audit fix apply succeeded, want max_changes_exceeded error")
	}
	if refused.OK || refused.Error == nil || refused.Error.Code != "max_changes_exceeded" {
		t.Fatalf("refused envelope = %+v, want max_changes_exceeded", refused)
	}
	if refused.Plan.Summary.Planned != 4 || len(refused.Plan.Operations) != 4 {
		t.Fatalf("refused plan = summary %+v len %d, want 4 item writes", refused.Plan.Summary, len(refused.Plan.Operations))
	}
	if !bytes.Contains([]byte(refusedJSON), []byte(`"planned": 4`)) {
		t.Fatalf("preview JSON %q does not include planned item-write count 4", refusedJSON)
	}
	if patches != 0 {
		t.Fatalf("refused apply made %d PATCH request(s), want 0", patches)
	}

	seedTagsAuditFixStore(t, items)
	applied, _, err := runTagsAuditFixCmd(t, &rootFlags{asJSON: true, yes: true, maxChanges: 4}, srv.URL)
	if err != nil {
		t.Fatalf("tags audit fix apply at cap: %v", err)
	}
	if !applied.OK || applied.Result == nil || applied.Plan.Summary.Planned != 4 || applied.Result.Summary.Applied != 4 {
		t.Fatalf("applied envelope = %+v, want 4 planned/applied item writes", applied)
	}
	if patches != 4 {
		t.Fatalf("PATCH requests after allowed apply = %d, want 4", patches)
	}
}

func TestTagsAuditFixNoAliasesIsEmptyPlan(t *testing.T) {
	seedTagsAuditFixStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":1,"data":{"key":"K1","tags":[{"tag":"Solo","type":0}]}}`),
		json.RawMessage(`{"key":"K2","version":2,"data":{"key":"K2","tags":[{"tag":"Unique","type":0}]}}`),
	})
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, "empty apply must not call Zotero", http.StatusInternalServerError)
	}))
	defer srv.Close()

	env, _, err := runTagsAuditFixCmd(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, srv.URL)
	if err != nil {
		t.Fatalf("tags audit fix empty apply: %v", err)
	}
	if requests != 0 {
		t.Fatalf("empty plan made %d Zotero request(s), want 0", requests)
	}
	if !env.OK || env.Mode != "apply" || env.Plan.Summary.Planned != 0 || len(env.Plan.Operations) != 0 {
		t.Fatalf("empty envelope = %+v, want ok apply with no ops", env)
	}
	if env.Result == nil || env.Result.Summary.Attempted != 0 || len(env.Result.Items) != 0 {
		t.Fatalf("empty result = %+v, want no attempted items", env.Result)
	}
}

// One read serves every alias; the ops keep the order of the plans.
func TestBuildTagAuditFixOpsCoversEveryAlias(t *testing.T) {
	db := seedStoreWithItems(t, []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":1,"data":{"key":"K1","tags":[{"tag":"ml"},{"tag":"ai"},{"tag":"ML"}]}}`),
		json.RawMessage(`{"key":"K2","version":1,"data":{"key":"K2","tags":[{"tag":"ml"}]}}`),
		json.RawMessage(`{"key":"K3","version":1,"data":{"key":"K3","deleted":1,"tags":[{"tag":"ml"}]}}`),
		json.RawMessage(`{"key":"K4","version":1,"data":{"key":"K4","tags":[]}}`),
	})
	plans := []tagAuditPlan{{Canonical: "Machine Learning", Aliases: []string{"ml", "ML"}}, {Canonical: "AI", Aliases: []string{"ai", "Ai"}}}
	ops, err := buildTagAuditFixOps(db, plans, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, op := range ops {
		got = append(got, op.ID)
	}
	want := []string{"tags.audit.fix:ml:K1", "tags.audit.fix:ml:K2", "tags.audit.fix:ML:K1", "tags.audit.fix:ai:K1"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("ops = %v, want %v", got, want)
	}
}

// TestBuildTagAuditFixOpsEmitsTagsChange guards the same mirror-corruption
// regression as the `tags rename` producer: buildTagAuditFixOps used to emit
// the singular field name "tag", which bypassed applyChangeToItemData's
// tags-membership branch. It must emit plural "tags" with the alias in Remove
// and the canonical name in Add, preserving the alias's manual/automatic
// type so a fix-up rename never flips it.
func TestBuildTagAuditFixOpsEmitsTagsChange(t *testing.T) {
	seedTagsAuditFixStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":1,"data":{"key":"K1","tags":[{"tag":"ml","type":1}]}}`),
	})
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()

	plans := []tagAuditPlan{{Canonical: "Machine Learning", Aliases: []string{"ml"}}}
	ops, err := buildTagAuditFixOps(localQueryStore{db}, plans, func(tagRenameUpdate) (string, any, error) {
		return "applied", nil, nil
	})
	if err != nil {
		t.Fatalf("buildTagAuditFixOps: %v", err)
	}
	if len(ops) != 1 || len(ops[0].Changes) != 1 {
		t.Fatalf("ops = %+v, want one op with one change", ops)
	}

	change := ops[0].Changes[0]
	if change.Field != "tags" || change.Remove != "ml" || change.Add != "Machine Learning" || change.TagType != 1 {
		t.Fatalf("change = %+v, want tags rename ml->Machine Learning preserving automatic type", change)
	}
}

func TestTagsAuditFixMissingStoreIsPreconditionError(t *testing.T) {
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	_, out, err := runTagsAuditFixCmd(t, &rootFlags{}, "http://127.0.0.1:1")
	assertMissingStoreIsPrecondition(t, err, out)
}

// --keys-from "$UNSET" must not rename on every item of the library.
func TestTagsAuditFixRefusesEmptyKeysFrom(t *testing.T) {
	for _, value := range []string{"", "  "} {
		cmd := newTagsAuditFixCmd(&rootFlags{yes: true, maxChanges: -1})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs([]string{"--keys-from", value})
		if err := cmd.Execute(); ExitCode(err) != 2 || !strings.Contains(err.Error(), "--keys-from") {
			t.Errorf("--keys-from %q: err = %v, want usage exit 2", value, err)
		}
	}
}
