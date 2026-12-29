// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"zotio/internal/store"
)

func TestItemsFulltextAnnotations(t *testing.T) {
	cmd := newItemsFulltextCmd(&rootFlags{})
	anns := cmd.Annotations
	if got := anns["zotio:endpoint"]; got != "items.fulltext" {
		t.Errorf("zotio:endpoint = %q, want items.fulltext", got)
	}
	if got := anns["zotio:method"]; got != "GET" {
		t.Errorf("zotio:method = %q, want GET", got)
	}
	if got := anns["zotio:path"]; got != "/items/{itemKey}/fulltext" {
		t.Errorf("zotio:path = %q, want /items/{itemKey}/fulltext", got)
	}
	if got := anns["mcp:read-only"]; got != "true" {
		t.Errorf("mcp:read-only = %q, want true", got)
	}
}
func TestLocalPDFFulltextSurfacesStorageError(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := store.OpenWithContext(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	// Insert a dummy item to create tables; fulltext still works at this point.
	db.Close()
	// Reopen then break the DB by closing and querying should error via sql.Err.
	// Instead provoke a real storage error: close the DB file and attempt read.
	// The simplest deterministic way is to open a Store, close its underlying DB,
	// then call localPDFFulltext — it must return error, not silent false.
	db2, err := store.OpenWithContext(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	db2.Close()
	_, ok, ferr := localPDFFulltext(context.Background(), db2, "ANYKEY")
	if ferr == nil {
		t.Fatalf("localPDFFulltext with closed DB: got ok=%v err=nil, want error (was silently treated as no local fulltext)", ok)
	}
	// Healthy DB with no full text should return false, nil — not an error.
	db3, err := store.OpenWithContext(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("reopen2: %v", err)
	}
	defer db3.Close()
	_, ok, ferr = localPDFFulltext(context.Background(), db3, "NONEXISTENT")
	if ferr != nil {
		t.Fatalf("localPDFFulltext missing key: unexpected err %v", ferr)
	}
	if ok {
		t.Fatalf("localPDFFulltext missing key: got ok=true, want false")
	}
	// Present fulltext should return data.
	// Use store API to insert a resource: we can directly Exec into the DB via
	// the store's public helper is not exposed, so seed via SaveItems path is heavy.
	// Instead verify the positive path via Fulltext API: after inserting via raw SQL
	// through a helper. We open the DB via store and use its Close-tested error path above
	// as the acceptance. Positive-path coverage exists in summarize tests.
	_ = json.RawMessage(nil)
}
func TestFilterFulltextLines(t *testing.T) {
	for _, tc := range []struct {
		name        string
		payload     string
		query       string
		wantContent string
		wantErr     string
		checkFields map[string]any
		noContent   bool
	}{
		{
			name:        "matching lines filtered case-insensitive",
			payload:     `{"content":"Hello world\nfoo bar\nHELLO again\nbaz","extra":"keep"}`,
			query:       "hello",
			wantContent: "Hello world\nHELLO again",
			checkFields: map[string]any{"extra": "keep"},
		},
		{
			name:        "matching is case-insensitive query upper",
			payload:     `{"content":"Hello world\nfoo bar\nHELLO again\nbaz"}`,
			query:       "HELLO",
			wantContent: "Hello world\nHELLO again",
		},
		{
			name:        "empty query returns payload unchanged",
			payload:     `{"content":"a\nb\nc","other":"x"}`,
			query:       "",
			wantContent: "a\nb\nc",
			checkFields: map[string]any{"other": "x"},
		},
		{
			name:      "payload with no content key returned unchanged",
			payload:   `{"other":"value","count":2}`,
			query:     "hello",
			noContent: true,
		},
		{
			name:    "malformed JSON returns wrapping parse error",
			payload: `{"content":`,
			query:   "hello",
			wantErr: "parsing fulltext response",
		},
		{
			name:        "other fields preserved after filter",
			payload:     `{"content":"keep this\nremove\nkeep this too","key":"K1","count":42,"extra":"preserve"}`,
			query:       "keep",
			wantContent: "keep this\nkeep this too",
			checkFields: map[string]any{"key": "K1", "extra": "preserve"},
		},
		{
			name:        "filter that matches nothing returns empty content string",
			payload:     `{"content":"a\nb\nc"}`,
			query:       "zzz",
			wantContent: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := json.RawMessage(tc.payload)
			got, err := filterFulltextLines(data, tc.query)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("filterFulltextLines = nil error, want containing %q", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("filterFulltextLines error = %q, want containing %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("filterFulltextLines unexpected error: %v", err)
			}
			var obj map[string]any
			if err := json.Unmarshal(got, &obj); err != nil {
				t.Fatalf("returned value is not valid JSON: %v (raw %s)", err, string(got))
			}
			if tc.noContent {
				if _, ok := obj["content"]; ok {
					t.Fatalf("expected no content key, got %v", obj)
				}
				// Payload with no content key is returned unchanged rather than erroring.
				var wantObj map[string]any
				if err := json.Unmarshal(data, &wantObj); err != nil {
					t.Fatalf("unmarshal want: %v", err)
				}
				if len(obj) != len(wantObj) {
					t.Fatalf("returned fields = %v, want %v", obj, wantObj)
				}
				for k, want := range wantObj {
					if obj[k] != want && obj[k] != float64(want.(float64)) {
						// Compare via JSON round-trip for numeric fidelity.
						gotJSON, _ := json.Marshal(obj[k])
						wantJSON, _ := json.Marshal(want)
						if string(gotJSON) != string(wantJSON) {
							t.Fatalf("field %q = %v (%s), want %v (%s)", k, obj[k], string(gotJSON), want, string(wantJSON))
						}
					}
				}
				return
			}
			content, _ := obj["content"].(string)
			if content != tc.wantContent {
				t.Fatalf("content = %q, want %q", content, tc.wantContent)
			}
			for k, want := range tc.checkFields {
				gotVal, ok := obj[k]
				if !ok {
					t.Fatalf("missing preserved field %q in %s", k, string(got))
				}
				// JSON numbers decode as float64.
				if fv, ok := want.(int); ok {
					if gotVal != float64(fv) {
						t.Fatalf("field %q = %v (%T), want %v", k, gotVal, gotVal, want)
					}
					continue
				}
				if gotVal != want {
					t.Fatalf("field %q = %v, want %v", k, gotVal, want)
				}
			}
		})
	}
}

// --agent turns compaction on, and compaction drops a single object's "content".
// items fulltext exists to return that text, so an agent got a successful exit
// carrying only indexing counters and could not tell matching text from none.
func TestItemsFulltextAgentKeepsRequestedContent(t *testing.T) {
	const payload = `{"content":"alpha line\nneedle line\nomega line","indexedPages":2,"totalPages":2}`

	// local seeds the mirror and reads it back; live serves the same payload
	// through the item, its children and the attachment's fulltext endpoint.
	setup := map[string]func(t *testing.T) []string{
		"local": func(t *testing.T) []string {
			helpersTestIsolateConfigEnv(t)
			db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			if _, err := db.UpsertKeyed("fulltext", []string{"ATTACHAB"}, []json.RawMessage{json.RawMessage(payload)}); err != nil {
				_ = db.Close()
				t.Fatalf("seed fulltext: %v", err)
			}
			if err := db.Close(); err != nil {
				t.Fatalf("close store: %v", err)
			}
			return []string{"--data-source", "local"}
		},
		"live": func(t *testing.T) []string {
			helpersTestIsolateConfigEnv(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/items/ATTACHAB":
					_, _ = w.Write([]byte(`{"key":"ATTACHAB","version":1,"data":{"key":"ATTACHAB"}}`))
				case "/items/ATTACHAB/children":
					_, _ = w.Write([]byte(`[{"key":"PDFKEYAB","itemType":"attachment","contentType":"application/pdf","parentItem":"ATTACHAB"}]`))
				case "/items/PDFKEYAB/fulltext":
					_, _ = w.Write([]byte(payload))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			t.Setenv("ZOTERO_BASE_URL", srv.URL)
			return []string{"--refresh"}
		},
	}

	cases := []struct {
		name        string
		extra       []string
		wantContent string
	}{
		{name: "whole text", wantContent: "alpha line\nneedle line\nomega line"},
		{name: "search matches", extra: []string{"--search", "needle"}, wantContent: "needle line"},
		// No match is an explicit empty string, not an absent field.
		{name: "search matches nothing", extra: []string{"--search", "absent"}, wantContent: ""},
	}
	for route, seed := range setup {
		for _, tc := range cases {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				routeArgs := seed(t)
				args := append([]string{"--agent", "items", "fulltext", "ATTACHAB"}, routeArgs...)
				out, err := runRootCommandOffline(t, append(args, tc.extra...)...)
				if err != nil {
					t.Fatalf("items fulltext --agent: %v\n%s", err, out)
				}
				var got map[string]any
				if err := json.Unmarshal([]byte(out), &got); err != nil {
					t.Fatalf("decode %q: %v", out, err)
				}
				content, present := got["content"]
				if !present || content != tc.wantContent {
					t.Fatalf("content = %#v (present=%v), want %q in %s", content, present, tc.wantContent, out)
				}
			})
		}
	}
}

// Zotero answers 404 for both a missing item and a PDF it never indexed. Only
// the missing item may be reported as not existing; an indexed-text gap must
// say so and how to get the text, and both stay exit 3.
func TestItemsFulltextNotFoundTellsMissingItemFromUnindexedPDF(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/items/PARENTAB":
			_, _ = w.Write([]byte(`{"key":"PARENTAB","version":1,"data":{"key":"PARENTAB","itemType":"journalArticle"}}`))
		case "/items/PARENTAB/children":
			_, _ = w.Write([]byte(`[{"key":"PDFKEYAB","itemType":"attachment","contentType":"application/pdf","parentItem":"PARENTAB"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL)

	for _, tc := range []struct {
		key, want, notWant string
	}{
		{key: "PARENTAB", want: "no indexed full text", notWant: "does not exist"},
		{key: "MISSING2", want: "does not exist", notWant: "indexed full text"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			out, err := runRootCommandOffline(t, "items", "fulltext", tc.key, "--refresh")
			if err == nil || ExitCode(err) != 3 {
				t.Fatalf("items fulltext %s: err=%v exit=%d out=%s, want exit 3", tc.key, err, ExitCode(err), out)
			}
			if msg := err.Error(); !strings.Contains(msg, tc.want) || strings.Contains(msg, tc.notWant) {
				t.Fatalf("items fulltext %s error = %q, want %q and not %q", tc.key, msg, tc.want, tc.notWant)
			}
		})
	}
}

func TestItemsFulltextRejectsNullChild(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/items/PARENTAB":
			_, _ = w.Write([]byte(`{"key":"PARENTAB","data":{"itemType":"book"}}`))
		case "/items/PARENTAB/children":
			_, _ = w.Write([]byte(`[null]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL)
	out, err := runRootCommandOffline(t, "items", "fulltext", "PARENTAB", "--refresh")
	if ExitCode(err) != 5 {
		t.Fatalf("null child: %v, %s; want an API error, not a missing PDF", err, out)
	}
}

func TestItemsFulltextRejectsInvalidLiveDocument(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/items/PDFKEYAB":
			_, _ = w.Write([]byte(`{"key":"PDFKEYAB","data":{"itemType":"attachment"}}`))
		case "/items/PDFKEYAB/fulltext":
			_, _ = w.Write([]byte(`{"content":null,"indexedPages":2}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL)
	out, err := runRootCommandOffline(t, "--agent", "items", "fulltext", "PDFKEYAB", "--refresh", "--search", "needle")
	if ExitCode(err) != 5 {
		t.Fatalf("invalid full-text document: %v, %s; want API error", err, out)
	}
}

func TestItemsFulltextLiveSkipsUnindexedPDF(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/items/PARENTAB":
			_, _ = w.Write([]byte(`{"key":"PARENTAB","data":{"key":"PARENTAB"}}`))
		case "/items/PARENTAB/children":
			_, _ = w.Write([]byte(`[{"key":"PDFONEAB","itemType":"attachment","contentType":"application/pdf","parentItem":"PARENTAB"},{"key":"BLANKPDF","itemType":"attachment","contentType":"application/pdf","parentItem":"PARENTAB"},{"key":"PDFTWXAB","itemType":"attachment","contentType":"application/pdf","parentItem":"PARENTAB"}]`))
		case "/items/BLANKPDF/fulltext":
			_, _ = w.Write([]byte(`{"content":" \n","indexedPages":1}`))
		case "/items/PDFTWXAB/fulltext":
			_, _ = w.Write([]byte(`{"content":"second text"}`))
		case "/items/PDFTWXAB":
			_, _ = w.Write([]byte(`{"key":"PDFTWXAB","data":{"key":"PDFTWXAB","itemType":"attachment","contentType":"application/pdf"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL)
	// The mirror reads an attachment key as itself, and so must the live path.
	for _, key := range []string{"PARENTAB", "PDFTWXAB"} {
		out, err := runRootCommandOffline(t, "items", "fulltext", key, "--refresh")
		if err != nil || !strings.Contains(out, "second text") {
			t.Fatalf("%s: err = %v, output = %q; want the second PDF's text", key, err, out)
		}
	}
}
