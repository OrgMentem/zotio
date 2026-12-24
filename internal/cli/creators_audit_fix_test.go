// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"zotio/internal/mutation"
	"zotio/internal/store"
)

type creatorAuditFixPatch struct {
	Body   map[string]any
	Header string
}

type creatorAuditFixServer struct {
	server   *httptest.Server
	requests int
	patches  map[string]creatorAuditFixPatch
	// writePlane holds the write-plane copy of each item, keyed by item key.
	// applyCreatorRenameUpdate re-reads from here to resolve the
	// If-Unmodified-Since-Version precondition before PATCHing.
	writePlane map[string]json.RawMessage
}

// newCreatorAuditFixServer serves both halves of a write: the write-plane GET
// re-read applyCreatorRenameUpdate performs to resolve the precondition, and
// the PATCH it then sends. writePlaneItems seeds the write-plane copies; tests
// that want write-plane state to differ from the local mirror (e.g. a no_op
// because the write plane no longer carries the alias) pass items that differ
// from what was seeded into the local store.
func newCreatorAuditFixServer(t *testing.T, writePlaneItems []json.RawMessage) *creatorAuditFixServer {
	t.Helper()
	ts := &creatorAuditFixServer{patches: map[string]creatorAuditFixPatch{}, writePlane: map[string]json.RawMessage{}}
	for _, raw := range writePlaneItems {
		var item struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			t.Fatalf("decode write-plane fixture: %v", err)
		}
		ts.writePlane[item.Key] = raw
	}
	ts.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.requests++
		if !strings.HasPrefix(r.URL.Path, "/users/0/items/") {
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/users/0/items/")
		switch r.Method {
		case http.MethodGet:
			raw, ok := ts.writePlane[key]
			if !ok {
				http.Error(w, "unknown item", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(raw)
		case http.MethodPatch:
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			ts.patches[key] = creatorAuditFixPatch{Body: body, Header: r.Header.Get("If-Unmodified-Since-Version")}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(ts.server.Close)
	return ts
}

func seedCreatorAuditFixStore(t *testing.T, items []json.RawMessage) {
	t.Helper()
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	cliTestSeedItemsStore(t, items)
}

func creatorAuditFixFixtureItems() []json.RawMessage {
	return []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":1,"data":{"key":"K1","version":1,"itemType":"journalArticle","title":"Canonical","creators":[{"creatorType":"author","firstName":"John","lastName":"Smith"}]}}`),
		json.RawMessage(`{"key":"K2","version":2,"data":{"key":"K2","version":2,"itemType":"journalArticle","title":"Exact case drift","creators":[{"creatorType":"author","firstName":"John","lastName":"Smith"},{"creatorType":"author","firstName":"Alice","lastName":"Jones"},{"creatorType":"editor","firstName":"john","lastName":"smith"}]}}`),
		json.RawMessage(`{"key":"K3","version":3,"data":{"key":"K3","version":3,"itemType":"journalArticle","title":"Initial variant","creators":[{"creatorType":"author","firstName":"J.","lastName":"Smith"},{"creatorType":"author","firstName":"Carol","lastName":"Ng"}]}}`),
		json.RawMessage(`{"key":"K4","version":4,"data":{"key":"K4","version":4,"itemType":"journalArticle","title":"Bare surname","creators":[{"creatorType":"author","lastName":"Smith"}]}}`),
	}
}

func runCreatorAuditFixCmd(t *testing.T, flags *rootFlags, baseURL string, args ...string) (mutation.Envelope, string, error) {
	t.Helper()
	t.Setenv("ZOTERO_BASE_URL", baseURL+"/users/0")
	cmd := newCreatorsAuditCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(append([]string{"fix"}, args...))
	err := cmd.Execute()
	var env mutation.Envelope
	if out.Len() > 0 {
		if decodeErr := json.Unmarshal(out.Bytes(), &env); decodeErr != nil {
			t.Fatalf("decode envelope %q: %v", out.String(), decodeErr)
		}
	}
	return env, out.String(), err
}

func TestCreatorsAuditFixPreviewDefaultsToTier1OnlyWithoutWrites(t *testing.T) {
	seedCreatorAuditFixStore(t, creatorAuditFixFixtureItems())
	srv := newCreatorAuditFixServer(t, creatorAuditFixFixtureItems())

	env, _, err := runCreatorAuditFixCmd(t, &rootFlags{asJSON: true, allowDestructive: true, maxChanges: -1}, srv.server.URL)
	if err != nil {
		t.Fatalf("creators audit fix preview: %v", err)
	}
	if srv.requests != 0 {
		t.Fatalf("preview made %d Zotero request(s), want 0", srv.requests)
	}
	if !env.OK || env.Mode != "preview" || env.PreviewReason != "default" || env.Result != nil {
		t.Fatalf("preview envelope = %+v, want ok default preview without result", env)
	}
	if env.Plan.Summary.Planned != 1 || len(env.Plan.Operations) != 1 {
		t.Fatalf("planned ops = summary %+v len %d, want exactly K2", env.Plan.Summary, len(env.Plan.Operations))
	}
	op := env.Plan.Operations[0]
	if op.Key != "K2" || op.Kind != "creator_rename" || !op.Destructive {
		t.Fatalf("op = %+v, want destructive creator_rename for K2", op)
	}
	assertCreatorChange(t, op.Changes, "john smith", "John Smith")
}

func TestCreatorsAuditFixExplicitMapPlansTier2(t *testing.T) {
	seedCreatorAuditFixStore(t, creatorAuditFixFixtureItems())
	srv := newCreatorAuditFixServer(t, creatorAuditFixFixtureItems())

	env, _, err := runCreatorAuditFixCmd(t, &rootFlags{asJSON: true, allowDestructive: true, maxChanges: -1}, srv.server.URL, "--map", "J. Smith=John Smith")
	if err != nil {
		t.Fatalf("creators audit fix mapped preview: %v", err)
	}
	if srv.requests != 0 {
		t.Fatalf("mapped preview made %d Zotero request(s), want 0", srv.requests)
	}
	if got := plannedCreatorKeys(env); !reflect.DeepEqual(got, []string{"K2", "K3"}) {
		t.Fatalf("planned keys = %v, want [K2 K3] (tier-3 K4 must stay unplanned)", got)
	}
	for _, op := range env.Plan.Operations {
		switch op.Key {
		case "K2":
			assertCreatorChange(t, op.Changes, "john smith", "John Smith")
		case "K3":
			assertCreatorChange(t, op.Changes, "J. Smith", "John Smith")
		default:
			t.Fatalf("unexpected planned op = %+v", op)
		}
	}
}

func TestCreatorsAuditFixApplyPatchesFullCreatorsAndWritesThrough(t *testing.T) {
	seedCreatorAuditFixStore(t, creatorAuditFixFixtureItems())
	srv := newCreatorAuditFixServer(t, creatorAuditFixFixtureItems())
	oldMirror := mirrorWriteThrough
	mirrorWriteThrough = applyMirrorWriteThrough
	t.Cleanup(func() { mirrorWriteThrough = oldMirror })

	env, _, err := runCreatorAuditFixCmd(t, &rootFlags{asJSON: true, yes: true, allowDestructive: true, maxChanges: -1}, srv.server.URL, "--map", "J. Smith=John Smith")
	if err != nil {
		t.Fatalf("creators audit fix apply: %v", err)
	}
	if !env.OK || env.Mode != "apply" || env.Result == nil || env.Result.Summary.Applied != 2 {
		t.Fatalf("apply envelope = %+v, want two applied writes", env)
	}
	if got := plannedCreatorKeys(env); !reflect.DeepEqual(got, []string{"K2", "K3"}) {
		t.Fatalf("planned keys = %v, want [K2 K3]", got)
	}
	if len(srv.patches) != 2 {
		t.Fatalf("patches = %#v, want K2 and K3", srv.patches)
	}

	assertCreatorPatch(t, srv.patches["K2"], "2", []map[string]string{
		{"creatorType": "author", "firstName": "John", "lastName": "Smith"},
		{"creatorType": "author", "firstName": "Alice", "lastName": "Jones"},
		{"creatorType": "editor", "firstName": "John", "lastName": "Smith"},
	})
	assertCreatorPatch(t, srv.patches["K3"], "3", []map[string]string{
		{"creatorType": "author", "firstName": "John", "lastName": "Smith"},
		{"creatorType": "author", "firstName": "Carol", "lastName": "Ng"},
	})
	assertStoredCreators(t, "K2", []map[string]string{
		{"creatorType": "author", "firstName": "John", "lastName": "Smith"},
		{"creatorType": "author", "firstName": "Alice", "lastName": "Jones"},
		{"creatorType": "editor", "firstName": "John", "lastName": "Smith"},
	})
	assertStoredCreators(t, "K3", []map[string]string{
		{"creatorType": "author", "firstName": "John", "lastName": "Smith"},
		{"creatorType": "author", "firstName": "Carol", "lastName": "Ng"},
	})
	assertStoredCreators(t, "K4", []map[string]string{
		{"creatorType": "author", "lastName": "Smith"},
	})
}

func TestCreatorsAuditFixMapAliasOutsideTier2IsUsageError(t *testing.T) {
	seedCreatorAuditFixStore(t, creatorAuditFixFixtureItems())
	srv := newCreatorAuditFixServer(t, creatorAuditFixFixtureItems())

	_, _, err := runCreatorAuditFixCmd(t, &rootFlags{asJSON: true, allowDestructive: true, maxChanges: -1}, srv.server.URL, "--map", "Smith=John Smith")
	if err == nil {
		t.Fatal("creators audit fix accepted --map alias outside tier-2 group, want usage error")
	}
	if code := ExitCode(err); code != 2 {
		t.Fatalf("ExitCode(err) = %d (%v), want usage exit 2", code, err)
	}
	if !strings.Contains(err.Error(), `--map alias "Smith" was not found in any tier-2`) {
		t.Fatalf("err = %v, want tier-2 alias usage error", err)
	}
	if srv.requests != 0 {
		t.Fatalf("usage error made %d Zotero request(s), want 0", srv.requests)
	}
}

func TestCreatorsAuditFixMaxChangesCountsItemWrites(t *testing.T) {
	seedCreatorAuditFixStore(t, creatorAuditFixFixtureItems())
	srv := newCreatorAuditFixServer(t, creatorAuditFixFixtureItems())

	refused, refusedJSON, err := runCreatorAuditFixCmd(t, &rootFlags{asJSON: true, yes: true, allowDestructive: true, maxChanges: 1}, srv.server.URL, "--map", "J. Smith=John Smith")
	if err == nil {
		t.Fatal("creators audit fix apply succeeded, want max_changes_exceeded error")
	}
	if refused.OK || refused.Error == nil || refused.Error.Code != "max_changes_exceeded" {
		t.Fatalf("refused envelope = %+v, want max_changes_exceeded", refused)
	}
	if got := plannedCreatorKeys(refused); !reflect.DeepEqual(got, []string{"K2", "K3"}) || refused.Plan.Summary.Planned != 2 {
		t.Fatalf("refused plan keys=%v summary=%+v, want two planned item writes", got, refused.Plan.Summary)
	}
	if !bytes.Contains([]byte(refusedJSON), []byte(`"planned": 2`)) {
		t.Fatalf("refused JSON %q does not include planned item-write count 2", refusedJSON)
	}
	if srv.requests != 0 {
		t.Fatalf("refused apply made %d PATCH request(s), want 0", srv.requests)
	}

	seedCreatorAuditFixStore(t, creatorAuditFixFixtureItems())
	allowed, _, err := runCreatorAuditFixCmd(t, &rootFlags{asJSON: true, yes: true, allowDestructive: true, maxChanges: 2}, srv.server.URL, "--map", "J. Smith=John Smith")
	if err != nil {
		t.Fatalf("creators audit fix apply at cap: %v", err)
	}
	if !allowed.OK || allowed.Result == nil || allowed.Plan.Summary.Planned != 2 || allowed.Result.Summary.Applied != 2 {
		t.Fatalf("allowed envelope = %+v, want two planned/applied item writes", allowed)
	}
	if len(srv.patches) != 2 {
		t.Fatalf("PATCH requests after allowed apply = %d, want 2", len(srv.patches))
	}
}

func assertCreatorChange(t *testing.T, changes []mutation.Change, remove, add string) {
	t.Helper()
	if len(changes) != 1 || changes[0].Field != "creators" || changes[0].Remove != remove || changes[0].Add != add {
		t.Fatalf("changes = %+v, want creators rename %q -> %q", changes, remove, add)
	}
}

func plannedCreatorKeys(env mutation.Envelope) []string {
	keys := make([]string, 0, len(env.Plan.Operations))
	for _, op := range env.Plan.Operations {
		keys = append(keys, op.Key)
	}
	return keys
}

func assertCreatorPatch(t *testing.T, patch creatorAuditFixPatch, version string, want []map[string]string) {
	t.Helper()
	if patch.Body == nil {
		t.Fatalf("missing PATCH body for version %s", version)
	}
	if patch.Header != version {
		t.Fatalf("If-Unmodified-Since-Version = %q, want %q", patch.Header, version)
	}
	assertCreatorArray(t, patch.Body["creators"], want)
	if len(patch.Body) != 1 {
		t.Fatalf("PATCH body keys = %#v, want only full creators array", patch.Body)
	}
}

func assertStoredCreators(t *testing.T, key string, want []map[string]string) {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	rows, err := (localQueryStore{db}).QueryRaw("SELECT data FROM resources WHERE resource_type='items' AND id=?", key)
	if err != nil || len(rows) != 1 {
		t.Fatalf("read %s: rows=%v err=%v", key, rows, err)
	}
	var item map[string]any
	if err := json.Unmarshal([]byte(sqlStringValue(rows[0]["data"])), &item); err != nil {
		t.Fatalf("decode stored item %s: %v", key, err)
	}
	data, ok := item["data"].(map[string]any)
	if !ok {
		t.Fatalf("stored item %s data = %#v", key, item["data"])
	}
	assertCreatorArray(t, data["creators"], want)
}

func assertCreatorArray(t *testing.T, raw any, want []map[string]string) {
	t.Helper()
	creators, ok := raw.([]any)
	if !ok {
		t.Fatalf("creators = %#v, want array", raw)
	}
	if len(creators) != len(want) {
		t.Fatalf("creators len = %d (%#v), want %d", len(creators), creators, len(want))
	}
	for i, rawCreator := range creators {
		creator, ok := rawCreator.(map[string]any)
		if !ok {
			t.Fatalf("creator[%d] = %#v, want object", i, rawCreator)
		}
		for field, wantValue := range want[i] {
			if got := fmt.Sprint(creator[field]); got != wantValue {
				t.Fatalf("creator[%d].%s = %q, want %q in %#v", i, field, got, wantValue, creators)
			}
		}
		for _, absent := range []string{"firstName", "lastName", "name"} {
			if _, expected := want[i][absent]; !expected {
				if got, exists := creator[absent]; exists && got != "" {
					t.Fatalf("creator[%d].%s = %q, want absent in %#v", i, absent, got, creators)
				}
			}
		}
	}
}

func TestCreatorsAuditFixMissingStoreIsPreconditionError(t *testing.T) {
	savedGroup := activeGroupIDLocked()
	setActiveGroupID("")
	t.Cleanup(func() { setActiveGroupID(savedGroup) })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	_, out, err := runCreatorAuditFixCmd(t, &rootFlags{}, "http://127.0.0.1:1")
	assertMissingStoreIsPrecondition(t, err, out)
}

// A preview of a destructive op without --allow-destructive is refused the
// same way apply is: ok:false, destructive_opt_in_required, non-zero exit.
func TestCreatorsAuditFixPreviewRequiresAllowDestructive(t *testing.T) {
	seedCreatorAuditFixStore(t, creatorAuditFixFixtureItems())
	srv := newCreatorAuditFixServer(t, creatorAuditFixFixtureItems())

	env, _, err := runCreatorAuditFixCmd(t, &rootFlags{asJSON: true, maxChanges: -1}, srv.server.URL)
	if err == nil {
		t.Fatal("preview without --allow-destructive succeeded, want refusal")
	}
	if env.OK || env.Error == nil || env.Error.Code != "destructive_opt_in_required" {
		t.Fatalf("envelope = %+v, want ok:false destructive_opt_in_required", env)
	}
}

func creatorAuditFixApplyFlags() *rootFlags {
	return &rootFlags{asJSON: true, yes: true, allowDestructive: true, maxChanges: -1}
}

func TestCreatorsAuditFixFoldsMultipleAliasesOnSingleItem(t *testing.T) {
	items := append(creatorAuditFixFixtureItems(),
		json.RawMessage(`{"key":"M1","version":5,"data":{"key":"M1","version":5,"itemType":"journalArticle","title":"Two aliases","creators":[{"creatorType":"author","firstName":"john","lastName":"smith"},{"creatorType":"author","firstName":"Carol","lastName":"Ng"},{"creatorType":"editor","firstName":"J.","lastName":"Smith"}]}}`))
	seedCreatorAuditFixStore(t, items)
	srv := newCreatorAuditFixServer(t, items)

	env, _, err := runCreatorAuditFixCmd(t, creatorAuditFixApplyFlags(), srv.server.URL, "--map", "J. Smith=John Smith")
	if err != nil {
		t.Fatalf("creators audit fix apply: %v", err)
	}
	var m1 *mutation.Op
	for i := range env.Plan.Operations {
		if env.Plan.Operations[i].Key == "M1" {
			m1 = &env.Plan.Operations[i]
		}
	}
	if m1 == nil {
		t.Fatalf("planned keys = %v, want M1 included", plannedCreatorKeys(env))
	}
	if len(m1.Changes) != 2 {
		t.Fatalf("M1 changes = %+v, want both alias renames folded into one operation", m1.Changes)
	}
	assertCreatorPatch(t, srv.patches["M1"], "5", []map[string]string{
		{"creatorType": "author", "firstName": "John", "lastName": "Smith"},
		{"creatorType": "author", "firstName": "Carol", "lastName": "Ng"},
		{"creatorType": "editor", "firstName": "John", "lastName": "Smith"},
	})
}

func TestCreatorsAuditFixSingleNameCreatorKeepsSingleFieldShape(t *testing.T) {
	items := append(creatorAuditFixFixtureItems(),
		json.RawMessage(`{"key":"S1","version":6,"data":{"key":"S1","version":6,"itemType":"journalArticle","title":"Single field","creators":[{"creatorType":"author","name":"john smith"}]}}`))
	seedCreatorAuditFixStore(t, items)
	srv := newCreatorAuditFixServer(t, items)

	if _, _, err := runCreatorAuditFixCmd(t, creatorAuditFixApplyFlags(), srv.server.URL); err != nil {
		t.Fatalf("creators audit fix apply: %v", err)
	}
	assertCreatorPatch(t, srv.patches["S1"], "6", []map[string]string{
		{"creatorType": "author", "name": "John Smith"},
	})
}

func TestCreatorsAuditFixApplyNoOpWhenWritePlaneDrifted(t *testing.T) {
	seedCreatorAuditFixStore(t, creatorAuditFixFixtureItems())
	// The write plane already carries the canonical name for K2.
	srv := newCreatorAuditFixServer(t, []json.RawMessage{
		json.RawMessage(`{"key":"K2","version":2,"data":{"key":"K2","version":2,"itemType":"journalArticle","creators":[{"creatorType":"author","firstName":"John","lastName":"Smith"}]}}`),
	})

	env, _, err := runCreatorAuditFixCmd(t, creatorAuditFixApplyFlags(), srv.server.URL)
	if err != nil {
		t.Fatalf("creators audit fix apply: %v", err)
	}
	if env.Result == nil || env.Result.Summary.NoOp != 1 || env.Result.Summary.Applied != 0 {
		t.Fatalf("result = %+v, want one structured no_op and nothing applied", env.Result)
	}
	if len(srv.patches) != 0 {
		t.Fatalf("patches = %#v, want none for a drifted write plane", srv.patches)
	}
}

func TestCreatorsAuditFixRefusesWriteWithoutWritePlaneVersion(t *testing.T) {
	seedCreatorAuditFixStore(t, creatorAuditFixFixtureItems())
	srv := newCreatorAuditFixServer(t, []json.RawMessage{
		json.RawMessage(`{"key":"K2","data":{"key":"K2","itemType":"journalArticle","creators":[{"creatorType":"author","firstName":"john","lastName":"smith"}]}}`),
	})

	env, out, err := runCreatorAuditFixCmd(t, creatorAuditFixApplyFlags(), srv.server.URL)
	if err == nil {
		t.Fatal("creators audit fix applied without a write-plane version, want a refusal")
	}
	if env.Result == nil || env.Result.Summary.Failed != 1 || env.Result.Summary.Applied != 0 {
		t.Fatalf("result = %+v, want one failed item and nothing applied", env.Result)
	}
	if !strings.Contains(out, "refusing to write without an If-Unmodified-Since-Version precondition") {
		t.Fatalf("output = %s, want the version-precondition refusal", out)
	}
	if len(srv.patches) != 0 {
		t.Fatalf("patches = %#v, want none without a precondition", srv.patches)
	}
}

func TestCreatorsAuditFixMapParsingErrors(t *testing.T) {
	for _, tt := range []struct {
		name string
		maps []string
		want string
	}{
		{"no equals sign", []string{"invalid"}, "alias=canonical"},
		{"empty alias", []string{"=canonical"}, "non-empty alias"},
		{"empty canonical", []string{"alias="}, "non-empty alias"},
		{"identity mapping", []string{"alias=alias"}, "does not rename anything"},
		{"duplicate alias", []string{"alias=one", "alias=two"}, "duplicate --map alias"},
		{"cycle", []string{"a=b", "b=c", "c=a"}, "in a circle"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := parseCreatorAuditFixMaps(tt.maps); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("parseCreatorAuditFixMaps(%v) err = %v, want it to contain %q", tt.maps, err, tt.want)
			}
		})
	}
	got, err := parseCreatorAuditFixMaps([]string{" J.  Smith = John Smith "})
	if err != nil || got["J. Smith"] != "John Smith" {
		t.Fatalf("whitespace-collapsed map = %v, %v; want J. Smith -> John Smith", got, err)
	}
}

func TestRewriteCreatorDisplayNameKeepsKnownSplit(t *testing.T) {
	two := func(first, last string) map[string]any {
		return map[string]any{"creatorType": "author", "firstName": first, "lastName": last}
	}
	single := func(name string) map[string]any { return map[string]any{"creatorType": "author", "name": name} }
	lastOnly := func(last string) map[string]any {
		return map[string]any{"creatorType": "author", "lastName": last}
	}
	for _, tt := range []struct {
		creator map[string]any
		to      string
		want    map[string]any
	}{
		{two("L.", "van Beethoven"), "Ludwig van Beethoven", two("Ludwig", "van Beethoven")},
		{two("Gabriel", "Garcia Marquez"), "Gabriel García Márquez", two("Gabriel", "García Márquez")},
		{two("Gabriel", "García Márquez"), "Gabriel García Márquez", two("Gabriel", "García Márquez")},
		{two("Gabriel García", "Márquez"), "García Márquez, Gabriel", two("Gabriel", "García Márquez")},
		{two("John", "Smith"), "John Smithson", two("John", "Smithson")},
		// Zotero refuses a lastName without a firstName, so one-part names
		// are written in the single field.
		{lastOnly("World Health Organization"), "World Health Organisation", single("World Health Organisation")},
		{lastOnly("Acme Inc."), "Acme, Inc.", single("Acme, Inc.")},
		{two("John", "Smith"), "Plato", single("Plato")},
		{lastOnly("John Smith"), "Smith, John", two("John", "Smith")},
		{lastOnly("Müller"), "Müller, Hans", two("Hans", "Müller")},
		{two("John", "Smith Jr."), "John Smith, Jr.", two("John", "Smith, Jr.")},
		{two("John", "Smith, Jr."), "John Smith Jr.", two("John", "Smith Jr.")},
		{two("García", "Márquez Gabriel"), "García Márquez, Gabriel", two("Gabriel", "García Márquez")},
		{two("John", "Smith Ph.D."), "John Smith, Ph.D.", two("John", "Smith, Ph.D.")},
		{two("John", "Smith MD"), "John Smith, MD", two("John", "Smith, MD")},
		{two("John", "Paul"), "Smith, John Paul", two("John Paul", "Smith")},
	} {
		from := creatorDisplayNameFromObject(tt.creator)
		got := copyCreatorObject(tt.creator)
		rewriteCreatorDisplayName(got, tt.to)
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("rename %q -> %q = %v, want %v", from, tt.to, got, tt.want)
		}
	}
}

func TestRenamedItemCreatorsOrdersChainsForReplay(t *testing.T) {
	creator := func(name string) any { return map[string]any{"creatorType": "author", "name": name} }
	item := map[string]any{"data": map[string]any{"creators": []any{creator("A"), creator("B"), creator("C")}}}
	_, changes, _, err := renamedItemCreators(item, map[string]string{"A": "B", "B": "C", "C": "D"})
	if err != nil {
		t.Fatal(err)
	}
	var order []any
	for _, change := range changes {
		order = append(order, change.Remove)
	}
	if want := []any{"C", "B", "A"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

func TestCreatorRenameTarget(t *testing.T) {
	two := func(first, last string) any {
		return map[string]any{"creatorType": "author", "firstName": first, "lastName": last}
	}
	lastOnly := func(last string) any { return map[string]any{"creatorType": "author", "lastName": last} }
	for _, tt := range []struct {
		name             string
		creators         []any
		alias, canonical string
		split            creatorNameSplit
		want             string
	}{
		{"other split", []any{two("G. García", "Márquez")}, "G. García Márquez", "Gabriel García Márquez", creatorNameSplit{"Gabriel", "García Márquez"}, "García Márquez, Gabriel"},
		{"one-field record on the item", []any{two("G. García", "Márquez"), lastOnly("G. García Márquez")}, "G. García Márquez", "Gabriel García Márquez", creatorNameSplit{"Gabriel", "García Márquez"}, "Gabriel García Márquez"},
		{"comma surname", []any{two("John", "Smith Jr.")}, "John Smith Jr.", "John Smith, Jr.", creatorNameSplit{"John", "Smith, Jr."}, "John Smith, Jr."},
		{"comma surname, other split", []any{two("John Smith", "Jr.")}, "John Smith Jr.", "John Smith, Jr.", creatorNameSplit{"John", "Smith, Jr."}, "John Smith Jr."},
	} {
		item := map[string]any{"data": map[string]any{"creators": tt.creators}}
		if got := creatorRenameTarget(item, tt.alias, tt.canonical, tt.split); got != tt.want {
			t.Errorf("%s: target = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// The canonical record knows where the surname starts; the alias records, each
// split differently, must get that split remotely and in the mirror alike.
func TestCreatorsAuditFixAndRenameUseCanonicalSplit(t *testing.T) {
	items := []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":1,"data":{"key":"K1","version":1,"itemType":"book","creators":[{"creatorType":"author","firstName":"Gabriel","lastName":"García Márquez"}]}}`),
		json.RawMessage(`{"key":"K2","version":2,"data":{"key":"K2","version":2,"itemType":"book","creators":[{"creatorType":"author","firstName":"Gabriel","lastName":"García Márquez"}]}}`),
		json.RawMessage(`{"key":"K3","version":3,"data":{"key":"K3","version":3,"itemType":"book","creators":[{"creatorType":"author","firstName":"gabriel","lastName":"garcía márquez"}]}}`),
		json.RawMessage(`{"key":"K4","version":4,"data":{"key":"K4","version":4,"itemType":"book","creators":[{"creatorType":"author","firstName":"G. García","lastName":"Márquez"}]}}`),
	}
	want := []map[string]string{{"creatorType": "author", "firstName": "Gabriel", "lastName": "García Márquez"}}
	seedCreatorAuditFixStore(t, items)
	srv := newCreatorAuditFixServer(t, items)
	oldMirror := mirrorWriteThrough
	mirrorWriteThrough = applyMirrorWriteThrough
	t.Cleanup(func() { mirrorWriteThrough = oldMirror })

	if _, _, err := runCreatorAuditFixCmd(t, creatorAuditFixApplyFlags(), srv.server.URL); err != nil {
		t.Fatalf("creators audit fix apply: %v", err)
	}
	assertCreatorPatch(t, srv.patches["K3"], "3", want)
	assertStoredCreators(t, "K3", want)

	if _, err := runCreatorsRenameTestCmd(t, creatorAuditFixApplyFlags(), srv.server.URL, "--from", "G. García Márquez", "--to", "Gabriel García Márquez"); err != nil {
		t.Fatalf("creators rename apply: %v", err)
	}
	assertCreatorPatch(t, srv.patches["K4"], "4", want)
	assertStoredCreators(t, "K4", want)
}

func TestCreatorsAuditFixMapOverridesAutomaticRename(t *testing.T) {
	item := func(key, first string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"key":%q,"version":1,"data":{"key":%q,"itemType":"book","creators":[{"creatorType":"author","firstName":%q,"lastName":"Smith"}]}}`, key, key, first))
	}
	seedCreatorAuditFixStore(t, []json.RawMessage{item("K1", "J."), item("K2", "J."), item("K3", "J"), item("K4", "John")})
	flags := func() *rootFlags { return &rootFlags{asJSON: true, allowDestructive: true, maxChanges: -1} }

	env, out, err := runCreatorAuditFixCmd(t, flags(), "http://127.0.0.1:1", "--map", "J Smith=John Smith")
	if err != nil {
		t.Fatalf("map the audit suggests was refused: %v; %s", err, out)
	}
	assertCreatorChange(t, env.Plan.Operations[0].Changes, "J Smith", "John Smith")

	// Mapping the exact-tier canonical takes its exact siblings along.
	env, out, err = runCreatorAuditFixCmd(t, flags(), "http://127.0.0.1:1", "--map", "J. Smith=John Smith")
	if err != nil {
		t.Fatalf("creators audit fix --map: %v; %s", err, out)
	}
	if got := plannedCreatorKeys(env); !reflect.DeepEqual(got, []string{"K1", "K2", "K3"}) {
		t.Fatalf("planned keys = %v", got)
	}
	assertCreatorChange(t, env.Plan.Operations[2].Changes, "J Smith", "John Smith")
}
