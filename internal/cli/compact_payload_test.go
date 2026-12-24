// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

const (
	compactPayloadItemKey  = "ABCD2345"
	compactPayloadCitation = `<div class="csl-entry">Doe, J. (2024). Compact Payload Paper.</div>`
)

// compactPayloadItem is one Zotero item envelope whose verbose fields sit under
// data, the way the API returns a record.
const compactPayloadItem = `{"key":"ABCD2345","version":1,"library":{"type":"user","id":0},"data":{"key":"ABCD2345","itemType":"journalArticle","title":"Compact Payload Paper","date":"2024","abstractNote":"The abstract.","relations":{"dc:relation":"http://zotero.org/users/0/items/BCDE3456"}}}`

// compactPayloadServer answers the item routes the cite, note-template, get and
// list commands read.
func compactPayloadServer(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/users/0")
		switch {
		case path == "/items/"+compactPayloadItemKey && r.URL.Query().Get("format") == "bib":
			_, _ = w.Write([]byte(compactPayloadCitation))
		case path == "/items/"+compactPayloadItemKey:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(compactPayloadItem))
		case path == "/items/"+compactPayloadItemKey+"/children":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Total-Results", "0")
			_, _ = w.Write([]byte(`[]`))
		case path == "/items":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Total-Results", "1")
			_, _ = w.Write([]byte("[" + compactPayloadItem + "]"))
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
}

func compactPayloadCommand() (*cobra.Command, *bytes.Buffer) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)
	return cmd, &out
}

// compactPayloadBibtexServer answers a one-item BibTeX export of collection
// CDEF2345.
func compactPayloadBibtexServer(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/users/0") {
		case "/collections/CDEF2345":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"key":"CDEF2345","version":1,"data":{"key":"CDEF2345","name":"Reading"}}`))
		case "/collections/CDEF2345/items":
			w.Header().Set("Total-Results", "1")
			if q := r.URL.Query(); q.Get("start") != "0" && q.Get("start") != "" {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_, _ = w.Write([]byte(`[{"key":"` + compactPayloadItemKey + `","version":1,"data":{"key":"` + compactPayloadItemKey + `","itemType":"journalArticle"},"bibtex":"\n@article{rootitem}\n"}]`))
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
}

// --agent turns --compact on, and the agent guide tells agents to pass it on
// every command. Compaction used to strip "content" from every single object,
// so each of these printed {"format": ...} with exit 0 and the answer was gone.
// Each command must return under --agent the same content it returns under
// --json.
func TestTextPayloadCommandsKeepContentUnderAgent(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(t *testing.T)
		args   []string
		format string
		// marker is text the content must carry, so two empty contents cannot
		// pass as equal.
		marker string
		// sameAsJSON is false only where the content embeds the current date.
		sameAsJSON bool
	}{
		{
			name:       "items cite",
			setup:      compactPayloadServer,
			args:       []string{"items", "cite", compactPayloadItemKey},
			format:     "bib",
			marker:     "Compact Payload Paper",
			sameAsJSON: true,
		},
		{
			name:   "items note-template",
			setup:  compactPayloadServer,
			args:   []string{"items", "note-template", compactPayloadItemKey, "--data-source", "live"},
			format: "standard",
			marker: "Compact Payload Paper",
		},
		{
			name:       "annotations export markdown",
			setup:      annotationsExportTestServer,
			args:       []string{"annotations", "export", "--format", "markdown", "--data-source", "live"},
			format:     "markdown",
			marker:     "# A Paper (2024)",
			sameAsJSON: true,
		},
		{
			name:       "collections export bibtex",
			setup:      compactPayloadBibtexServer,
			args:       []string{"collections", "export", "CDEF2345", "--flat", "--format", "bibtex"},
			format:     "bibtex",
			marker:     "@article{rootitem}",
			sameAsJSON: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			helpersTestIsolateConfigEnv(t)
			tc.setup(t)
			run := func(mode string) map[string]any {
				t.Helper()
				out, err := runRootCommandOffline(t, append([]string{mode, "--no-cache"}, tc.args...)...)
				if err != nil {
					t.Fatalf("%s %s: %v\n%s", tc.name, mode, err, out)
				}
				var payload map[string]any
				if err := json.Unmarshal([]byte(out), &payload); err != nil {
					t.Fatalf("%s %s: decode %q: %v", tc.name, mode, out, err)
				}
				return payload
			}
			asJSON, asAgent := run("--json"), run("--agent")
			content, _ := asAgent["content"].(string)
			if asAgent["format"] != tc.format || !strings.Contains(content, tc.marker) {
				t.Fatalf("--agent payload = %v, want format %q and content carrying %q", asAgent, tc.format, tc.marker)
			}
			if tc.sameAsJSON && content != asJSON["content"] {
				t.Fatalf("--agent content = %q, --json content = %q, want the same", content, asJSON["content"])
			}
		})
	}
}

// The text-payload rule is on the shape: string format plus string content at
// the top level passes through whole. Anything else keeps the blocklist.
func TestCompactFieldsTextPayloadShape(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "envelope", in: `{"format":"bib","content":"<div>cite</div>"}`, want: `{"format":"bib","content":"<div>cite</div>"}`},
		{name: "empty content is still the answer", in: `{"format":"markdown","content":""}`, want: `{"format":"markdown","content":""}`},
		{name: "sibling fields survive", in: `{"format":"bibtex","content":"@a{x}","description":"kept","style":"apa"}`, want: `{"format":"bibtex","content":"@a{x}","description":"kept","style":"apa"}`},
		{name: "no format keeps the blocklist", in: `{"id":"1","content":"long","name":"Paper"}`, want: `{"id":"1","name":"Paper"}`},
		{name: "non-string format keeps the blocklist", in: `{"format":1,"content":"long"}`, want: `{"format":1}`},
		{name: "non-string content keeps the blocklist", in: `{"format":"bib","content":["a"],"body":"long"}`, want: `{"format":"bib"}`},
		// A resource envelope inside a list is compacted under data as before,
		// even when its data happens to look like a text payload.
		{name: "nested data is not a top-level payload", in: `[{"key":"K1","data":{"format":"bib","content":"long","title":"T"}}]`, want: `[{"key":"K1","data":{"format":"bib","title":"T"}}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			helpersTestAssertJSONEqual(t, compactFields(json.RawMessage(tc.in)), tc.want)
		})
	}
}

// printTextPayload is the shared renderer for text answers. Under --compact
// and every format a text command emits, the content must survive; --select
// still wins over --compact.
func TestPrintTextPayloadKeepsContentUnderCompact(t *testing.T) {
	for _, format := range []string{"bib", "bibtex", "ris", "csljson", "markdown", "standard", "obsidian", "logseq"} {
		t.Run(format, func(t *testing.T) {
			cmd, out := compactPayloadCommand()
			if err := printTextPayload(cmd, &rootFlags{asJSON: true, compact: true}, format, "payload text"); err != nil {
				t.Fatalf("printTextPayload: %v", err)
			}
			helpersTestAssertJSONEqual(t, json.RawMessage(out.String()), `{"format":"`+format+`","content":"payload text"}`)
		})
	}
	cmd, out := compactPayloadCommand()
	if err := printTextPayload(cmd, &rootFlags{asJSON: true, compact: true, selectFields: "format"}, "bib", "payload text"); err != nil {
		t.Fatalf("printTextPayload --select: %v", err)
	}
	helpersTestAssertJSONEqual(t, json.RawMessage(out.String()), `{"format":"bib"}`)
}

// Secondary bulk on a resource record keeps today's behaviour. A single item
// envelope is not descended into, so `items get --agent` keeps the abstract;
// a list compacts each record's data and drops abstractNote and relations.
func TestCompactResourceEnvelopesKeepTodaysBehaviour(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	compactPayloadServer(t)

	decode := func(args ...string) map[string]any {
		t.Helper()
		out, err := runRootCommandOffline(t, append([]string{"--agent", "--no-cache"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("%v: decode %q: %v", args, out, err)
		}
		return env
	}

	got := decode("items", "get", compactPayloadItemKey, "--data-source", "live")
	records, _ := got["results"].([]any)
	if len(records) != 1 {
		t.Fatalf("items get --agent = %v, want one result", got)
	}
	record, _ := records[0].(map[string]any)
	data, _ := record["data"].(map[string]any)
	if data["abstractNote"] != "The abstract." || data["relations"] == nil || data["title"] != "Compact Payload Paper" {
		t.Fatalf("items get --agent record = %v, want the whole data including abstractNote and relations", record)
	}

	list := decode("items", "list", "--data-source", "live")
	results, _ := list["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("items list --agent = %v, want one result", list)
	}
	row, _ := results[0].(map[string]any)
	rowData, _ := row["data"].(map[string]any)
	if row["key"] != compactPayloadItemKey || rowData["title"] != "Compact Payload Paper" {
		t.Fatalf("items list --agent row = %v, want key and data.title kept", row)
	}
	for _, field := range []string{"abstractNote", "relations"} {
		if _, ok := rowData[field]; ok {
			t.Errorf("items list --agent kept data.%s: %v", field, rowData)
		}
	}
}
