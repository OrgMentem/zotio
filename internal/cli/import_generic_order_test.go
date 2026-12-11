// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// importFakeZotero models Zotero's multi-object write: it handles objects in
// request order, refuses a child whose parent does not exist yet, creates a
// keyed object only at version 0 and for a new key, updates one only at its
// current version, and rejects objects by title or name.
type importFakeZotero struct {
	mu       sync.Mutex
	bodies   [][]map[string]any
	existing map[string]int // key -> current version
	reject   map[string]string
	next     int
}

func newImportFakeZotero(t *testing.T, existing ...string) *importFakeZotero {
	t.Helper()
	f := &importFakeZotero{existing: map[string]int{}, reject: map[string]string{}}
	for _, key := range existing {
		f.existing[key] = 1
	}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	return f
}

func (f *importFakeZotero) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var objects []map[string]any
	if err := json.NewDecoder(r.Body).Decode(&objects); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.bodies = append(f.bodies, objects)
	success := map[string]string{}
	failed := map[string]any{}
	for i, obj := range objects {
		index := strconv.Itoa(i)
		label, _ := obj["title"].(string)
		if name, ok := obj["name"].(string); ok {
			label = name
		}
		if message, ok := f.reject[label]; ok {
			failed[index] = map[string]any{"code": 400, "message": message}
			continue
		}
		parent, _ := obj["parentItem"].(string)
		if p, ok := obj["parentCollection"].(string); ok {
			parent = p
		}
		if _, ok := f.existing[parent]; parent != "" && !ok {
			failed[index] = map[string]any{"code": 409, "message": "Parent " + parent + " doesn't exist"}
			continue
		}
		key, _ := obj["key"].(string)
		current, exists := f.existing[key]
		version, _ := obj["version"].(float64)
		switch {
		case key == "":
			f.next++
			key = fmt.Sprintf("NEWK%04d", f.next)
		case version == 0 && exists:
			failed[index] = map[string]any{"key": key, "code": 412, "message": "Object already exists"}
			continue
		case version != 0 && !exists:
			failed[index] = map[string]any{"key": key, "code": 404, "message": fmt.Sprintf("Object %s doesn't exist (expected version %v; use 0 instead)", key, version)}
			continue
		case version != 0 && int(version) != current:
			failed[index] = map[string]any{"key": key, "code": 412, "message": "Object has been modified"}
			continue
		}
		f.existing[key] = int(version) + 1
		success[index] = key
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"success": success, "unchanged": map[string]any{}, "failed": failed})
}

// keys lists the client key (or title/name) of every object in each request.
func (f *importFakeZotero) requests() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.bodies))
	for i, body := range f.bodies {
		for _, obj := range body {
			label, _ := obj["key"].(string)
			if label == "" {
				label, _ = obj["title"].(string)
			}
			if label == "" {
				label, _ = obj["name"].(string)
			}
			out[i] = append(out[i], label)
		}
	}
	return out
}

type importGenericResult struct {
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Failures  []struct {
		Record int    `json:"record"`
		Line   int    `json:"line"`
		Reason string `json:"reason"`
	} `json:"failures"`
}

func runImportGenericResult(t *testing.T, resource, input string) (importGenericResult, string, string, error) {
	t.Helper()
	filePath := writeImportGenericFixture(t, input)
	_, raw, stderr, err := runImportGeneric(t, &rootFlags{asJSON: true, yes: true, maxChanges: -1}, resource, "--input", filePath)
	var result importGenericResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	return result, raw, stderr, err
}

// A child listed before its parent is sent after it, in a later request, for
// collections and items; records without a key go last.
func TestGenericImportSendsParentsBeforeChildren(t *testing.T) {
	for _, tc := range []struct {
		resource, input string
		want            [][]string
	}{
		{
			resource: "collections",
			input: `{"key":"CHLD2345","name":"Child","parentCollection":"PRNT2345"}
{"key":"GRND2345","name":"Grandchild","parentCollection":"CHLD2345"}
{"key":"PRNT2345","name":"Parent","parentCollection":false}
{"name":"Loose"}
`,
			want: [][]string{{"PRNT2345"}, {"CHLD2345"}, {"GRND2345"}, {"Loose"}},
		},
		{
			resource: "items",
			input: `{"key":"NTES2345","itemType":"note","note":"n","parentItem":"PRNT2345"}
{"itemType":"attachment","linkMode":"linked_url","url":"https://example.org","title":"Link","parentItem":"PRNT2345"}
{"key":"PRNT2345","itemType":"book","title":"Parent"}
`,
			want: [][]string{{"PRNT2345"}, {"NTES2345"}, {"Link"}},
		},
	} {
		t.Run(tc.resource, func(t *testing.T) {
			fake := newImportFakeZotero(t)
			result, raw, stderr, err := runImportGenericResult(t, tc.resource, tc.input)
			if err != nil || result.Failed != 0 || result.Succeeded != len(strings.Split(strings.TrimSpace(tc.input), "\n")) {
				t.Fatalf("err=%v result=%+v stderr=%q (%s)", err, result, stderr, raw)
			}
			if got := fake.requests(); fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("requests = %v, want %v", got, tc.want)
			}
			for _, obj := range fake.bodies[0] {
				if obj["version"] != float64(0) {
					t.Fatalf("keyed record sent with version %v, want 0", obj["version"])
				}
			}
		})
	}
}

// The preview lists the operations in send order and names each request.
func TestGenericImportPreviewShowsSendOrder(t *testing.T) {
	_, requests := recordingImportServer(t)
	filePath := writeImportGenericFixture(t, `{"key":"CHLD2345","name":"Child","parentCollection":"PRNT2345"}
{"name":"Loose"}
{"key":"PRNT2345","name":"Parent"}
`)
	_, raw, _, err := runImportGeneric(t, &rootFlags{asJSON: true, maxChanges: -1}, "collections", "--input", filePath)
	if err != nil || *requests != 0 {
		t.Fatalf("preview: err=%v requests=%d (%s)", err, *requests, raw)
	}
	var env struct {
		Plan struct {
			Operations []struct {
				ID     string         `json:"id"`
				Detail map[string]any `json:"detail"`
			} `json:"operations"`
		} `json:"plan"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	var got []string
	for _, op := range env.Plan.Operations {
		got = append(got, fmt.Sprintf("%s@%v", op.ID, op.Detail["request"]))
	}
	want := []string{"import.collections:003@1", "import.collections:001@2", "import.collections:002@3"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("operations = %v, want %v", got, want)
	}
}

// A parent cycle fails its members, and the record below it, without sending
// them; every other record is still imported.
func TestGenericImportCycleFailsOnlyItsMembers(t *testing.T) {
	fake := newImportFakeZotero(t)
	result, raw, _, err := runImportGenericResult(t, "collections", `{"key":"AAAA2345","name":"A","parentCollection":"BBBB2345"}
{"key":"BBBB2345","name":"B","parentCollection":"AAAA2345"}
{"key":"CCCC2345","name":"C","parentCollection":"AAAA2345"}
{"key":"DDDD2345","name":"D"}
{"name":"E"}
{"key":"FFFF2345","name":"F","parentCollection":"FFFF2345"}
`)
	if err == nil || result.Succeeded != 2 || result.Failed != 4 || len(result.Failures) != 4 {
		t.Fatalf("err=%v result=%+v (%s)", err, result, raw)
	}
	for i, want := range []struct {
		line   int
		reason string
	}{
		{1, "parentCollection cycle: record 1 (line 1) -> record 2 (line 2) -> record 1 (line 1)"},
		{2, "parentCollection cycle"},
		{3, "parent AAAA2345 is record 1 (line 1), which cannot be imported"},
		{6, "parentCollection cycle: record 6 (line 6) -> record 6 (line 6)"},
	} {
		f := result.Failures[i]
		if f.Line != want.line || !strings.Contains(f.Reason, want.reason) {
			t.Fatalf("failure %d = %+v, want line %d with %q", i, f, want.line, want.reason)
		}
	}
	if got := fake.requests(); fmt.Sprint(got) != "[[DDDD2345] [E]]" {
		t.Fatalf("requests = %v, want only D and E sent", got)
	}
}

// 120 records cost three requests of at most 50 objects.
func TestGenericImportBatchesFiftyPerRequest(t *testing.T) {
	fake := newImportFakeZotero(t)
	var input strings.Builder
	for i := range 120 {
		fmt.Fprintf(&input, "{\"itemType\":\"book\",\"title\":\"T%d\"}\n", i)
	}
	result, raw, _, err := runImportGenericResult(t, "items", input.String())
	if err != nil || result.Succeeded != 120 {
		t.Fatalf("err=%v result=%+v (%s)", err, result, raw)
	}
	var sizes []int
	for _, body := range fake.requests() {
		sizes = append(sizes, len(body))
	}
	if fmt.Sprint(sizes) != "[50 50 20]" {
		t.Fatalf("request sizes = %v, want [50 50 20]", sizes)
	}
}

// A per-object rejection names the record's input position, not its index in
// the request; the child of a rejected parent fails without being sent, and a
// parent absent from the input is named as such.
func TestGenericImportAttributesFailuresToInputPosition(t *testing.T) {
	fake := newImportFakeZotero(t)
	fake.reject["Rejected parent"] = "bad field"
	fake.reject["Bad"] = "bad itemType"
	result, raw, stderr, err := runImportGenericResult(t, "items", `{"key":"CHLD2345","itemType":"note","note":"child","parentItem":"PRNT2345"}
# comment
{"key":"PRNT2345","itemType":"book","title":"Rejected parent"}
{"itemType":"book","title":"Fine"}
{"itemType":"book","title":"Bad"}
{"itemType":"note","note":"orphan","parentItem":"MSNG2345"}
`)
	if err == nil || result.Succeeded != 1 || result.Failed != 4 || len(result.Failures) != 4 {
		t.Fatalf("err=%v result=%+v (%s)", err, result, raw)
	}
	for i, want := range []struct {
		record, line int
		reason       string
	}{
		{1, 1, "parent PRNT2345 is record 2 (line 3), which was not created"},
		{2, 3, "zotero rejected the record (code 400): bad field"},
		{4, 5, "zotero rejected the record (code 400): bad itemType"},
		{5, 6, "parent MSNG2345 is not in the input, so it must already exist in the target library"},
	} {
		f := result.Failures[i]
		if f.Record != want.record || f.Line != want.line || !strings.Contains(f.Reason, want.reason) {
			t.Fatalf("failure %d = %+v, want record %d line %d with %q", i, f, want.record, want.line, want.reason)
		}
	}
	if !strings.Contains(stderr, "record 4 (line 5): zotero rejected the record (code 400): bad itemType") {
		t.Fatalf("stderr lacks attribution: %q", stderr)
	}
	if got := fake.requests(); fmt.Sprint(got) != "[[PRNT2345] [Fine Bad ]]" {
		t.Fatalf("requests = %v, want the parent alone, then the three records without a key", got)
	}
}

// A keyed record without a version or at version 0 is a create; one with a
// non-zero version is an upsert sent as is. Keyed records never share a
// request with records without a key. A create of an existing key is a
// conflict, and an update of a key the library does not hold names import
// snapshot.
func TestGenericImportKeyedRecordsCreateOrUpsert(t *testing.T) {
	fake := newImportFakeZotero(t, "KEYB2345")
	result, raw, _, err := runImportGenericResult(t, "items", `{"itemType":"book","title":"U1"}
{"key":"KEYA2345","itemType":"book","title":"K1"}
{"key":"KEYB2345","itemType":"book","title":"K2","version":0}
{"key":"KEYC2345","itemType":"book","title":"K3","version":7}
{"itemType":"book","title":"U3","version":3}
{"key":"KEYD2345","itemType":"note","note":"child","parentItem":"KEYC2345"}
`)
	if err == nil || result.Succeeded != 3 || result.Failed != 3 {
		t.Fatalf("err=%v result=%+v (%s)", err, result, raw)
	}
	for i, want := range []struct {
		line   int
		reason string
	}{
		{3, "item key KEYB2345 already exists; Zotero did not modify it"},
		{4, "key KEYC2345 is not in this library: to copy a library or restore an archive into another library, use zotio import snapshot"},
		{6, "parent KEYC2345 is record 4 (line 4), which was not created"},
	} {
		f := result.Failures[i]
		if f.Line != want.line || !strings.Contains(f.Reason, want.reason) {
			t.Fatalf("failure %d = %+v, want line %d with %q", i, f, want.line, want.reason)
		}
	}
	if got := fake.requests(); fmt.Sprint(got) != "[[KEYA2345 KEYB2345 KEYC2345] [U1 U3]]" {
		t.Fatalf("requests = %v", got)
	}
	var versions []any
	for _, body := range fake.bodies {
		for _, obj := range body {
			versions = append(versions, obj["version"])
		}
	}
	if fmt.Sprint(versions) != "[0 0 7 <nil> 3]" {
		t.Fatalf("sent versions = %v, want creates at 0 and other versions as given", versions)
	}
}

// Records exported as API envelopes are unwrapped to their data, so their
// parent fields order them: a child listed first is still sent after its
// parent, and the envelope fields never reach Zotero.
func TestGenericImportExportedEnvelopesImportInParentOrder(t *testing.T) {
	fake := newImportFakeZotero(t)
	envelope := func(key, name, parent string) string {
		return fmt.Sprintf(`{"key":%q,"version":0,"library":{"type":"user","id":1},"links":{"self":{"href":"x"}},"meta":{"numItems":0},"data":{"key":%q,"version":0,"name":%q,"parentCollection":%s}}`,
			key, key, name, parent)
	}
	input := envelope("CHLD2345", "Child", `"PRNT2345"`) + "\n" + envelope("PRNT2345", "Parent", "false") + "\n"
	result, raw, _, err := runImportGenericResult(t, "collections", input)
	if err != nil || result.Succeeded != 2 || result.Failed != 0 {
		t.Fatalf("err=%v result=%+v (%s)", err, result, raw)
	}
	if got := fake.requests(); fmt.Sprint(got) != "[[PRNT2345] [CHLD2345]]" {
		t.Fatalf("requests = %v, want the parent first", got)
	}
	for _, body := range fake.bodies {
		for _, field := range []string{"data", "links", "library", "meta"} {
			if _, ok := body[0][field]; ok {
				t.Fatalf("sent the envelope field %q: %v", field, body[0])
			}
		}
	}
}

// Re-importing an export into the same library updates each object at its
// current version, as an upsert, whether the record is an envelope or data.
func TestGenericImportReimportUpdatesAtCurrentVersion(t *testing.T) {
	fake := newImportFakeZotero(t)
	fake.existing["KEYE2345"] = 1234
	fake.existing["KEYF2345"] = 55
	result, raw, _, err := runImportGenericResult(t, "items", `{"key":"KEYE2345","version":1234,"library":{"type":"user","id":1},"data":{"key":"KEYE2345","version":1234,"itemType":"book","title":"Updated"}}
{"key":"KEYF2345","version":55,"itemType":"book","title":"Also updated"}
`)
	if err != nil || result.Succeeded != 2 || result.Failed != 0 {
		t.Fatalf("err=%v result=%+v (%s)", err, result, raw)
	}
	if fake.existing["KEYE2345"] != 1235 || fake.existing["KEYF2345"] != 56 {
		t.Fatalf("versions after import = %v, want both objects updated", fake.existing)
	}
	if got := fake.bodies[0][0]["version"]; got != float64(1234) {
		t.Fatalf("sent version %v, want the exported 1234", got)
	}
}
