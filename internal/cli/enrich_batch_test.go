// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"zotio/internal/mutation"
)

// enrichBatchPlane is a stateful many-item write plane: list and single reads,
// version-guarded PATCH, and array POST with per-object version guards that
// merge submitted fields, as measured on api.zotero.org.
type enrichBatchPlane struct {
	mu      sync.Mutex
	items   map[string]map[string]any
	version map[string]int
	reject  map[string]bool // POST answers this key with a 412 in failed
	posts   int
	patches int
}

func (p *enrichBatchPlane) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	row := func(key string) map[string]any {
		return map[string]any{"key": key, "version": p.version[key], "data": p.items[key]}
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/items":
		rows := []any{}
		for _, key := range strings.Split(r.URL.Query().Get("itemKey"), ",") {
			if _, ok := p.items[key]; ok {
				rows = append(rows, row(key))
			}
		}
		_ = json.NewEncoder(w).Encode(rows)
	case r.Method == http.MethodPost && r.URL.Path == "/items":
		p.posts++
		var objects []map[string]any
		_ = json.NewDecoder(r.Body).Decode(&objects)
		resp := map[string]any{"successful": map[string]any{}, "unchanged": map[string]any{}, "failed": map[string]any{}}
		for i, object := range objects {
			key, _ := object["key"].(string)
			index := strconv.Itoa(i)
			version, _ := object["version"].(float64)
			if p.reject[key] || int(version) != p.version[key] {
				resp["failed"].(map[string]any)[index] = map[string]any{"key": key, "code": 412, "message": "Item has been modified since specified version"}
				continue
			}
			for k, v := range object {
				if k != "key" && k != "version" {
					p.items[key][k] = v
				}
			}
			p.version[key]++
			resp["successful"].(map[string]any)[index] = row(key)
		}
		_ = json.NewEncoder(w).Encode(resp)
	case strings.HasPrefix(r.URL.Path, "/items/"):
		key := strings.TrimPrefix(r.URL.Path, "/items/")
		if _, ok := p.items[key]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Last-Modified-Version", strconv.Itoa(p.version[key]))
			_ = json.NewEncoder(w).Encode(row(key))
		case http.MethodPatch:
			p.patches++
			if r.Header.Get("If-Unmodified-Since-Version") != strconv.Itoa(p.version[key]) {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			for k, v := range body {
				p.items[key][k] = v
			}
			p.version[key]++
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		_, _ = w.Write([]byte("{}"))
	}
}

func (p *enrichBatchPlane) snapshot() map[string]map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	raw, _ := json.Marshal(p.items)
	var out map[string]map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// newEnrichBatchFixture seeds n missing-DOI items in the mirror and on the
// plane, and a CrossRef that resolves every one of them.
func newEnrichBatchFixture(t *testing.T, n int) (*enrichBatchPlane, []string) {
	t.Helper()
	crossRef := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"items":[{"title":["Same Work"],"DOI":"10.1/same"}]}}`))
	}))
	t.Cleanup(crossRef.Close)
	withBase(t, &enrichCrossRefBase, crossRef.URL)
	plane := &enrichBatchPlane{items: map[string]map[string]any{}, version: map[string]int{}, reject: map[string]bool{}}
	queue := map[string]string{}
	keys := make([]string, 0, n)
	for i := range n {
		key := batchTestKey(i)
		keys = append(keys, key)
		queue[key] = "Same Work"
		plane.items[key] = map[string]any{"key": key, "itemType": "journalArticle", "title": "Same Work", "DOI": "", "extra": "kept"}
		plane.version[key] = 10
	}
	seedEnrichDOIQueue(t, queue)
	srv := httptest.NewServer(http.HandlerFunc(plane.serve))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL)
	t.Setenv("ZOTERO_API_KEY", "")
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	return plane, keys
}

func runEnrichBatchCLI(t *testing.T, flags *rootFlags, extra ...string) ([]byte, error) {
	t.Helper()
	cmd := newItemsEnrichCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs(append([]string{"--missing-doi", "--no-openalex", "--no-semantic-scholar", "--limit", "0"}, extra...))
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	return out.Bytes(), err
}

// 120 fills travel in three array POSTs, no per-item PATCH; a 412 on one
// object is that item's conflict and every batch-mate still applies.
func TestItemsEnrichBatchSendsFiftyPerRequestAndAttributesConflict(t *testing.T) {
	plane, keys := newEnrichBatchFixture(t, 120)
	plane.reject[keys[57]] = true
	out, err := runEnrichBatchCLI(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "--batch")
	if code := ExitCode(err); code != 1 {
		t.Fatalf("exit = %d (err %v), want 1 for a pure conflict", code, err)
	}
	if plane.posts > 3 || plane.patches != 0 {
		t.Fatalf("posts = %d, patches = %d; want at most 3 array writes and no PATCH", plane.posts, plane.patches)
	}
	var env mutation.Envelope
	if jsonErr := json.Unmarshal(out, &env); jsonErr != nil || env.Result == nil {
		t.Fatalf("decode %s: %v", out, jsonErr)
	}
	if env.Result.Summary.Applied != 119 || env.Result.Summary.Conflicts != 1 {
		t.Fatalf("summary = %+v, want 119 applied and 1 conflict", env.Result.Summary)
	}
	for _, item := range env.Result.Items {
		if item.Key == keys[57] && item.Status != "conflict" {
			t.Fatalf("%s status = %q, want conflict", item.Key, item.Status)
		}
	}
	items := plane.snapshot()
	if items[keys[57]]["DOI"] != "" || items[keys[58]]["DOI"] != "10.1/same" || items[keys[58]]["extra"] != "kept" {
		t.Fatalf("plane = %v / %v; want the conflict untouched and its batch-mate filled with Extra kept", items[keys[57]], items[keys[58]])
	}
}

// The batched run journals exactly what the per-item run journals, and its
// undo restores the items byte for byte.
func TestItemsEnrichBatchJournalAndUndoMatchUnbatched(t *testing.T) {
	run := func(batch bool) ([]mutation.JournalOp, map[string]map[string]any, map[string]map[string]any) {
		plane, _ := newEnrichBatchFixture(t, 3)
		before := plane.snapshot()
		args := []string{"--provenance", "extra"}
		if batch {
			args = append(args, "--batch")
		}
		if _, err := runEnrichBatchCLI(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, args...); err != nil {
			t.Fatalf("batch=%v apply: %v", batch, err)
		}
		if batch && (plane.posts != 1 || plane.patches != 0) {
			t.Fatalf("posts = %d, patches = %d; want one array write", plane.posts, plane.patches)
		}
		ops := journaledOps(t)
		entries, err := mutation.ListEntries(helpersTestJournalDir(t))
		if err != nil || len(entries) != 1 {
			t.Fatalf("journal entries = %d, err %v", len(entries), err)
		}
		mustUndoJournalRun(t, entries[0].RunID)
		return ops, before, plane.snapshot()
	}
	plainOps, plainBefore, plainAfter := run(false)
	batchOps, batchBefore, batchAfter := run(true)
	// The fixture seeds the mirror from a map, so the plan order (which the
	// journal follows) differs between the two runs; compare by key.
	for _, ops := range [][]mutation.JournalOp{plainOps, batchOps} {
		slices.SortFunc(ops, func(a, b mutation.JournalOp) int { return strings.Compare(a.Key, b.Key) })
	}
	if !reflect.DeepEqual(plainOps, batchOps) {
		t.Fatalf("journal ops differ:\nunbatched %+v\nbatched   %+v", plainOps, batchOps)
	}
	if len(batchOps) != 3 || len(batchOps[0].Revert) == 0 {
		t.Fatalf("journal ops = %+v, want three ops with a captured revert", batchOps)
	}
	if !reflect.DeepEqual(plainBefore, plainAfter) || !reflect.DeepEqual(batchBefore, batchAfter) {
		t.Fatalf("undo left items changed:\nunbatched %v -> %v\nbatched %v -> %v", plainBefore, plainAfter, batchBefore, batchAfter)
	}
}

// --batch changes only how the apply travels: the preview is byte-identical.
func TestItemsEnrichBatchPreviewIsIdentical(t *testing.T) {
	newEnrichBatchFixture(t, 3)
	plain, err := runEnrichBatchCLI(t, &rootFlags{asJSON: true, maxChanges: -1, noCache: true})
	if err != nil {
		t.Fatal(err)
	}
	batched, err := runEnrichBatchCLI(t, &rootFlags{asJSON: true, maxChanges: -1, noCache: true}, "--batch")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(plain, batched) {
		t.Fatalf("preview differs:\n%s\n%s", plain, batched)
	}
}

func TestItemsEnrichBatchRefusesFailFastFlags(t *testing.T) {
	newEnrichBatchFixture(t, 1)
	if _, err := runEnrichBatchCLI(t, &rootFlags{asJSON: true, maxChanges: -1, maxFailures: 1}, "--batch"); ExitCode(err) != 2 || !strings.Contains(err.Error(), "--max-failures cannot be honoured with --batch") {
		t.Fatalf("--max-failures: err = %v, want usage refusal", err)
	}
}

// A batched apply keeps a DOI the live item gained since the sync: that item
// is a no_op and takes no slot in the array POST.
func TestItemsEnrichBatchSkipsFieldsFilledSinceSync(t *testing.T) {
	plane, keys := newEnrichBatchFixture(t, 2)
	plane.items[keys[0]]["DOI"] = "10.9/mine"
	out, err := runEnrichBatchCLI(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "--batch")
	if err != nil {
		t.Fatal(err)
	}
	var env mutation.Envelope
	if jsonErr := json.Unmarshal(out, &env); jsonErr != nil || env.Result == nil {
		t.Fatalf("decode %s: %v", out, jsonErr)
	}
	if env.Result.Summary.Applied != 1 || env.Result.Summary.NoOp != 1 {
		t.Fatalf("summary = %+v, want 1 applied and 1 no_op", env.Result.Summary)
	}
	if got := plane.snapshot()[keys[0]]["DOI"]; got != "10.9/mine" || plane.version[keys[0]] != 10 {
		t.Fatalf("filled item DOI = %v version = %d, want it untouched", got, plane.version[keys[0]])
	}
}

// The mirror can still hold an item that is gone from the library. It fails
// alone; the others are written.
func TestItemsEnrichBatchMissingItemFailsAlone(t *testing.T) {
	plane, keys := newEnrichBatchFixture(t, 3)
	delete(plane.items, keys[1])
	out, err := runEnrichBatchCLI(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "--batch")
	if err == nil {
		t.Fatal("a missing item must not read as success")
	}
	var env mutation.Envelope
	if jsonErr := json.Unmarshal(out, &env); jsonErr != nil {
		t.Fatalf("decode envelope: %v (run error %v); out=%s", jsonErr, err, out)
	}
	if env.Result == nil || env.Result.Summary.Applied != 2 || env.Result.Summary.Failed != 1 {
		t.Fatalf("result = %+v, want two applied and one failed", env.Result)
	}
}

func TestItemsEnrichRefusesEmptySelectors(t *testing.T) {
	plane, _ := newEnrichBatchFixture(t, 1)
	for _, flag := range []string{"--keys", "--keys-from", "--scope", "--collection"} {
		if _, err := runEnrichBatchCLI(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, flag, " "); ExitCode(err) != 2 || !strings.Contains(err.Error(), "is empty") || plane.patches+plane.posts != 0 {
			t.Errorf("%s: err = %v, want a usage error and no write", flag, err)
		}
	}
}

// A health report also names items whose PDF is fine or must be recovered from
// storage; --repair-pdf must not attach another copy to those.
func TestRepairPDFFindingsKeepsOnlyRepairs(t *testing.T) {
	const report = `{"findings":[
		{"kind":"citekey_conflict","item_key":"AAAAAAAA"},
		{"kind":"broken_attachment_file","item_key":"BBBBBBBB","recommended_action":{"text":"re-download it from your storage"}},
		{"kind":"broken_attachment_file","item_key":"CCCCCCCC","recommended_action":{"command":"zotio items enrich --repair-pdf --keys-from -"}}]}`
	data, err := repairPDFFindings([]byte(report))
	if err != nil {
		t.Fatal(err)
	}
	keys, err := resolveKeys(t.Context(), nil, "-", bytes.NewReader(data))
	if err != nil || !slices.Equal(keys, []string{"CCCCCCCC"}) {
		t.Fatalf("keys = %v, err = %v; want only the repairable item", keys, err)
	}
	if _, err := repairPDFFindings([]byte(`{"findings":[{"kind":"citekey_conflict","item_key":"AAAAAAAA"}]}`)); ExitCode(err) != 2 {
		t.Errorf("a report without a repair: err = %v, want a usage error", err)
	}
	for _, plain := range []string{"AAAAAAAA\nBBBBBBBB\n", `["AAAAAAAA"]`, `{"findings":[]}`} {
		if data, err := repairPDFFindings([]byte(plain)); err != nil || string(data) != plain {
			t.Errorf("%q became %q, %v; want it unchanged", plain, data, err)
		}
	}
}

// --batch implies --continue-on-error also when no write could be batched.
func TestItemsEnrichBatchContinuesWithoutABatchedWrite(t *testing.T) {
	plane, keys := newEnrichBatchFixture(t, 2)
	for _, key := range keys {
		delete(plane.items, key)
	}
	out, err := runEnrichBatchCLI(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, "--batch")
	if err == nil {
		t.Fatal("missing items must not read as success")
	}
	var env mutation.Envelope
	if jsonErr := json.Unmarshal(out, &env); jsonErr != nil || env.Result == nil || env.Result.Summary.Failed != 2 {
		t.Fatalf("envelope = %s (decode %v), want both items reported as failed", out, jsonErr)
	}
}
