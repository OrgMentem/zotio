// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestRmsManuscriptIncludesUseSourceOrder(t *testing.T) {
	for _, content := range []string{
		"\\input{chapter}\n\\cite{alpha}\n",
		"% comment before include\n\\input{chapter} \\cite{alpha}\n",
		"\\begin{verbatim}example\\end{verbatim} \\input{chapter} \\cite{alpha}\n",
	} {
		t.Run(content, func(t *testing.T) {
			isolateCSLTestEnv(t)
			mbSeedCiteKeys(t, map[string]string{"ITEMA": "alpha", "ITEMB": "beta"})
			api := mbStartBibServer(t)
			dir := t.TempDir()
			root := filepath.Join(dir, "root.tex")
			writeTestFile(t, root, content)
			writeTestFile(t, filepath.Join(dir, "chapter.tex"), "\\cite{beta}\n")
			out, err := runCSLItemsCommand(t, &rootFlags{noCache: true}, []string{
				"bibliography", "--manuscript", root, "--follow-includes",
			})
			if err != nil {
				t.Fatalf("bibliography: %v", err)
			}
			if got := out.String(); got != "chunk1:ITEMB,ITEMA" {
				t.Fatalf("bibliography = %q, want beta before alpha", got)
			}
			if got := api.snapshot(); !reflect.DeepEqual(got, [][]string{{"ITEMB", "ITEMA"}}) {
				t.Fatalf("selection = %v, want beta before alpha", got)
			}
		})
	}
}

func TestRmsManuscriptIncludeOrderRetainsCitationLocations(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root.tex")
	chapter := filepath.Join(dir, "chapter.tex")
	writeTestFile(t, root, "\\cite{before}\n\\input{chapter}\n\n\\cite{after}\n")
	writeTestFile(t, chapter, "\n\\cite{middle}\n")
	got, findings, err := parseManuscriptFiles([]string{root}, true)
	if err != nil {
		t.Fatalf("parse manuscript: %v", err)
	}
	want := []bibcheckOccurrence{
		{CiteKey: "before", File: root, Line: 1, Format: "tex"},
		{CiteKey: "middle", File: chapter, Line: 2, Format: "tex"},
		{CiteKey: "after", File: root, Line: 4, Format: "tex"},
	}
	if !reflect.DeepEqual(got, want) || len(findings) != 0 {
		t.Fatalf("occurrences = %+v, findings = %+v; want %+v and no findings", got, findings, want)
	}
}

func TestRmsBibcheckKeepsRootFirstReportOrder(t *testing.T) {
	home := bibcheckIncludeFixture(t, map[string]string{
		"root.tex":    "\\input{chapter}\n\\cite{alpha}\n",
		"chapter.tex": "\\cite{beta}\n",
	})
	report, _, err := runBibcheckJSON(t, filepath.Join(home, "root.tex"), "--follow-includes")
	if err != nil {
		t.Fatalf("bibcheck: %v", err)
	}
	var got []string
	for _, key := range report.Keys {
		got = append(got, key.CiteKey)
	}
	if !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Fatalf("bibcheck key order = %v, want root first", got)
	}
}

func TestRmsManuscriptExportsReorderAttributedRecordsAcrossChunks(t *testing.T) {
	for _, format := range []string{"bibtex", "biblatex", "ris"} {
		t.Run(format, func(t *testing.T) {
			isolateCSLTestEnv(t)
			citeKeys := make(map[string]string, 51)
			var manuscript, want strings.Builder
			for i := 51; i >= 1; i-- {
				key := fmt.Sprintf("K%03d", i)
				citeKeys[key] = fmt.Sprintf("ref%03d", i)
				fmt.Fprintf(&manuscript, "@ref%03d\n", i)
				want.WriteString(rmsExportRecord(format, key))
			}
			mbSeedCiteKeys(t, citeKeys)
			var chunks []int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				keys := splitNonEmpty(q.Get("itemKey"), ",")
				if q.Get("format") == "json" && q.Get("include") == "" {
					_, _ = w.Write([]byte(bibliographyScopeJSON(keys)))
					return
				}
				chunks = append(chunks, len(keys))
				// This deliberately returns key order, not manuscript order.
				slices.Sort(keys)
				if q.Get("format") != "json" || q.Get("include") != format {
					var raw strings.Builder
					for _, key := range keys {
						raw.WriteString(rmsExportRecord(format, key))
					}
					_, _ = w.Write([]byte(raw.String()))
					return
				}
				if q.Get("limit") != fmt.Sprint(len(keys)) {
					t.Errorf("limit = %q, want %d", q.Get("limit"), len(keys))
				}
				rows := make([]map[string]string, 0, len(keys))
				for _, key := range keys {
					rows = append(rows, map[string]string{"key": key, format: rmsExportRecord(format, key)})
				}
				_ = json.NewEncoder(w).Encode(rows)
			}))
			defer srv.Close()
			t.Setenv("ZOTERO_API_KEY", "testkey")
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			path := filepath.Join(t.TempDir(), "paper.md")
			writeTestFile(t, path, manuscript.String())
			out, err := runCSLItemsCommand(t, &rootFlags{noCache: true}, []string{
				"bibliography", "--manuscript", path, "--format", format,
			})
			if err != nil {
				t.Fatalf("bibliography: %v", err)
			}
			if got := out.String(); got != want.String() {
				t.Fatalf("export = %q, want manuscript order %q", got, want.String())
			}
			if !slices.Equal(chunks, []int{50, 1}) {
				t.Fatalf("chunks = %v, want 50 then 1", chunks)
			}
		})
	}
}

func rmsExportRecord(format, key string) string {
	if format == "ris" {
		return "TY  - JOUR\nID  - " + key + "\nER  - \n"
	}
	return "@article{" + key + ",\n  title = {" + key + "}\n}\n"
}

func TestRmsManuscriptCapabilityRequiresMirrorOnlyForManuscript(t *testing.T) {
	var entry capabilityEntry
	for _, candidate := range buildCapabilityRegistry(RootCmd()) {
		if candidate.Path == "items bibliography" {
			entry = candidate
			break
		}
	}
	// Every render is a Web API read, so the key is unconditional; only the
	// manuscript route adds the synced mirror.
	if !slices.Equal(entry.Requires, []string{preconditionWebAPIKey}) {
		t.Fatalf("unconditional requirements = %v, want [%s] and no mirror", entry.Requires, preconditionWebAPIKey)
	}
	if len(entry.Routes) != 2 || entry.Routes[0].Via != "default" || !slices.Equal(entry.Routes[0].Requires, []string{preconditionWebAPIKey}) ||
		entry.Routes[1].Via != "manuscript" || !slices.Equal(entry.Routes[1].Requires, []string{preconditionSyncedStore, preconditionWebAPIKey}) {
		t.Fatalf("routes = %+v, want mirror-free default and manuscript synced_store plus web_api_key", entry.Routes)
	}
	isolateCSLTestEnv(t)
	mbStartBibServer(t)
	path := filepath.Join(t.TempDir(), "paper.md")
	writeTestFile(t, path, "@alpha\n")
	out, err := runCSLItemsCommand(t, &rootFlags{asJSON: true, noCache: true}, []string{"bibliography", "--manuscript", path})
	if ExitCode(err) != 9 {
		t.Fatalf("missing mirror exit = %d (%v), want 9", ExitCode(err), err)
	}
	var envelope preconditionUnmetEnvelope
	if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
		t.Fatalf("decode precondition: %v", err)
	}
	if envelope.Kind != "precondition_unmet" || envelope.Precondition != preconditionSyncedStore {
		t.Fatalf("precondition = %+v, want synced_store", envelope)
	}
}

func TestRmsManuscriptExportRefusesUnattributableRecords(t *testing.T) {
	cases := []struct {
		name, response, want string
	}{
		{"omitted", `[{"key":"ITEMA","bibtex":"alpha"}]`, `omitted scoped item "ITEMB"`},
		{"duplicate", `[{"key":"ITEMA","bibtex":"alpha"},{"key":"ITEMA","bibtex":"alpha"}]`, `item "ITEMA" more than once`},
		{"unexpected", `[{"key":"OTHER","bibtex":"other"}]`, `unexpected item "OTHER"`},
		{"missing export", `[{"key":"ITEMA"}]`, `decoding bibtex export for item "ITEMA"`},
		{"null export", `[{"key":"ITEMA","bibtex":null},{"key":"ITEMB","bibtex":"beta"}]`, `empty bibtex export for item "ITEMA"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateCSLTestEnv(t)
			mbSeedCiteKeys(t, map[string]string{"ITEMA": "alpha", "ITEMB": "beta"})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("include") == "" {
					_, _ = w.Write([]byte(bibliographyScopeJSON([]string{"ITEMA", "ITEMB"})))
					return
				}
				_, _ = w.Write([]byte(tc.response))
			}))
			defer srv.Close()
			t.Setenv("ZOTERO_API_KEY", "testkey")
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			path := filepath.Join(t.TempDir(), "paper.md")
			writeTestFile(t, path, "@beta @alpha\n")
			out, err := runCSLItemsCommand(t, &rootFlags{noCache: true}, []string{
				"bibliography", "--manuscript", path, "--format", "bibtex",
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if out.Len() != 0 {
				t.Fatalf("partial bibliography = %q, want no output", out.String())
			}
		})
	}
}

func TestItemsCiteCSLJSONHonorsQuiet(t *testing.T) {
	isolateCSLTestEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"1/ITEM123"}]`))
	}))
	defer srv.Close()
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/api/users/0")
	out, err := runCSLItemsCommand(t, &rootFlags{noCache: true, quiet: true}, []string{"cite", "ITEM123", "--style", "csljson"})
	if err != nil || out.Len() != 0 {
		t.Fatalf("err = %v, output = %q; want none", err, out.String())
	}
}

func TestItemsBibliographyTagScopeIsLiteral(t *testing.T) {
	isolateCSLTestEnv(t)
	var tags []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tags = append(tags, r.URL.Query().Get("tag"))
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	t.Setenv("ZOTERO_API_KEY", "testkey")
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	if _, err := runCSLItemsCommand(t, &rootFlags{noCache: true}, []string{"bibliography", "--scope", "tag:-draft"}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tags, []string{`\-draft`}) {
		t.Fatalf("tag queries = %q, want the escaped literal", tags)
	}
	tags = nil
	_, err := runCSLItemsCommand(t, &rootFlags{noCache: true}, []string{"bibliography", "--scope", "tag:a || b"})
	if ExitCode(err) != 2 || len(tags) != 0 {
		t.Fatalf("err = %v, requests = %q; want exit 2 and no request", err, tags)
	}
	// Without spaces the Web API reads "||" literally.
	if _, err := runCSLItemsCommand(t, &rootFlags{noCache: true}, []string{"bibliography", "--scope", "tag:a||b"}); ExitCode(err) == 2 || len(tags) == 0 || tags[0] != "a||b" {
		t.Fatalf("err = %v, requests = %q; want the literal tag a||b", err, tags)
	}
}

func bibFeed(t *testing.T, rows []string, render func(w http.ResponseWriter, r *http.Request)) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("format") != "json" || r.URL.Query().Get("include") != "" {
			render(w, r)
			return
		}
		wanted := splitNonEmpty(r.URL.Query().Get("itemKey"), ",")
		out := make([]json.RawMessage, 0, len(rows))
		for _, row := range rows {
			if len(wanted) == 0 || slices.Contains(wanted, jsonStringField(json.RawMessage(row), "key")) {
				out = append(out, json.RawMessage(row))
			}
		}
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		out = out[min(start, len(out)):]
		if limit, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil {
			out = out[:min(limit, len(out))]
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_API_KEY", "testkey")
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
}

func bibRow(key, itemType, parent string) string {
	return fmt.Sprintf(`{"key":%q,"data":{"key":%q,"itemType":%q,"parentItem":%q}}`, key, key, itemType, parent)
}

func TestItemsBibliographyRefusesOmittedItems(t *testing.T) {
	for _, tc := range []struct {
		name, missing string
		args          []string
	}{
		{"item scope", "ZZZZ2345", []string{"--scope", "item:ZZZZ2345"}},
		{"manuscript", "ITEMB", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateCSLTestEnv(t)
			args := append([]string{"bibliography"}, tc.args...)
			if tc.args == nil {
				mbSeedCiteKeys(t, map[string]string{"ITEMA": "alpha", "ITEMB": "beta"})
				path := filepath.Join(t.TempDir(), "paper.md")
				writeTestFile(t, path, "@alpha @beta\n")
				args = append(args, "--manuscript", path)
			}
			bibFeed(t, []string{bibRow("ITEMA", "book", "")}, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`<div class="csl-bib-body">only A</div>`))
			})
			out, err := runCSLItemsCommand(t, &rootFlags{noCache: true}, args)
			if err == nil || !strings.Contains(err.Error(), tc.missing) || out.Len() != 0 {
				t.Fatalf("err = %v, output = %q; want an error naming %s and no output", err, out.String(), tc.missing)
			}
		})
	}
}

func TestItemsBibliographyRefusesPartialScopeAndRender(t *testing.T) {
	const pair = `[{"key":"A"},{"key":"B"}]`
	for _, tc := range []struct {
		name, scope, total, renderTotal, renderVersion string
		code                                           int
	}{
		{"null page", `null`, "", "", "", 5},
		{"missing key", `[{"key":"A"},{}]`, "", "", "", 5},
		{"short page", pair, "3", "", "", 5},
		{"repeated key", `[{"key":"A"},{"key":"A"}]`, "2", "", "", 9},
		{"omitted during render", pair, "2", "1", "9", 5},
		{"same count, different snapshot", pair, "2", "2", "10", 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateCSLTestEnv(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("format") == "json" {
					w.Header().Set("Total-Results", tc.total)
					w.Header().Set("Last-Modified-Version", "9")
					_, _ = w.Write([]byte(tc.scope))
					return
				}
				w.Header().Set("Total-Results", tc.renderTotal)
				w.Header().Set("Last-Modified-Version", tc.renderVersion)
				_, _ = w.Write([]byte("partial bibliography"))
			}))
			defer srv.Close()
			t.Setenv("ZOTERO_API_KEY", "testkey")
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			out, err := runCSLItemsCommand(t, &rootFlags{noCache: true}, []string{"bibliography"})
			if ExitCode(err) != tc.code || out.Len() != 0 {
				t.Fatalf("err = %v, output = %q; want exit %d and no bibliography", err, out.String(), tc.code)
			}
		})
	}
}

func TestItemsBibliographyCountsRenderedEntriesOnly(t *testing.T) {
	isolateCSLTestEnv(t)
	var rendered []string
	bibFeed(t, []string{bibRow("BOOK", "book", ""), bibRow("PDF", "attachment", "BOOK"), bibRow("NOTE", "note", "BOOK")},
		func(w http.ResponseWriter, r *http.Request) {
			rendered = append(rendered, r.URL.Query().Get("itemKey"))
			_, _ = w.Write([]byte("one entry"))
		})
	out, err := runCSLItemsCommand(t, &rootFlags{noCache: true, asJSON: true}, []string{"bibliography"})
	if err != nil {
		t.Fatal(err)
	}
	var report bibliographyReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Count != 1 || !reflect.DeepEqual(rendered, []string{"BOOK"}) {
		t.Fatalf("count = %d, rendered = %v; want 1 and BOOK", report.Count, rendered)
	}
}

func bibRows(n int) []string {
	rows := []string{}
	for i := range n {
		key := fmt.Sprintf("K%03d", i)
		rows = append(rows, bibRow(key, "book", ""), bibRow("P"+key, "attachment", key))
	}
	return rows
}

func TestItemsBibliographyRendersOneSortedBibliography(t *testing.T) {
	for _, tc := range []struct {
		name, scope, path string
		works             int
		wantErr           bool
	}{
		{"library with children past the cap", "library", "/users/0/items", 120, false},
		{"collection", "collection:ABCD2345", "/users/0/collections/ABCD2345/items", 53, false},
		{"tag", "tag:x", "/users/0/items", 53, false},
		{"too many for one request", "library", "", 151, true},
		{"tag with children past the cap", "tag:x", "/users/0/items", 76, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateCSLTestEnv(t)
			var requests []string
			bibFeed(t, bibRows(tc.works), func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.URL.Path+"?itemKey="+r.URL.Query().Get("itemKey"))
				// The Web API renders every listed item, a note too.
				if got := r.URL.Query().Get("itemType"); got != "-attachment || note || annotation" {
					t.Errorf("itemType = %q, want regular items only", got)
				}
				_, _ = w.Write([]byte("<bib/>"))
			})
			out, err := runCSLItemsCommand(t, &rootFlags{noCache: true}, []string{"bibliography", "--scope", tc.scope})
			if tc.wantErr {
				if ExitCode(err) != 2 || out.Len() != 0 || len(requests) != 0 {
					t.Fatalf("err = %v, output = %q, requests = %v; want exit 2 and nothing rendered", err, out.String(), requests)
				}
				return
			}
			if err != nil || out.String() != "<bib/>" || !reflect.DeepEqual(requests, []string{tc.path + "?itemKey="}) {
				t.Fatalf("err = %v, output = %q, requests = %v; want one request to %s", err, out.String(), requests, tc.path)
			}
		})
	}
}

// A manuscript names its items by key, so past one itemKey batch there is no
// single request that could sort and number them.
func TestItemsBibliographyRefusesLargeManuscriptBib(t *testing.T) {
	isolateCSLTestEnv(t)
	citeKeys := map[string]string{}
	var tex strings.Builder
	for i := range 51 {
		key := fmt.Sprintf("K%03d", i)
		citeKeys[key] = "ref" + key
		fmt.Fprintf(&tex, "\\cite{ref%s}\n", key)
	}
	mbSeedCiteKeys(t, citeKeys)
	api := mbStartBibServer(t)
	manuscript := filepath.Join(t.TempDir(), "paper.tex")
	writeTestFile(t, manuscript, tex.String())

	out, err := runCSLItemsCommand(t, &rootFlags{noCache: true}, []string{"bibliography", "--manuscript", manuscript})
	if ExitCode(err) != 2 || out.Len() != 0 || len(api.snapshot()) != 0 {
		t.Fatalf("err = %v, output = %q, renders = %v; want exit 2 and nothing rendered", err, out.String(), api.snapshot())
	}
	for _, want := range []string{"cannot render 51 entries", "--format csljson", "pandoc --citeproc --bibliography"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

// The refusal sends large manuscripts to the CSL-JSON export, so that export
// must return every cited work as one array, in first-citation order.
func TestItemsBibliographyExportsLargeManuscriptAsCSLJSON(t *testing.T) {
	isolateCSLTestEnv(t)
	citeKeys := map[string]string{}
	var tex strings.Builder
	var want []string
	for i := 120; i > 0; i-- {
		key := fmt.Sprintf("K%03d", i)
		citeKeys[key] = "ref" + key
		want = append(want, "ref"+key)
		fmt.Fprintf(&tex, "\\cite{ref%s}\n", key)
	}
	mbSeedCiteKeys(t, citeKeys)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys := splitNonEmpty(r.URL.Query().Get("itemKey"), ",")
		if len(keys) > 50 {
			t.Errorf("request names %d item keys, want at most 50", len(keys))
		}
		if r.URL.Query().Get("format") == "json" {
			_, _ = w.Write([]byte(bibliographyScopeJSONWithCiteKeys(keys, citeKeys)))
			return
		}
		slices.Sort(keys)
		rows := make([]map[string]string, 0, len(keys))
		for _, key := range keys {
			rows = append(rows, map[string]string{"id": "1/" + key, "type": "book"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": rows})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_API_KEY", "testkey")
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	manuscript := filepath.Join(t.TempDir(), "thesis.tex")
	writeTestFile(t, manuscript, tex.String())

	out, err := runCSLItemsCommand(t, &rootFlags{noCache: true}, []string{"bibliography", "--manuscript", manuscript, "--format", "csljson"})
	if err != nil {
		t.Fatal(err)
	}
	var entries []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(out.Bytes(), &entries); err != nil {
		t.Fatalf("decode CSL-JSON: %v", err)
	}
	got := make([]string, 0, len(entries))
	for _, entry := range entries {
		got = append(got, entry.ID)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ids = %v, want %v", got, want)
	}
}

// The manuscript cites BETA's key, so BETA must not lose it to an item that
// happens to export the same key.
func TestItemsBibliographyRefusesTakenCitedKey(t *testing.T) {
	isolateCSLTestEnv(t)
	mbSeedCiteKeys(t, map[string]string{"ITEMA": "alpha", "ITEMB": "beta"})
	bibFeed(t, []string{bibRow("ITEMA", "book", ""), `{"key":"ITEMB","data":{"key":"ITEMB","itemType":"book","citationKey":"beta"}}`}, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"key":"ITEMA","bibtex":"\n@book{beta,\n}\n"},{"key":"ITEMB","bibtex":"\n@book{beta,\n}\n"}]`))
	})
	path := filepath.Join(t.TempDir(), "paper.md")
	writeTestFile(t, path, "@alpha @beta\n")
	out, err := runCSLItemsCommand(t, &rootFlags{noCache: true}, []string{"bibliography", "--manuscript", path, "--format", "bibtex"})
	if err == nil || !strings.Contains(err.Error(), "ITEMB") || out.Len() != 0 {
		t.Fatalf("err = %v, output = %q; want an error naming ITEMB and no output", err, out.String())
	}
}

func TestItemsBibliographyRenamesRepeatedEntryKeys(t *testing.T) {
	isolateCSLTestEnv(t)
	mbSeedCiteKeys(t, map[string]string{"ITEMA": "alpha", "ITEMB": "beta"})
	bibFeed(t, []string{bibRow("ITEMA", "book", ""), bibRow("ITEMB", "book", "")}, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"key":"ITEMA","bibtex":"\n@book{doe_t_2020,\n}\n"},{"key":"ITEMB","bibtex":"\n@book{doe_t_2020,\n}\n"}]`))
	})
	path := filepath.Join(t.TempDir(), "paper.md")
	writeTestFile(t, path, "@alpha @beta\n")
	out, err := runCSLItemsCommand(t, &rootFlags{noCache: true}, []string{"bibliography", "--manuscript", path, "--format", "bibtex"})
	if want := "@book{doe_t_2020-1,"; err != nil || !strings.Contains(out.String(), want) || strings.Count(out.String(), "@book{doe_t_2020,") != 1 {
		t.Fatalf("err = %v, output = %q; want one doe_t_2020 and one doe_t_2020-1", err, out.String())
	}
}

func TestRenderCommandsRefuseLocalDataSource(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	useTestServer(t, srv)
	t.Setenv("ZOTERO_API_KEY", "test-key")
	for name, run := range map[string]func(*rootFlags) (*cobra.Command, []string){
		"bibliography": func(f *rootFlags) (*cobra.Command, []string) { return newItemsBibliographyCmd(f), nil },
		"cite":         func(f *rootFlags) (*cobra.Command, []string) { return newItemsCiteCmd(f), []string{"ABCD2345"} },
	} {
		cmd, args := run(&rootFlags{dataSource: "local"})
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs(args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.Execute(); err == nil || ExitCode(err) != 2 {
			t.Errorf("%s: error = %v, want a usage error", name, err)
		}
	}
}
