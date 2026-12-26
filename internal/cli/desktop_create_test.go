// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"zotio/internal/client"
)

func shortConnectorRecovery(t *testing.T) {
	t.Helper()
	window, interval := connectorCreateRecoveryWindow, connectorCreateRecoveryInterval
	connectorCreateRecoveryWindow, connectorCreateRecoveryInterval = 0, time.Millisecond
	t.Cleanup(func() { connectorCreateRecoveryWindow, connectorCreateRecoveryInterval = window, interval })
}

// The connector stores a manual tag as automatic, so auto takes the local route
// for it, but only with the permission that auth local got.
func TestCreateKeepsManualTagsThroughTheLocalRoute(t *testing.T) {
	const manual = `{"itemType":"book","title":"N","tags":[{"tag":"to-read"}]}`
	for name, tc := range map[string]struct {
		granted bool
		args    []string
		local   bool
		warned  bool
	}{
		"manual tag":        {granted: true, args: []string{"--items", manual}, local: true},
		"without auth":      {args: []string{"--items", manual}, warned: true},
		"no tag":            {granted: true, args: []string{"--items", `{"itemType":"book","title":"N"}`}},
		"automatic tag":     {granted: true, args: []string{"--items", `{"itemType":"book","title":"N","tags":[{"tag":"x","type":1}]}`}},
		"explicit route":    {granted: true, args: []string{"--items", manual, "--via", "connector"}, warned: true},
		"connector target":  {granted: true, args: []string{"--items", manual, "--connector-target", "C12"}, warned: true},
		"another tag first": {granted: true, args: []string{"--items", `[{"itemType":"book","title":"N"},{"itemType":"book","title":"M","tags":["x"]}]`}, local: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := startZotero10Fake(t)
			shortConnectorRecovery(t)
			if tc.granted {
				f.grant(t)
			}
			_, text, err := runLocalWrite(t, append([]string{"items", "create", "--yes"}, tc.args...)...)
			if name != "another tag first" && err != nil { // the fake answers for one item
				t.Fatalf("create: %v\n%s", err, text)
			}
			if local := slices.Contains(f.writes, "POST /items"); local != tc.local || slices.Contains(f.connector, "saveItems") == tc.local {
				t.Fatalf("local writes = %v, connector = %v; want local %v\n%s", f.writes, f.connector, tc.local, text)
			}
			if strings.Contains(text, "zotio auth local") != tc.warned {
				t.Fatalf("warned = %v, want %v\n%s", !tc.warned, tc.warned, text)
			}
		})
	}
}

// Zotero desktop would move the field into Extra on both of its routes.
func TestCreateRefusesUnknownFieldsBeforeTheDesktop(t *testing.T) {
	for name, tc := range map[string]struct{ item, want string }{
		"field": {`[{"itemType":"book","title":"A","ISBN":"1"},{"itemType":"book","title":"B","publicationTitle":"J"}]`, "publicationTitle"},
		"type":  {`{"itemType":"bok","title":"A"}`, "bok"},
	} {
		for _, route := range [][]string{{"--via", "local", "--yes"}, {"--via", "connector", "--yes"}, {"--yes"}, nil} {
			t.Run(name+" "+strings.Join(route, " "), func(t *testing.T) {
				f := startZotero10Fake(t)
				f.grant(t)
				_, text, err := runLocalWrite(t, append([]string{"items", "create", "--items", tc.item}, route...)...)
				if ExitCode(err) != 2 || !strings.Contains(err.Error(), tc.want) || len(f.writes)+len(f.connector) != 0 {
					t.Errorf("err = %v, writes = %v %v\n%s", err, f.writes, f.connector, text)
				}
			})
		}
	}
}

func TestCreateAcceptsEveryPropertyOfAnItem(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)
	item := `{"itemType":"book","title":"A","creators":[],"tags":[],"collections":[],"relations":{},"dateAdded":"2020-01-01T00:00:00Z","dateModified":"2020-01-01T00:00:00Z","deleted":false,"inPublications":false}`
	if _, text, err := runLocalWrite(t, "items", "create", "--items", item, "--via", "local", "--yes"); err != nil {
		t.Fatalf("create: %v\n%s", err, text)
	}
}

func TestItemsNewThroughTheLocalRoute(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)
	_, text, err := runLocalWrite(t, "items", "new", "--item-type", "book", "--field", "title=N", "--via", "local", "--yes")
	if err != nil || !strings.Contains(text, `"via": "local"`) || !strings.Contains(text, "NEWW2222") || len(f.connector) != 0 {
		t.Fatalf("items new: %v, connector = %v\n%s", err, f.connector, text)
	}
	if _, text, err := runLocalWrite(t, "items", "new", "--item-type", "bok", "--via", "local"); ExitCode(err) != 2 {
		t.Fatalf("unknown type = %v, want exit 2\n%s", err, text)
	}
}

// The route changes inside the write, and the undo must still find its library.
func TestItemsNewKeepsManualTagsThroughTheLocalRoute(t *testing.T) {
	f := startZotero10Fake(t)
	f.grant(t)
	t.Setenv("ZOTERO_USER_ID", "1")
	withBase(t, &zoteroWebAPIBase, "http://127.0.0.1:23119/web")
	root := RootCmd()
	var stdout bytes.Buffer
	root.SetIn(strings.NewReader(`{"tags":[{"tag":"to-read"}]}`))
	root.SetOut(&stdout)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"items", "new", "--item-type", "book", "--field", "title=N", "--yes", "--stdin", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatalf("items new: %v\n%s", err, stdout.String())
	}
	if len(f.connector) != 0 || strings.Join(f.writes, ",") != "POST /items" {
		t.Fatalf("connector = %v, writes = %v; want one local create", f.connector, f.writes)
	}
	var out map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	entry, _, err := readJournalEntryForUndo(out["journal"].(map[string]any)["run_id"].(string))
	if err != nil || entry.LibraryIdentity != "local:"+localTestServerID+"/users/0" {
		t.Fatalf("library identity = %q, %v", entry.LibraryIdentity, err)
	}
}

// Without write access the file would stay under a temporary parent.
func TestConnectorAttachmentNeedsWriteAccessFirst(t *testing.T) {
	f := startZotero10Fake(t)
	t.Setenv("ZOTERO_API_KEY", "")
	pdf := filepath.Join(t.TempDir(), "a.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.4\n%%EOF"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, text, err := runLocalWrite(t, "attachments", "add", "LIVE2222", pdf, "--via", "connector", "--yes")
	if ExitCode(err) != 9 || !strings.Contains(err.Error(), "zotio auth local") || len(f.connector)+len(f.writes) != 0 {
		t.Fatalf("err = %v, connector = %v, writes = %v\n%s", err, f.connector, f.writes, text)
	}
}

func TestConnectorCreateWithZoteroClosedIsAPrecondition(t *testing.T) {
	startZotero10Fake(t)
	withDefaultTransport(t, roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") }))
	if _, text, err := runLocalWrite(t, "items", "create", "--items", `{"itemType":"book","title":"N"}`, "--via", "connector", "--yes"); ExitCode(err) != 9 {
		t.Fatalf("err = %v, want exit 9\n%s", err, text)
	}
}

func TestLocalWriteRejectedValueIsAUsageError(t *testing.T) {
	err := classifyAPIError(&client.APIError{StatusCode: http.StatusBadRequest, Body: "'x' is not a valid key"}, &rootFlags{localWrites: true})
	if ExitCode(err) != 2 || strings.Contains(err.Error(), "API_KEY") {
		t.Fatalf("err = %v, want exit 2 without API key advice", err)
	}
}

// Zotero stores composed Unicode and one-line titles.
func TestConnectorCreateFindsATitleThatZoteroNormalized(t *testing.T) {
	isolateItemsCreateConnectorEnv(t)
	fixture := newItemsCreateConnectorFixture(t, []itemsCreateFixtureItem{{key: "NFCC2222", title: "\u00c9tude A"}, {key: "PLAN2222", title: "Plain"}}, 0)
	flags := &rootFlags{asJSON: true, yes: true, via: "connector", maxChanges: -1, timeout: 5 * time.Second,
		configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0")}
	items, err := json.Marshal([]map[string]any{{"itemType": "journalArticle", "title": "E\u0301tude\r\nA "}, {"itemType": "journalArticle", "title": "Plain"}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := runItemsCreate(t, flags, "--items", string(items))
	if err != nil || !strings.Contains(out, "NFCC2222") || !strings.Contains(out, "PLAN2222") || fixture.saveItems != 1 {
		t.Fatalf("create = %v, want both keys\n%s", err, out)
	}

	c, err := flags.newClient()
	if err != nil {
		t.Fatal(err)
	}
	key, matched, err := findRecentlyAddedItemKey(c, "E\u0301tude A", "journalArticle", time.Now().Add(-time.Minute), nil)
	if err != nil || key != "NFCC2222" {
		t.Fatalf("single lookup = %q, %d, %v", key, matched, err)
	}
}

// Zotero answers an import only after its last record.
func TestImportFileWaitsLongerForMoreRecords(t *testing.T) {
	bib := filepath.Join(t.TempDir(), "a.bib")
	if err := os.WriteFile(bib, []byte("@book{a,title={A}}\n@book{b,title={B}}\n@book{c,title={C}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, chosen := range []bool{false, true} {
		isolateItemsCreateConnectorEnv(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/connector/getSelectedCollection":
				_, _ = io.WriteString(w, selectedCollectionJSON([]fakeConnectorTarget{{id: "L1", name: "My Library"}}))
			case "/connector/import":
				time.Sleep(400 * time.Millisecond)
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `[{"key":"AAAA2222"},{"key":"BBBB2222"},{"key":"CCCC2222"}]`)
			default:
				_, _ = io.WriteString(w, "[]")
			}
		}))
		redirectConnectorDialsToFixture(t, srv)
		flags := &rootFlags{asJSON: true, yes: true, via: "connector", maxChanges: -1, timeout: 200 * time.Millisecond, timeoutChosen: chosen,
			configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0")}
		cmd := newImportFileCmd(flags)
		out, err := runSemanticsCmd(cmd, "", bib)
		if (err != nil) != chosen || strings.Contains(out, "CCCC2222") == chosen {
			t.Errorf("timeout chosen %v: err = %v\n%s", chosen, err, out)
		}
		srv.Close()
	}
}
