// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Regressions for writes the Zotero server answers with something other than
// what the request reads like.

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
)

type semanticsWrite struct{ method, path, body string }

// semanticsServer serves GET bodies by path (under /users/0) and records writes.
func semanticsServer(t *testing.T, reads map[string]string) func() []semanticsWrite {
	t.Helper()
	var mu sync.Mutex
	var writes []semanticsWrite
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/users/0")
		if r.Method != http.MethodGet {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			writes = append(writes, semanticsWrite{r.Method, path, string(body)})
			mu.Unlock()
			if r.Method == http.MethodPost {
				_, _ = w.Write([]byte(`{"success":{"0":"NEWCAB23"},"successful":{},"unchanged":{},"failed":{}}`))
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		body, ok := reads[path]
		if !ok {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Last-Modified-Version", "7")
		w.Header().Set("Total-Results", strconv.Itoa(strings.Count(body, `"key":`)))
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_API_KEY", "testkey")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	return func() []semanticsWrite {
		mu.Lock()
		defer mu.Unlock()
		return append([]semanticsWrite(nil), writes...)
	}
}

func semanticsFlags() *rootFlags { return &rootFlags{asJSON: true, yes: true, maxChanges: -1} }

func runSemanticsCmd(cmd *cobra.Command, stdin string, args ...string) (string, error) {
	var out bytes.Buffer
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func wantRefusal(t *testing.T, err error, writes []semanticsWrite, mention string) {
	t.Helper()
	if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), mention) {
		t.Errorf("err = %v, want a usage error mentioning %q", err, mention)
	}
	if len(writes) != 0 {
		t.Errorf("writes = %+v, want none", writes)
	}
}

const semanticsChild = `{"key":"CHLDAB23","version":7,"data":{"key":"CHLDAB23","itemType":"note","parentItem":"PRNTAB23","tags":[]}}`

func TestFilingAChildItemIsRefused(t *testing.T) {
	cases := []struct {
		name  string
		cmd   func(*rootFlags) *cobra.Command
		stdin string
		args  []string
	}{
		{"move", newItemsMoveCmd, "", []string{"CHLDAB23", "--to", "CLLCAB23"}},
		{"add-to-collection", newItemsAddToCollectionCmd, "", []string{"CHLDAB23", "--collection-name", "New"}},
		{"update flag", newItemsUpdateCmd, "", []string{"CHLDAB23", "--collections", `["CLLCAB23"]`}},
		{"update stdin", newItemsUpdateCmd, `{"collections":["CLLCAB23"]}`, []string{"CHLDAB23", "--stdin"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writes := semanticsServer(t, map[string]string{"/items/CHLDAB23": semanticsChild, "/collections": `[]`})
			_, err := runSemanticsCmd(tc.cmd(semanticsFlags()), tc.stdin, tc.args...)
			wantRefusal(t, err, writes(), "PRNTAB23")
		})
	}
}

func TestFilingAChildGuardsSharedApply(t *testing.T) {
	writes := semanticsServer(t, map[string]string{"/items/CHLDAB23": semanticsChild})
	c, err := semanticsFlags().newWriteClient()
	if err != nil {
		t.Fatal(err)
	}
	status, _, err := applyItemCollectionMove(c, "/items/CHLDAB23", "", "CLLCAB23")
	if status != "failed" {
		t.Errorf("status = %q, want failed", status)
	}
	wantRefusal(t, err, writes(), "PRNTAB23")
}

func TestItemsUpdateFilesAChildThatIsDetachedOnPurpose(t *testing.T) {
	writes := semanticsServer(t, map[string]string{"/items/CHLDAB23": semanticsChild})
	if _, err := runSemanticsCmd(newItemsUpdateCmd(semanticsFlags()), `{"collections":["CLLCAB23"],"parentItem":false}`, "CHLDAB23", "--stdin"); err != nil {
		t.Fatal(err)
	}
	if got := writes(); len(got) != 1 || got[0].method != http.MethodPatch {
		t.Fatalf("writes = %+v, want one PATCH", got)
	}
}

func TestCollectionsCreateStdinCannotRename(t *testing.T) {
	for name, stdin := range map[string]string{
		"current version":     `{"name":"x","key":"ABCD2345","version":5}`,
		"version without key": `[{"name":"x","version":0}]`,
		"bad key":             `{"name":"x","key":"nope"}`,
		"over one request":    "[" + strings.Repeat(`{"name":"x"},`, zoteroBatchWriteMax) + `{"name":"x"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			writes := semanticsServer(t, nil)
			_, err := runSemanticsCmd(newCollectionsCreateCmd(semanticsFlags()), stdin, "--stdin")
			wantRefusal(t, err, writes(), "")
		})
	}
	writes := semanticsServer(t, nil)
	if _, err := runSemanticsCmd(newCollectionsCreateCmd(semanticsFlags()), `{"name":"x","key":"NEWCAB23"}`, "--stdin"); err != nil {
		t.Fatal(err)
	}
	if got := writes(); len(got) != 1 || !strings.Contains(got[0].body, `"version":0`) {
		t.Fatalf("writes = %+v, want one POST with version 0", got)
	}
}

func TestCollectionsCreateRefusesDifferentReceiptKey(t *testing.T) {
	setupCreateRouteJournal(t)
	semanticsServer(t, nil) // The server reports NEWCAB23.
	out, err := runSemanticsCmd(newCollectionsCreateCmd(semanticsFlags()), `{"name":"x","key":"ABCD2345"}`, "--stdin")
	var env mutation.Envelope
	if err == nil || json.Unmarshal([]byte(out), &env) != nil {
		t.Fatalf("err = %v, output = %s; want an unknown outcome", err, out)
	}
	assertCreateRouteUnknown(t, env)
}

func TestCollectionReparentRefusesCycles(t *testing.T) {
	reads := map[string]string{
		"/collections/AAAAAA23": `{"key":"AAAAAA23","version":7,"data":{"parentCollection":false}}`,
		"/collections/BBBBBB23": `{"key":"BBBBBB23","version":7,"data":{"parentCollection":"AAAAAA23"}}`,
		"/collections/CCCCCC23": `{"key":"CCCCCC23","version":7,"data":{"parentCollection":"BBBBBB23"}}`,
	}
	for name, tc := range map[string]struct {
		cmd  func(*rootFlags) *cobra.Command
		args []string
	}{
		"move under descendant":   {newCollectionsMoveCmd, []string{"AAAAAA23", "--to", "CCCCCC23"}},
		"move under itself":       {newCollectionsMoveCmd, []string{"AAAAAA23", "--to", "AAAAAA23"}},
		"update under descendant": {newCollectionsUpdateCmd, []string{"AAAAAA23", "--parent-collection", "CCCCCC23"}},
		"update under itself":     {newCollectionsUpdateCmd, []string{"AAAAAA23", "--parent-collection", "AAAAAA23"}},
	} {
		t.Run(name, func(t *testing.T) {
			writes := semanticsServer(t, reads)
			_, err := runSemanticsCmd(tc.cmd(semanticsFlags()), "", tc.args...)
			wantRefusal(t, err, writes(), "descendants")
		})
	}
}

func TestCollectionsUpdateNullParentMeansTopLevel(t *testing.T) {
	writes := semanticsServer(t, map[string]string{"/collections/AAAAAA23": `{"key":"AAAAAA23","version":7,"data":{}}`})
	if _, err := runSemanticsCmd(newCollectionsUpdateCmd(semanticsFlags()), `{"parentCollection":null}`, "AAAAAA23", "--stdin"); err != nil {
		t.Fatal(err)
	}
	if got := writes(); len(got) != 1 || got[0].body != `{"parentCollection":false}` {
		t.Fatalf("writes = %+v, want parentCollection false", got)
	}
}

func TestNewTagNamesAreTrimmedAsTheServerDoes(t *testing.T) {
	item := `{"key":"ITEMAB23","version":7,"data":{"key":"ITEMAB23","tags":[{"tag":"old"}]}}`
	reads := map[string]string{"/items": "[" + item + "]", "/items/ITEMAB23": item}
	add := func(f *rootFlags) *cobra.Command { return newItemsTagsAddCmd(f) }
	for name, tc := range map[string]struct {
		cmd  func(*rootFlags) *cobra.Command
		args []string
		want string // tag name written; empty means refused
	}{
		"rename":       {newTagsRenameCmd, []string{"--from", "old", "--to", " bar \t"}, "bar"},
		"rename blank": {newTagsRenameCmd, []string{"--from", "old", "--to", " "}, ""},
		"add":          {add, []string{"ITEMAB23", "--tag", "foo \n"}, "foo"},
		"add blank":    {add, []string{"ITEMAB23", "--tag", " "}, ""},
		"update":       {newItemsUpdateCmd, []string{"ITEMAB23", "--tags", `[{"tag":" baz "}]`}, "baz"},
		"update blank": {newItemsUpdateCmd, []string{"ITEMAB23", "--tags", `[{"tag":" "}]`}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			writes := semanticsServer(t, reads)
			_, err := runSemanticsCmd(tc.cmd(semanticsFlags()), "", tc.args...)
			got := writes()
			if tc.want == "" {
				mention := "blank"
				if name == "add blank" {
					mention = "empty"
				}
				wantRefusal(t, err, got, mention)
				return
			}
			if err != nil || len(got) != 1 || !strings.Contains(got[0].body, `{"tag":"`+tc.want+`"}`) {
				t.Fatalf("err = %v, writes = %+v, want tag %q", err, got, tc.want)
			}
		})
	}
}

func TestItemsDeletePermanentCountsAllDescendants(t *testing.T) {
	writes := semanticsServer(t, map[string]string{
		// A regular item: numChildren sees the attachment, not its annotations.
		"/items/REGLAB23":          `{"key":"REGLAB23","version":7,"data":{"itemType":"book"},"meta":{"numChildren":1}}`,
		"/items/REGLAB23/children": `[{"key":"PDFFAB23","data":{"itemType":"attachment","contentType":"application/pdf"},"meta":{"numChildren":false}}]`,
		"/items/PDFFAB23/children": `[{"key":"ANNAAB23","data":{"itemType":"annotation"}},{"key":"ANNBAB23","data":{"itemType":"annotation"}}]`,
		// The server sends no numChildren for an EPUB.
		"/items/EPUBAB23":          `{"key":"EPUBAB23","version":7,"data":{"itemType":"attachment","contentType":"application/epub+zip"},"meta":{}}`,
		"/items/EPUBAB23/children": `[{"key":"ANNCAB23","data":{"itemType":"annotation"}}]`,
	})
	flags := &rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}
	out, err := runSemanticsCmd(newItemsDeleteCmd(flags), "", "REGLAB23", "EPUBAB23", "--permanent")
	if err != nil {
		t.Fatal(err)
	}
	var env mutation.Envelope
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, op := range env.Plan.Operations {
		for _, change := range op.Changes {
			if change.Field == "children" {
				got[op.Key] = change.Remove
			}
		}
	}
	if got["REGLAB23"] != float64(3) || got["EPUBAB23"] != float64(1) {
		t.Errorf("children = %v, want REGLAB23:3 EPUBAB23:1", got)
	}
	if len(writes()) != 0 {
		t.Errorf("preview wrote: %+v", writes())
	}
}

// An empty list files nothing, so the server keeps the parent.
func TestItemsUpdateAcceptsEmptyCollectionsOnChild(t *testing.T) {
	writes := semanticsServer(t, map[string]string{
		"/items/NTAA2345": `{"key":"NTAA2345","version":7,"data":{"itemType":"note","parentItem":"PRNT2345"}}`,
	})
	if _, err := runSemanticsCmd(newItemsUpdateCmd(semanticsFlags()), "", "NTAA2345", "--collections", "[]"); err != nil || len(writes()) != 1 {
		t.Fatalf("update = %v with writes %+v, want one PATCH", err, writes())
	}
}

func TestPrepareItemsCreateObjectTrimsTags(t *testing.T) {
	item, _, err := prepareItemsCreateObject(0, map[string]any{"itemType": "book", "tags": []any{map[string]any{"tag": " foo "}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := item["tags"].([]any)[0].(map[string]any)["tag"]; got != "foo" {
		t.Errorf("tag = %q, want foo", got)
	}
	if _, _, err := prepareItemsCreateObject(0, map[string]any{"itemType": "book", "tags": []any{map[string]any{"tag": " "}}}); ExitCode(err) != 2 {
		t.Errorf("blank tag = %v, want a usage error", err)
	}
}

func TestWritesRefuseInputsThatDoSomethingElse(t *testing.T) {
	file := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))
	flags := semanticsFlags()
	groupFlags := semanticsFlags()
	groupFlags.group = "42"
	connectorFlags := semanticsFlags()
	connectorFlags.via = "connector"
	connectorPreview := &rootFlags{asJSON: true, maxChanges: -1, via: "connector"}
	bib := writeUploadFixture(t, "refs.bib", []byte("@book{a, title={T}}"))
	importOne := &cobra.Command{RunE: func(cmd *cobra.Command, _ []string) error {
		return runSingleItemCreate(cmd, flags, singleItemCreate{operation: "import.pmid", key: "1",
			item: map[string]any{"itemType": "book", "title": "x", "collections": []string{"CTRSAB23"}}})
	}}
	for _, tc := range []struct {
		name, mention string
		cmd           *cobra.Command
		args          []string
	}{
		{"move to an unset variable", "--to must not be empty", newItemsMoveCmd(flags), []string{"ITEMAB23", "--from", "CQLLAB23", "--to", ""}},
		{"move from an unset variable", "--from must not be empty", newItemsMoveCmd(flags), []string{"ITEMAB23", "--to", "CQLLAB23", "--from", ""}},
		{"linked file on a trashed item", "in the trash", newAttachmentsAddCmd(flags), []string{"TRSHAB23", file, "--attach-mode", "linked-file"}},
		{"stored file on a trashed item", "in the trash", newAttachmentsAddCmd(flags), []string{"TRSHAB23", file}},
		{"create without a type", "itemType", newItemsCreateCmd(flags), []string{"--items", `{"items":[{"itemType":"book"}]}`}},
		{"create under a trashed item", "in the trash", newItemsCreateCmd(flags), []string{"--items", `{"itemType":"note","parentItem":"TRSHAB23","note":"x"}`}},
		{"collection under a trashed one", "in the trash", newCollectionsCreateCmd(flags), []string{"--name", "x", "--parent-collection", "CLIVAB23"}},
		{"collection moved under a trashed one", "in the trash", newCollectionsMoveCmd(flags), []string{"CQLLAB23", "--to", "CTRSAB23"}},
		{"collection under an unset variable", "--parent-collection must not be empty", newCollectionsCreateCmd(flags), []string{"--name", "x", "--parent-collection", ""}},
		{"new item to an unset variable", "--to must not be empty", newItemsNewCmd(flags), []string{"--item-type", "book", "--to", ""}},
		{"new attachment over the connector", "cannot save", newItemsNewCmd(connectorFlags), []string{"--item-type", "attachment"}},
		{"linked file in a group", "My Library only", newAttachmentsAddCmd(groupFlags), []string{"ITEMAB23", file, "--attach-mode", "linked-file"}},
		{"move into a trashed collection", "in the trash", newItemsMoveCmd(flags), []string{"ITEMAB23", "--to", "CTRSAB23"}},
		{"create in a trashed collection", "in the trash", newItemsCreateCmd(flags), []string{"--items", `{"itemType":"book","title":"x","collections":["CTRSAB23"]}`}},
		{"new item in a trashed collection", "in the trash", newItemsNewCmd(flags), []string{"--item-type", "book", "--to", "CTRSAB23"}},
		{"note moved under a trashed item", "in the trash", newItemsUpdateCmd(flags), []string{"NTEAAB23", "--stdin"}},
		{"import into a trashed collection", "in the trash", importOne, nil},
		{"file import into a trashed collection", "in the trash", newImportFileCmd(flags), []string{bib, "--to", "CTRSAB23", "--reimport"}},
		{"item replaced into a trashed collection", "in the trash", newItemsUpdateCmd(flags), []string{"ITEMAB23", "--collections", `["CQLLAB23","CTRSAB23"]`}},
		{"search refreshed into a trashed collection", "in the trash", newSearchesMaterializeCmd(flags), []string{"SRCHAB23", "--to", "CTRSAB23"}},
		{"collections over the connector", "cannot honor per-item collections", newItemsCreateCmd(connectorPreview), []string{"--items", `{"itemType":"book","title":"x","collections":["CQLLAB23"]}`}},
		{"delete a tag with an operator", "reads as OR", newTagsDeleteCmd(flags), []string{"a || b"}},
		{"rename a tag with an operator", "reads as OR", newTagsRenameCmd(flags), []string{"--from", "a || b", "--to", "c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubZoteroFileStorage(t, "", true)
			writes := semanticsServer(t, map[string]string{
				"/items/ITEMAB23":             `{"key":"ITEMAB23","version":7,"data":{"itemType":"book","collections":["CQLLAB23"]}}`,
				"/items/TRSHAB23":             `{"key":"TRSHAB23","version":7,"data":{"itemType":"book","deleted":1}}`,
				"/items/TRSHAB23/children":    `[]`,
				"/items/new":                  `{"itemType":"attachment","title":""}`,
				"/items/NTEAAB23":             `{"key":"NTEAAB23","version":7,"data":{"itemType":"note"}}`,
				"/items":                      `[{"key":"TRSHAB23","version":7,"data":{"version":7,"itemType":"book","deleted":1}}]`,
				"/searches/SRCHAB23/items":    `[{"key":"ITEMAB23","version":7,"data":{"itemType":"book","collections":[]}}]`,
				"/collections/CTRSAB23/items": `[]`,
				"/collections/CQLLAB23":       `{"key":"CQLLAB23","version":7,"data":{"key":"CQLLAB23","name":"a","parentCollection":false}}`,
				"/collections/CTRSAB23":       `{"key":"CTRSAB23","version":7,"data":{"key":"CTRSAB23","name":"t","parentCollection":false,"deleted":true}}`,
				"/collections/CLIVAB23":       `{"key":"CLIVAB23","version":7,"data":{"key":"CLIVAB23","name":"b","parentCollection":"CTRSAB23"}}`,
			})
			out, err := runSemanticsCmd(tc.cmd, `{"parentItem":"TRSHAB23"}`, tc.args...)
			if err == nil || len(writes()) != 0 || !strings.Contains(err.Error()+out, tc.mention) {
				t.Fatalf("err = %v, writes = %+v, want a refusal naming %q; out=%s", err, writes(), tc.mention, out)
			}
			if strings.HasSuffix(tc.name, "a trashed collection") && ExitCode(err) != 2 {
				t.Errorf("exit = %d (%v), want 2", ExitCode(err), err)
			}
		})
	}
}

// Zotero's connector ignores parentItem and relations and still answers 201.
func TestItemsCreateKeepsChildItemsOffTheConnector(t *testing.T) {
	for name, item := range map[string]map[string]any{
		"child note": {"itemType": "note", "parentItem": "ABCD2345", "note": "x"},
		"relations":  {"itemType": "book", "title": "T", "relations": map[string]any{"dc:relation": "http://zotero.org/users/1/items/ABCD2345"}},
		"attachment": {"itemType": "attachment", "linkMode": "linked_url", "url": "https://example.org"},
	} {
		t.Run(name, func(t *testing.T) {
			items := []map[string]any{{"itemType": "book", "title": "plain"}, item}
			if got, err := itemsCreateConnectorBatch(&rootFlags{via: "auto"}, "connector", items); got != nil || err != nil {
				t.Errorf("auto = %v, %v; want the Web route", got, err)
			}
			input, err := json.Marshal(items)
			if err != nil {
				t.Fatal(err)
			}
			for _, flags := range []*rootFlags{{via: "connector"}, {via: "auto", connectorTarget: "C5"}} {
				for _, flags.yes = range []bool{false, true} {
					isolateItemsCreateConnectorEnv(t)
					flags.asJSON, flags.maxChanges = true, -1
					fixture := newItemsCreateConnectorFixture(t, nil, 0)
					flags.configPath = testConfigFile(t, "http://127.0.0.1:23119/api/users/0")
					if _, err := runItemsCreate(t, flags, "--items", string(input)); err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "index 1") || fixture.saveItems != 0 {
						t.Errorf("via %s, target %q, yes %v = %v, %d saves; want a usage error for index 1", flags.via, flags.connectorTarget, flags.yes, err, fixture.saveItems)
					}
				}
			}
		})
	}
	if got, err := itemsCreateConnectorBatch(&rootFlags{}, "connector", []map[string]any{{"itemType": "note", "note": "x", "relations": map[string]any{}}}); len(got) != 1 || err != nil {
		t.Errorf("standalone note = %v, %v; want the connector route", got, err)
	}
}

// A scan matches an item long before the manifest is applied, so the item can
// be in the trash by then.
func TestImportAttachRefusesATrashedMatch(t *testing.T) {
	stubZoteroFileStorage(t, "", true)
	writes := semanticsServer(t, map[string]string{
		"/items/TRSHAB23":          `{"key":"TRSHAB23","version":7,"data":{"itemType":"book","deleted":1}}`,
		"/items/TRSHAB23/children": `[]`,
	})
	pdf := writeUploadFixture(t, "match.pdf", []byte(uploadFixturePDF))
	flags := semanticsFlags()
	c, err := flags.newWriteClient()
	if err != nil {
		t.Fatal(err)
	}
	cmd := newImportApplyCmd(flags)
	cmd.SetContext(t.Context())
	manifest := importManifest{SchemaVersion: 1, Entries: []importManifestEntry{{Action: "attach", MatchedKey: "TRSHAB23", Path: pdf}}}
	attach := map[string]func() (string, any, error){
		"import pdf": func() (string, any, error) {
			return applyImportPDFAttach(t.Context(), flags, pdf, scanResult{ItemKey: "TRSHAB23"})
		},
	}
	for _, mode := range []string{"stored", "linked-file"} {
		attach["import apply "+mode] = importApplyOps(cmd, flags, c, c, manifest, mode, false, "")[0].Apply
	}
	for name, apply := range attach {
		if status, _, err := apply(); status != "failed" || err == nil || !strings.Contains(err.Error(), "in the trash") {
			t.Errorf("%s = %s, %v; want a refusal of the trashed item", name, status, err)
		}
	}
	if got := writes(); len(got) != 0 {
		t.Errorf("writes = %+v, want none", got)
	}
}

// useSemanticsWebAPI makes the semantics server the Web API of user 1.
func useSemanticsWebAPI(t *testing.T) {
	t.Helper()
	server := strings.TrimSuffix(os.Getenv("ZOTERO_BASE_URL"), "/users/0")
	withBase(t, &zoteroWebAPIBase, server)
	t.Setenv("ZOTERO_BASE_URL", server+"/users/1")
}

// The Web API leaves notes out for a key without notes access, so the plan of a
// permanent delete would not mention the notes it destroys.
func TestItemsDeletePermanentNeedsNoteAccess(t *testing.T) {
	for _, notes := range []bool{true, false} {
		t.Run(fmt.Sprintf("notes=%v", notes), func(t *testing.T) {
			writes := semanticsServer(t, map[string]string{
				"/users/1/items/REGLAB23": `{"key":"REGLAB23","version":7,"data":{"itemType":"book"},"meta":{"numChildren":0}}`,
				"/keys/current":           fmt.Sprintf(`{"userID":1,"access":{"user":{"library":true,"write":true,"notes":%v}}}`, notes),
			})
			useSemanticsWebAPI(t)
			private := allowPrivateOutboundForTests.Load()
			allowPrivateOutboundForTests.Store(true)
			t.Cleanup(func() { allowPrivateOutboundForTests.Store(private) })
			for _, yes := range []bool{false, true} {
				flags := &rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true, yes: yes}
				_, err := runSemanticsCmd(newItemsDeleteCmd(flags), "", "REGLAB23", "--permanent")
				if notes && err != nil {
					t.Fatalf("yes=%v: %v", yes, err)
				}
				if !notes && (err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "cannot read notes")) {
					t.Fatalf("yes=%v: %v, want a precondition refusal", yes, err)
				}
			}
			if got := len(writes()); notes != (got == 1) || got > 1 {
				t.Fatalf("writes = %d with notes=%v", got, notes)
			}
		})
	}
}

// Tag selections cannot see such notes either, so the run says so. Emptying the
// trash would destroy them unseen.
func TestTagsAndTrashEmptyUnderAKeyWithoutNoteAccess(t *testing.T) {
	for _, notes := range []bool{true, false} {
		for name, run := range map[string]func(flags *rootFlags) (*cobra.Command, []string){
			"tags rename": func(flags *rootFlags) (*cobra.Command, []string) {
				return newTagsRenameCmd(flags), []string{"--from", "x", "--to", "y"}
			},
			"tags delete":      func(flags *rootFlags) (*cobra.Command, []string) { return newTagsDeleteCmd(flags), []string{"x"} },
			"tags delete none": func(flags *rootFlags) (*cobra.Command, []string) { return newTagsDeleteCmd(flags), []string{"none"} },
			"trash empty":      func(flags *rootFlags) (*cobra.Command, []string) { return newItemsTrashEmptyCmd(flags), nil },
		} {
			t.Run(fmt.Sprintf("%s/notes=%v", name, notes), func(t *testing.T) {
				writes := semanticsServer(t, map[string]string{
					"/users/1/items":       `[{"key":"REGLAB23","version":7,"data":{"version":7,"itemType":"book","tags":[{"tag":"x"}]}}]`,
					"/users/1/items/trash": `[{"key":"REGLAB23","version":7,"meta":{"numChildren":0},"data":{"version":7,"itemType":"book","deleted":1}}]`,
					"/keys/current":        fmt.Sprintf(`{"userID":1,"access":{"user":{"library":true,"write":true,"notes":%v}}}`, notes),
				})
				useSemanticsWebAPI(t)
				cmd, args := run(&rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true})
				out, err := runSemanticsCmd(cmd, "", args...)
				said := strings.Contains(out, "cannot read notes") || err != nil && strings.Contains(err.Error(), "cannot read notes")
				if said == notes {
					t.Errorf("out = %s, err = %v; want the notes gap named only when notes are hidden", out, err)
				}
				if refused := ExitCode(err) == 9 && err != nil; refused != (name == "trash empty" && !notes) || !refused && err != nil {
					t.Errorf("err = %v (exit %d)", err, ExitCode(err))
				}
				if got := writes(); len(got) != 0 {
					t.Errorf("writes = %+v, want none", got)
				}
			})
		}
	}
}

// Undo must not trash a created item together with a note it cannot see.
func TestJournalUndoOfACreateNeedsNoteAccess(t *testing.T) {
	for _, notes := range []bool{true, false} {
		for _, extra := range [][]string{nil, {"--yes"}, {"--yes", "--batch"}, {"--yes", "--continue-on-error"}} {
			t.Run(fmt.Sprintf("notes=%v %v", notes, extra), func(t *testing.T) {
				setMutationCLIEndpoint(t, "")
				installJournalIdentityRecorders(t)
				plane := &undoBatchPlane{t: t, items: map[string]map[string]any{
					"PRNT2345": {"version": float64(40), "itemType": "book", "deleted": float64(0)},
				}, children: map[string][]map[string]any{}}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/keys/current" {
						_, _ = fmt.Fprintf(w, `{"userID":111,"access":{"user":{"library":true,"write":true,"notes":%v}}}`, notes)
						return
					}
					plane.serve(w, r)
				}))
				defer server.Close()
				withBase(t, &zoteroWebAPIBase, server.URL)
				writeUndoBatchEntry(t, mutation.JournalEntry{RunID: "create1", Library: "user", Timestamp: time.Now(), Ops: []mutation.JournalOp{
					{ID: "c", Key: "PRNT2345", Kind: "item_create", Status: "applied", Reason: map[string]any{"via": "web", "key": "PRNT2345"}, Changes: []mutation.Change{{Field: "item", Add: "created"}}},
				}})
				args := append([]string{"--config", testConfigFile(t, server.URL+"/users/111"), "journal", "undo", "create1", "--json"}, extra...)
				out, _, err := runJournalIdentityCommand(t, args...)
				if notes && err != nil {
					t.Fatalf("undo: %v; %s", err, out)
				}
				if err != nil {
					out += err.Error()
				}
				if !notes && (err == nil || !strings.Contains(out, "cannot read notes")) {
					t.Fatalf("undo = %v, want a conflict that names the missing right; %s", err, out)
				}
				if wrote := plane.patches+len(plane.posts) > 0; wrote != (notes && extra != nil) {
					t.Fatalf("wrote = %v with notes=%v %v", wrote, notes, extra)
				}
			})
		}
	}
}

// A restored child of a trashed parent is in no list, and emptying the trash
// destroys it.
func TestItemsRestoreWarnsOfATrashedParent(t *testing.T) {
	reads := map[string]string{
		"/items/NTEAAB23": `{"key":"NTEAAB23","version":7,"data":{"itemType":"note","parentItem":"PRNTAB23","deleted":1}}`,
		"/items/PRNTAB23": `{"key":"PRNTAB23","version":7,"data":{"itemType":"book","deleted":1}}`,
		"/items/ANNAAB23": `{"key":"ANNAAB23","version":7,"data":{"itemType":"annotation","parentItem":"PDFFAB23","deleted":1}}`,
		"/items/PDFFAB23": `{"key":"PDFFAB23","version":7,"data":{"itemType":"attachment","parentItem":"PRNTAB23"}}`,
		"/items/LVNTAB23": `{"key":"LVNTAB23","version":7,"data":{"itemType":"note","parentItem":"LVEPAB23","deleted":1}}`,
		"/items/LVEPAB23": `{"key":"LVEPAB23","version":7,"data":{"itemType":"book"}}`,
	}
	for _, tc := range []struct {
		keys []string
		want bool
	}{
		{[]string{"NTEAAB23"}, true},
		{[]string{"ANNAAB23"}, true},
		{[]string{"NTEAAB23", "PRNTAB23"}, false},
		{[]string{"LVNTAB23"}, false},
	} {
		for _, yes := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v yes=%v", tc.keys, yes), func(t *testing.T) {
				writes := semanticsServer(t, reads)
				out, err := runSemanticsCmd(newItemsRestoreCmd(&rootFlags{asJSON: true, yes: yes, maxChanges: -1}), "", tc.keys...)
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Contains(out, "restore PRNTAB23 too"); got != tc.want {
					t.Errorf("warned = %v, want %v; %s", got, tc.want, out)
				}
				if got := len(writes()); yes && got != len(tc.keys) || !yes && got != 0 {
					t.Errorf("writes = %d", got)
				}
			})
		}
	}
}

// Each sentence must say what happened, not what the plan was.
func TestOneItemOutcomeLines(t *testing.T) {
	change := []mutation.Change{{Field: "tags", Remove: "a", Add: "b"}}
	envelope := func(mode, status string, changes []mutation.Change, reason any) mutation.Envelope {
		op := mutation.Op{Key: "ITEMAB23", Changes: changes}
		if len(changes) == 0 {
			op.NoOpReason = reason
		}
		env := mutation.Envelope{Mode: mode, Plan: mutation.Plan{Summary: mutation.PlanSummary{Planned: 1}, Operations: []mutation.Op{op}}}
		if status != "" {
			env.Result = &mutation.Result{Items: []mutation.ResultItem{{Key: "ITEMAB23", Status: status, Reason: reason}}}
		}
		return env
	}
	gone := map[string]any{"message": "item no longer carries it"}
	for name, line := range map[string]func(mutation.Envelope) string{
		"tags rename": tagRenameSingleLine("a", "b"), "creators rename": creatorRenameSingleLine("a", "b"),
	} {
		if got := line(envelope("apply", "applied", change, nil)); !strings.HasPrefix(got, "renamed") {
			t.Errorf("%s applied = %q", name, got)
		}
		if got := line(envelope("preview", "", change, nil)); !strings.HasPrefix(got, "would rename") {
			t.Errorf("%s preview = %q", name, got)
		}
		for _, status := range []string{"no_op", "conflict", "failed"} {
			if got := line(envelope("apply", status, change, gone)); !strings.HasPrefix(got, status) || strings.Contains(got, "renamed") || !strings.Contains(got, "no longer carries it") {
				t.Errorf("%s %s = %q", name, status, got)
			}
		}
	}
	if got := itemTagsSingleLine(false, true, []string{"foo"})(envelope("preview", "", nil, nil)); !strings.Contains(got, "no automatic tag foo") {
		t.Errorf("tags remove --automatic-only = %q", got)
	}
	added := []mutation.Change{{Field: "collections", Add: "B"}}
	if got := itemMoveSingleLine("A", "B")(envelope("apply", "applied", added, nil)); !strings.Contains(got, "it was not in A") {
		t.Errorf("move from a wrong collection = %q", got)
	}
	moved := append(added, mutation.Change{Field: "collections", Remove: "A"})
	if got := itemMoveSingleLine("A", "B")(envelope("apply", "applied", moved, nil)); strings.Contains(got, "not in") {
		t.Errorf("move = %q", got)
	}
	if got := collectionWriteLine("delete", "deleted")(envelope("preview", "", nil, gone)); strings.Contains(got, "would delete") {
		t.Errorf("collections delete of a missing collection = %q", got)
	}
}

// Zotero's tag search ignores case; the rename does not. No item is renamed.
func TestTagsRenameNamesAnotherSpelling(t *testing.T) {
	writes := semanticsServer(t, map[string]string{
		"/items": `[{"key":"ITEMAB23","version":7,"data":{"version":7,"itemType":"book","tags":[{"tag":"MachineLearning"}]}}]`,
	})
	out, err := runSemanticsCmd(newTagsRenameCmd(semanticsFlags()), "", "--from", "machinelearning", "--to", "ML")
	if err != nil || !strings.Contains(out, "tag_not_found") || !strings.Contains(out, "another spelling") || len(writes()) != 0 {
		t.Fatalf("rename = %v; out=%s", err, out)
	}
}

func TestJournalUndoSaysWhatItLeft(t *testing.T) {
	semanticsServer(t, map[string]string{
		"/items/ITEMAB23": `{"key":"ITEMAB23","version":7,"data":{"itemType":"book","DOI":"10.1/later","tags":[{"tag":"x","type":1}],"collections":[]}}`,
	})
	c, err := semanticsFlags().newWriteClient()
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		change mutation.Change
		want   string
	}{
		"edited field":  {mutation.Change{Field: "DOI", Remove: "10.1/run", Add: ""}, "DOI"},
		"retyped tag":   {mutation.Change{Field: "tags", Remove: "x"}, `tag "x"`},
		"reversed now":  {mutation.Change{Field: "DOI", Remove: "10.1/run", Add: "10.1/later"}, ""},
		"tag long gone": {mutation.Change{Field: "tags", Remove: "y"}, ""},
	} {
		status, detail, _, err := applyUndoMembership(c, "/items/ITEMAB23", []mutation.Change{tc.change}, nil)
		reason, _ := detail.(map[string]any)
		message, _ := reason["message"].(string)
		if err != nil || status != "no_op" || !strings.HasSuffix(message, tc.want) || (message != "") != (tc.want != "") {
			t.Errorf("%s = %s, %v, %v; want no_op naming %q", name, status, detail, err, tc.want)
		}
	}
}

func TestDuplicateMergeKeepsAManualTagManual(t *testing.T) {
	automatic := []map[string]any{{"tag": "x", "type": 1}, {"tag": "y", "type": float64(1)}}
	next, added := duplicateResolveUnionTags(automatic, []map[string]any{{"tag": "x"}, {"tag": "y", "type": float64(1)}})
	if len(next) != 2 || itemTagType(next[0]) != 0 || itemTagType(next[1]) != 1 || len(added) != 1 || added[0]["tag"] != "x" {
		t.Errorf("union = %v, added = %v; want x manual and y automatic", next, added)
	}
	if itemTagType(automatic[0]) != 1 {
		t.Error("the union changed its input")
	}
	if _, added := duplicateResolveUnionTags([]map[string]any{{"tag": "x"}}, automatic[:1]); len(added) != 0 {
		t.Errorf("added = %v, want a manual tag to stay", added)
	}
}

// Zotero desktop stores what the connector sends as automatic tags.
func TestItemsCreateWarnsOfManualTagsOnTheConnector(t *testing.T) {
	for tags, want := range map[string]bool{`[{"tag":"to-read"}]`: true, `[{"tag":"to-read","type":1}]`: false, `[]`: false} {
		isolateItemsCreateConnectorEnv(t)
		newItemsCreateConnectorFixture(t, []itemsCreateFixtureItem{{key: "TAGGED22", title: "Tagged"}}, 0)
		flags := &rootFlags{asJSON: true, yes: true, via: "connector", maxChanges: -1,
			timeout: 5 * time.Second, configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0")}
		out, err := runItemsCreate(t, flags, "--items", `[{"itemType":"journalArticle","title":"Tagged","tags":`+tags+`}]`)
		if err != nil || strings.Contains(out, "automatic tags") != want {
			t.Errorf("tags %s: err = %v, warned = %v, want %v", tags, err, !want, want)
		}
	}
}

// One SQL variable per key would exceed SQLite's limit.
func TestCreatorsScopeTakesALargeSelection(t *testing.T) {
	db := seedStoreWithItems(t, []json.RawMessage{json.RawMessage(`{"key":"ITEMAB23","version":1,"data":{"key":"ITEMAB23","itemType":"book","creators":[{"creatorType":"author","lastName":"Smith","firstName":"J"}]}}`)})
	keys := make([]string, 40000)
	for i := range keys {
		keys[i] = fmt.Sprintf("K%07d", i)
	}
	keys[0] = "ITEMAB23"
	found, err := queryCreatorAuditOccurrences(db, scopeResult{Keys: keys})
	if err != nil || len(found) != 1 {
		t.Fatalf("occurrences = %d, %v; want 1", len(found), err)
	}
}

// With Zotero closed the Web API is the only plane, and it must be enough.
func TestWebCreateIntoACollectionNeedsNoDesktop(t *testing.T) {
	writes := semanticsServer(t, map[string]string{
		"/keys/current":                 `{"userID":1,"access":{"user":{"library":true,"write":true,"notes":true}}}`,
		"/items/new":                    `{"itemType":"book","title":"","collections":[]}`,
		"/users/1/collections/CQLLAB23": `{"key":"CQLLAB23","version":7,"data":{"name":"a"}}`,
	})
	server := strings.TrimSuffix(os.Getenv("ZOTERO_BASE_URL"), "/users/0")
	withBase(t, &zoteroWebAPIBase, server)
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:23119/api/users/0")
	t.Setenv("ZOTERO_USER_ID", "1")
	next := http.DefaultTransport
	withDefaultTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Port() == "23119" {
			return nil, errors.New("connection refused")
		}
		return next.RoundTrip(r)
	}))
	for name, run := range map[string]func(*rootFlags) (*cobra.Command, []string){
		"items create": func(flags *rootFlags) (*cobra.Command, []string) {
			return newItemsCreateCmd(flags), []string{"--items", `{"itemType":"book","title":"x","collections":["CQLLAB23"]}`}
		},
		"items new": func(flags *rootFlags) (*cobra.Command, []string) {
			return newItemsNewCmd(flags), []string{"--item-type", "book", "--field", "title=x", "--to", "CQLLAB23"}
		},
	} {
		flags := semanticsFlags()
		flags.via = "web"
		before := len(writes())
		cmd, args := run(flags)
		if out, err := runSemanticsCmd(cmd, "", args...); err != nil || len(writes()) != before+1 {
			t.Errorf("%s = %v, %d writes; want one create; out=%s", name, err, len(writes())-before, out)
		}
	}
}

func TestJournalUndoWarnsOfARestoredNoteUnderATrashedParent(t *testing.T) {
	setMutationCLIEndpoint(t, "")
	installJournalIdentityRecorders(t)
	note, parent := undoBatchKey(1), undoBatchKey(2)
	plane := &undoBatchPlane{t: t, items: map[string]map[string]any{
		note:   {"version": float64(9), "itemType": "note", "deleted": float64(1), "parentItem": parent},
		parent: {"version": float64(9), "itemType": "book", "deleted": float64(1), "parentItem": false},
	}, children: map[string][]map[string]any{}}
	server := httptest.NewServer(http.HandlerFunc(plane.serve))
	defer server.Close()
	writeUndoBatchEntry(t, mutation.JournalEntry{RunID: "trash1", Library: "user", Timestamp: time.Now(), Ops: []mutation.JournalOp{
		{ID: "t", Key: note, Kind: "item_trash", Status: "applied", Changes: []mutation.Change{{Field: "deleted", Add: true}}},
	}})
	out, _, err := runJournalIdentityCommand(t, "--config", testConfigFile(t, server.URL+"/users/111"), "journal", "undo", "trash1", "--json", "--yes", "--batch")
	if err != nil || !strings.Contains(out, "stays out of sight because its parent "+parent) {
		t.Fatalf("undo = %v, want a warning naming %s; out=%s", err, parent, out)
	}
}

func TestImportApplyTagWarning(t *testing.T) {
	m := importManifest{Entries: []importManifestEntry{{Action: "create", Status: "resolved",
		Item: map[string]any{"itemType": "book", "tags": []any{map[string]any{"tag": "to-read"}}}}}}
	for via, want := range map[string]int{"connector": 1, "web": 0} {
		env := mutation.Envelope{Result: &mutation.Result{Items: []mutation.ResultItem{{Status: "applied", Reason: map[string]any{"via": via}}}}}
		if got := importApplyTagWarning(env, m); len(got) != want {
			t.Errorf("%s: warnings = %v, want %d", via, got, want)
		}
	}
}

func TestImportApplyRefusesCollectionBelowTrashedAncestor(t *testing.T) {
	writes := semanticsServer(t, map[string]string{
		"/collections/CHILD234": `{"key":"CHILD234","data":{"parentCollection":"MIDDLE23"}}`,
		"/collections/MIDDLE23": `{"key":"MIDDLE23","data":{"parentCollection":"PARENT23"}}`,
		"/collections/PARENT23": `{"key":"PARENT23","data":{"deleted":true}}`,
	})
	wantRefusal(t, confirmImportApplyCollectionLive(semanticsFlags(), "CHILD234"), writes(), "in the trash")
}

func TestImportApplyRefusesATrashedCollection(t *testing.T) {
	seedImportApplyCollections(t, "CTRSAB23")
	manifestPath := writeImportApplyTestManifest(t, importApplyCollectionManifest(""))
	for _, mode := range []string{"none", "linked-file"} {
		writes := semanticsServer(t, map[string]string{
			"/collections/CTRSAB23": `{"key":"CTRSAB23","version":7,"data":{"key":"CTRSAB23","name":"t","deleted":true}}`,
			"/items/new":            `{"itemType":"journalArticle","title":"","creators":[]}`,
		})
		flags := semanticsFlags()
		flags.via = "web"
		out, err := runSemanticsCmd(newImportApplyCmd(flags), "", "--to", "CTRSAB23", "--attach-mode", mode, manifestPath)
		if err == nil || len(writes()) != 0 || !strings.Contains(err.Error()+out, "in the trash") {
			t.Errorf("%s: err = %v, writes = %+v, want a refusal; out=%s", mode, err, writes(), out)
		}
	}
}
