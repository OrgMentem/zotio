// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zotio/internal/mutation"
)

func TestBatchTagsChecksEachReceiptAgainstItsRequest(t *testing.T) {
	for name, body := range map[string]string{
		"wrong success key":  `{"success":{"0":"WRONGAA2"},"unchanged":{"1":"ITEMAAA3"}}`,
		"contradictory keys": `{"success":{"0":"ITEMAAA2"},"successful":{"0":{"key":"WRONGAA2"}},"unchanged":{"1":"ITEMAAA3"}}`,
		"wrong failure key":  `{"failed":{"0":{"key":"WRONGAA2","code":412}},"unchanged":{"1":"ITEMAAA3"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			helpersTestIsolateConfigEnv(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					writeBatchTagFixtureGet(w, r)
					return
				}
				_, _ = io.WriteString(w, body)
			}))
			t.Cleanup(srv.Close)
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			cmd := newItemsTagsCmd(&rootFlags{asJSON: true, yes: true, maxChanges: -1})
			env, err := runKeyed(t, cmd, "", "add", "--batch", "--tag", "sweep", "ITEMAAA2", "ITEMAAA3")
			if err == nil || env.Result == nil || len(env.Result.Items) != 2 {
				t.Fatalf("err=%v envelope=%+v", err, env)
			}
			first, second := env.Result.Items[0], env.Result.Items[1]
			reason, _ := first.Reason.(map[string]any)
			if first.Status != "failed" || reason["outcome"] != "unknown" || second.Status != "no_op" || env.Result.Summary.Applied != 0 {
				t.Fatalf("wrong key must stay unknown and unchanged must not become an edit: %+v", env.Result)
			}
		})
	}
}

type itemTagTestServer = writePlaneTestServer

func newItemTagTestServer(t *testing.T, versions map[string]string, tags map[string][]map[string]any) *itemTagTestServer {
	return writePlaneTestNewItemServer(t, "tags", versions, tags)
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return string(data)
}

func runItemsTagsTestCmd(t *testing.T, srv *writePlaneTestServer, flags *rootFlags, args ...string) (mutation.Envelope, string) {
	t.Helper()
	t.Setenv("ZOTERO_BASE_URL", srv.server.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	cmd := newItemsTagsCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err := cmd.Execute()
	var env mutation.Envelope
	if out.Len() > 0 {
		if err2 := json.Unmarshal(out.Bytes(), &env); err2 != nil {
			t.Fatalf("decode mutation envelope %q: %v (execute err %v; stderr=%s)", out.String(), err2, err, errOut.String())
		}
	}
	if err != nil && out.Len() == 0 {
		t.Fatalf("items tags %v: %v; stderr=%s", args, err, errOut.String())
	}
	if err != nil && env.Result == nil && env.Plan.Summary.Selected == 0 && len(env.Plan.Operations) == 0 {
		// Command error without a mutation envelope (e.g. flag validation). Still fatal.
		t.Fatalf("items tags %v: %v; stderr=%s; envelope=%+v", args, err, errOut.String(), env)
	}
	// For mutation-incomplete (failed/conflict) the engine returns an error but
	// still emits a JSON envelope with Result. Return the envelope so callers
	// can assert per-item status; the error is intentionally not fatal here.
	return env, errOut.String()
}

// A request-level conflict cannot turn a failed batch into an idempotent
// create no-op or append another JSON document after the mutation envelope.
func TestItemsTagsBatchRequestConflictPreservesSingleEnvelope(t *testing.T) {
	for _, operation := range []string{"add", "remove"} {
		for _, status := range []int{http.StatusConflict, http.StatusPreconditionFailed} {
			for _, idempotent := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%d/idempotent=%t", operation, status, idempotent), func(t *testing.T) {
					b := newBatchTagServer(t, []string{"ITEMAAA2", "ITEMAAA3"})
					b.postFailureStatus = status
					if operation == "remove" {
						b.existing["ITEMAAA2"] = []map[string]any{{"tag": "sweep"}}
						b.existing["ITEMAAA3"] = []map[string]any{{"tag": "sweep"}}
					}
					t.Setenv("ZOTERO_BASE_URL", b.server.URL+"/users/0")
					t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
					root := newRootCmd(&rootFlags{})
					root.SilenceErrors, root.SilenceUsage = true, true
					var out, errOut bytes.Buffer
					root.SetOut(&out)
					root.SetErr(&errOut)
					args := []string{"items", "tags", operation, "--batch", "--tag", "sweep", "ITEMAAA2", "ITEMAAA3", "--yes", "--json"}
					if idempotent {
						args = append(args, "--idempotent")
					}
					root.SetArgs(args)

					err := root.Execute()
					if err == nil || ExitCode(err) != 5 {
						t.Fatalf("error = %v (exit %d), want request-level API error at exit 5; stdout = %q", err, ExitCode(err), out.String())
					}
					if !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", status)) {
						t.Errorf("error = %q, want HTTP %d", err, status)
					}
					var env mutation.Envelope
					decoder := json.NewDecoder(&out)
					if decodeErr := decoder.Decode(&env); decodeErr != nil {
						t.Fatalf("decode mutation envelope: %v; stdout = %q", decodeErr, out.String())
					}
					var extra any
					if decodeErr := decoder.Decode(&extra); decodeErr != io.EOF {
						t.Fatalf("extra JSON after mutation envelope: %v (decode error %v); stdout = %q", extra, decodeErr, out.String())
					}
					if env.OK || env.Result == nil || env.Result.Summary.Failed != 2 || env.Result.Summary.Applied != 0 {
						t.Errorf("envelope = %+v, want both items failed and none applied", env)
					}
					if env.Result != nil {
						for _, item := range env.Result.Items {
							if item.Status != "failed" {
								t.Errorf("item %s status = %q, want failed", item.Key, item.Status)
							}
						}
					}
				})
			}
		}
	}
}

func TestItemsTagsAddNewTagApplies(t *testing.T) {
	srv := writePlaneTestNewItemServer(t, "tags", map[string]string{"ITEMAAA2": "42"}, map[string][]map[string]any{
		"ITEMAAA2": {{"tag": "existing", "type": float64(0)}},
	})

	env, _ := runItemsTagsTestCmd(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "add", "--tag", "fresh", "ITEMAAA2")
	if !env.OK || env.Mode != "apply" || env.Result == nil || env.Result.Summary.Applied != 1 || env.Result.Items[0].Status != "applied" {
		t.Fatalf("env = %+v, want one applied item", env)
	}
	if srv.patchCounts["ITEMAAA2"] != 1 {
		t.Fatalf("PATCH count = %d, want 1", srv.patchCounts["ITEMAAA2"])
	}
	if srv.patchHeaders["ITEMAAA2"] != "42" {
		t.Errorf("If-Unmodified-Since-Version = %q, want 42", srv.patchHeaders["ITEMAAA2"])
	}
	if !patchBodyHasTag(srv.patchBodies["ITEMAAA2"], "fresh") {
		t.Errorf("PATCH body = %+v, want fresh tag", srv.patchBodies["ITEMAAA2"])
	}
}

func TestItemsTagsAddAutomaticTagType(t *testing.T) {
	t.Run("automatic new tag", func(t *testing.T) {
		srv := writePlaneTestNewItemServer(t, "tags", map[string]string{"ITEMAAA2": "42"}, map[string][]map[string]any{
			"ITEMAAA2": {{"tag": "existing", "type": float64(0)}},
		})

		env, _ := runItemsTagsTestCmd(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "add", "--automatic", "--tag", "x", "ITEMAAA2")
		if !env.OK || env.Result == nil || env.Result.Summary.Applied != 1 {
			t.Fatalf("env = %+v, want one applied item", env)
		}
		if got := env.Plan.Operations[0].Changes[0].TagType; got != 1 {
			t.Fatalf("planned tag type = %d, want 1", got)
		}
		if got := patchBodyTag(srv.patchBodies["ITEMAAA2"], "x"); got["type"] != float64(1) {
			t.Errorf("automatic tag = %+v, want type 1", got)
		}
	})

	t.Run("manual new tag", func(t *testing.T) {
		srv := writePlaneTestNewItemServer(t, "tags", map[string]string{"ITEMAAA2": "42"}, map[string][]map[string]any{
			"ITEMAAA2": {{"tag": "existing", "type": float64(0)}},
		})

		env, _ := runItemsTagsTestCmd(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "add", "--tag", "x", "ITEMAAA2")
		if !env.OK || env.Result == nil || env.Result.Summary.Applied != 1 {
			t.Fatalf("env = %+v, want one applied item", env)
		}
		if got := patchBodyTag(srv.patchBodies["ITEMAAA2"], "x"); len(got) != 1 || got["tag"] != "x" {
			t.Errorf("manual tag = %+v, want {tag:x}", got)
		}
		if got := env.Plan.Operations[0].Changes[0].TagType; got != 0 {
			t.Fatalf("planned manual tag type = %d, want omitted/zero", got)
		}
	})

	t.Run("existing manual tag is unchanged", func(t *testing.T) {
		srv := writePlaneTestNewItemServer(t, "tags", map[string]string{"ITEMAAA2": "42"}, map[string][]map[string]any{
			"ITEMAAA2": {{"tag": "x", "type": float64(0)}},
		})

		env, _ := runItemsTagsTestCmd(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "add", "--automatic", "--tag", "x", "ITEMAAA2")
		if !env.OK || env.Result == nil || env.Result.Summary.NoOp != 1 || env.Result.Items[0].Status != "no_op" {
			t.Fatalf("env = %+v, want no_op", env)
		}
		reason, _ := env.Result.Items[0].Reason.(map[string]any)
		types, _ := reason["tag_types"].(map[string]any)
		if got, _ := types["x"].(float64); got != 0 {
			t.Fatalf("existing manual tag type metadata = %v, want 0", reason)
		}
		if srv.patchCounts["ITEMAAA2"] != 0 {
			t.Fatalf("PATCH count = %d, want 0", srv.patchCounts["ITEMAAA2"])
		}
	})

	t.Run("existing automatic tag reports ownership type", func(t *testing.T) {
		srv := writePlaneTestNewItemServer(t, "tags", map[string]string{"ITEMAAA2": "42"}, map[string][]map[string]any{
			"ITEMAAA2": {{"tag": "x", "type": float64(1)}},
		})

		env, _ := runItemsTagsTestCmd(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "add", "--automatic", "--tag", "x", "ITEMAAA2")
		if !env.OK || env.Result == nil || env.Result.Summary.NoOp != 1 {
			t.Fatalf("env = %+v, want no_op", env)
		}
		reason, _ := env.Result.Items[0].Reason.(map[string]any)
		types, _ := reason["tag_types"].(map[string]any)
		if got, _ := types["x"].(float64); got != 1 {
			t.Fatalf("existing automatic tag type metadata = %v, want 1", reason)
		}
		if srv.patchCounts["ITEMAAA2"] != 0 {
			t.Fatalf("PATCH count = %d, want 0", srv.patchCounts["ITEMAAA2"])
		}
	})
}

func TestItemsTagsNoOpWhenStateAlreadyHolds(t *testing.T) {
	for _, tt := range []struct {
		name     string
		existing []map[string]any
		args     []string
	}{
		{name: "add already present", existing: []map[string]any{{"tag": "fresh", "type": float64(0)}}, args: []string{"add", "--tag", "fresh", "ITEMAAA2"}},
		{name: "remove absent", existing: []map[string]any{{"tag": "existing", "type": float64(0)}}, args: []string{"remove", "--tag", "missing", "ITEMAAA2"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := writePlaneTestNewItemServer(t, "tags", map[string]string{"ITEMAAA2": "42"}, map[string][]map[string]any{
				"ITEMAAA2": tt.existing,
			})

			env, _ := runItemsTagsTestCmd(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, tt.args...)
			if !env.OK || env.Result == nil || env.Result.Summary.NoOp != 1 || env.Result.Items[0].Status != "no_op" {
				t.Fatalf("env = %+v, want no_op", env)
			}
			if srv.patchCounts["ITEMAAA2"] != 0 {
				t.Fatalf("PATCH count = %d, want 0", srv.patchCounts["ITEMAAA2"])
			}
		})
	}
}

func TestItemsTagsRemovePresentApplies(t *testing.T) {
	srv := writePlaneTestNewItemServer(t, "tags", map[string]string{"ITEMAAA2": "42"}, map[string][]map[string]any{
		"ITEMAAA2": {{"tag": "keep", "type": float64(0)}, {"tag": "drop", "type": float64(0)}},
	})

	env, _ := runItemsTagsTestCmd(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "remove", "--tag", "drop", "ITEMAAA2")
	if !env.OK || env.Result == nil || env.Result.Summary.Applied != 1 || env.Result.Items[0].Status != "applied" {
		t.Fatalf("env = %+v, want applied remove", env)
	}
	if srv.patchHeaders["ITEMAAA2"] != "42" {
		t.Errorf("If-Unmodified-Since-Version = %q, want 42", srv.patchHeaders["ITEMAAA2"])
	}
	if patchBodyHasTag(srv.patchBodies["ITEMAAA2"], "drop") || !patchBodyHasTag(srv.patchBodies["ITEMAAA2"], "keep") {
		t.Errorf("PATCH body = %+v, want drop removed and keep preserved", srv.patchBodies["ITEMAAA2"])
	}
}

func TestItemsTagsRemoveAutomaticOnly(t *testing.T) {
	t.Run("preserves a manual tag", func(t *testing.T) {
		srv := writePlaneTestNewItemServer(t, "tags", map[string]string{"ITEMAAA2": "42"}, map[string][]map[string]any{
			"ITEMAAA2": {{"tag": "papio:unavailable", "type": float64(0)}},
		})

		env, _ := runItemsTagsTestCmd(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "remove", "--automatic-only", "--tag", "papio:unavailable", "ITEMAAA2")
		if !env.OK || env.Result == nil || env.Result.Summary.NoOp != 1 {
			t.Fatalf("env = %+v, want no-op for manual tag", env)
		}
		if srv.patchCounts["ITEMAAA2"] != 0 {
			t.Fatalf("PATCH count = %d, want 0", srv.patchCounts["ITEMAAA2"])
		}
	})

	t.Run("removes an automatic tag", func(t *testing.T) {
		srv := writePlaneTestNewItemServer(t, "tags", map[string]string{"ITEMAAA2": "42"}, map[string][]map[string]any{
			"ITEMAAA2": {{"tag": "papio:unavailable", "type": float64(1)}, {"tag": "keep", "type": float64(0)}},
		})

		env, _ := runItemsTagsTestCmd(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "remove", "--automatic-only", "--tag", "papio:unavailable", "ITEMAAA2")
		if !env.OK || env.Result == nil || env.Result.Summary.Applied != 1 {
			t.Fatalf("env = %+v, want applied automatic removal", env)
		}
		if got := env.Plan.Operations[0].Changes[0].TagType; got != 1 {
			t.Fatalf("planned tag type = %d, want 1", got)
		}
		if patchBodyHasTag(srv.patchBodies["ITEMAAA2"], "papio:unavailable") || !patchBodyHasTag(srv.patchBodies["ITEMAAA2"], "keep") {
			t.Fatalf("PATCH body = %+v, want automatic target removed only", srv.patchBodies["ITEMAAA2"])
		}
	})
}

func TestItemsTagsBulkAddKeysFrom(t *testing.T) {
	srv := writePlaneTestNewItemServer(t, "tags", map[string]string{"ITEMAAA2": "42", "ITEMAAA3": "43"}, map[string][]map[string]any{
		"ITEMAAA2": {{"tag": "one", "type": float64(0)}},
		"ITEMAAA3": {{"tag": "two", "type": float64(0)}},
	})
	keysPath := filepath.Join(t.TempDir(), "keys.txt")
	if err := os.WriteFile(keysPath, []byte("ITEMAAA2\nITEMAAA3\n"), 0o600); err != nil {
		t.Fatalf("write keys file: %v", err)
	}

	env, _ := runItemsTagsTestCmd(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "add", "--tag", "bulk", "--keys-from", keysPath)
	if !env.OK || env.Result == nil || env.Result.Summary.Applied != 2 || len(env.Result.Items) != 2 {
		t.Fatalf("env = %+v, want two applied items", env)
	}
	for _, key := range []string{"ITEMAAA2", "ITEMAAA3"} {
		if srv.patchCounts[key] != 1 {
			t.Fatalf("%s PATCH count = %d, want 1", key, srv.patchCounts[key])
		}
		if !patchBodyHasTag(srv.patchBodies[key], "bulk") {
			t.Errorf("%s PATCH body = %+v, want bulk tag", key, srv.patchBodies[key])
		}
	}
}

func TestItemsTagsBareReadDeprecatedAlias(t *testing.T) {
	// Tags are read out of the item payload: /items/<key>/tags exists on the Web
	// API but 404s on the Zotero local desktop API, where reads are routed.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/users/0/items/ITEMAAA2" {
			http.Error(w, "unexpected request for "+r.URL.Path, http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"key":"ITEMAAA2","version":42,"data":{"key":"ITEMAAA2","tags":[{"tag":"existing","type":0}]}}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	cmd := newItemsTagsCmd(&rootFlags{asJSON: true, dataSource: "live"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"ITEMAAA2"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("items tags legacy read: %v; stderr=%s", err, errOut.String())
	}
	if !strings.Contains(errOut.String(), `note: "items tags <key>" is deprecated; use "items tags list <key>"`) {
		t.Fatalf("stderr = %q, want deprecation note", errOut.String())
	}
	if !strings.Contains(out.String(), "existing") {
		t.Fatalf("stdout = %q, want existing tag", out.String())
	}
}

func patchBodyHasTag(body map[string]any, tagName string) bool {
	rawTags, _ := body["tags"].([]any)
	for _, raw := range rawTags {
		tagObj, _ := raw.(map[string]any)
		if currentTag, ok := tagObj["tag"].(string); ok && currentTag == tagName {
			return true
		}
	}
	return false
}

func patchBodyTag(body map[string]any, tagName string) map[string]any {
	rawTags, _ := body["tags"].([]any)
	for _, raw := range rawTags {
		tagObj, _ := raw.(map[string]any)
		if tagObj["tag"] == tagName {
			return tagObj
		}
	}
	return nil
}

// Planning reads are batched: preview and apply both read N items with
// ceil(N/50) list requests, never one GET per item, and a missing key still
// exits 3.
func TestItemsTagsPlanningReadIsBatched(t *testing.T) {
	versions := map[string]string{"ITEMAAA2": "42", "ITEMAAA3": "43"}
	srv := writePlaneTestNewItemServer(t, "tags", versions, map[string][]map[string]any{
		"ITEMAAA2": {},
		"ITEMAAA3": {{"tag": "fresh", "type": float64(0)}},
	})

	for _, flags := range []*rootFlags{
		{asJSON: true, maxChanges: -1},
		{asJSON: true, dryRun: true, maxChanges: -1},
		{asJSON: true, yes: true, maxChanges: -1},
	} {
		srv.listRequests = nil
		env, _ := runItemsTagsTestCmd(t, srv, flags, "add", "--tag", "fresh", "ITEMAAA2", "ITEMAAA3")
		if len(srv.listRequests) != 1 || srv.listRequests[0] != "ITEMAAA2,ITEMAAA3" {
			t.Fatalf("list requests = %v, want one request naming both keys", srv.listRequests)
		}
		if env.Plan.Summary.Planned != 1 || env.Plan.Summary.NoOp != 1 {
			t.Fatalf("plan summary = %+v, want one planned and one no-op", env.Plan.Summary)
		}
		for _, op := range env.Plan.Operations {
			if op.ExpectedVersion != 42 && op.ExpectedVersion != 43 {
				t.Errorf("op %s expected_version = %d, want its own item version", op.Key, op.ExpectedVersion)
			}
		}
	}
	if srv.patchCounts["ITEMAAA2"] != 1 || srv.patchCounts["ITEMAAA3"] != 0 || srv.patchHeaders["ITEMAAA2"] != "42" {
		t.Fatalf("patches = %v header = %q, want one version-guarded PATCH for ITEMAAA2 only", srv.patchCounts, srv.patchHeaders["ITEMAAA2"])
	}

	_, _, err := writePlaneTestRunMutationCmd(t, newItemsTagsAddCmd, &rootFlags{asJSON: true, maxChanges: -1}, "--tag", "fresh", "ITEMAAA2", "MISSING2")
	if ExitCode(err) != 3 {
		t.Fatalf("ExitCode(batched read with a missing key) = %d, want 3; err = %v", ExitCode(err), err)
	}
}

// A removal journals the type of each tag it drops, so undo re-adds an
// automatic tag as automatic instead of silently demoting it to manual.
func TestTagMutationChangesRemoveRecordsRemovedTagTypes(t *testing.T) {
	current := []map[string]any{
		{"tag": "Humans", "type": float64(1)},
		{"tag": "both"},
		{"tag": "both", "type": float64(1)},
		{"tag": "other"},
	}
	got := tagMutationChanges(current, []string{"Humans", "both"}, false, false)
	if len(got) != 3 {
		t.Fatalf("changes = %+v, want one per removed (name, type) pair", got)
	}
	want := []struct {
		name string
		typ  int
	}{{"Humans", 1}, {"both", 0}, {"both", 1}}
	for i, w := range want {
		if got[i].Remove != w.name || got[i].TagType != w.typ {
			t.Errorf("change %d = %+v, want remove %q type %d", i, got[i], w.name, w.typ)
		}
	}
	auto := tagMutationChanges(current, []string{"both"}, false, true)
	if len(auto) != 1 || auto[0].TagType != 1 {
		t.Errorf("automatic-only changes = %+v, want one type-1 removal", auto)
	}
}
