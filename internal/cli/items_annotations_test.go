// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestFilterAnnotationItems_ColorNameMatchesHex(t *testing.T) {
	// Store annotations as hex values, as Zotero does.
	items := []map[string]any{
		{"key": "A1", "data": map[string]any{"annotationColor": "#ffd400", "annotationType": "highlight"}}, // yellow
		{"key": "A2", "data": map[string]any{"annotationColor": "#ff6666", "annotationType": "highlight"}}, // red
		{"key": "A3", "data": map[string]any{"annotationColor": "#a28ae5", "annotationType": "note"}},      // purple
	}
	data, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	// --color yellow must match #ffd400
	out, err := filterAnnotationItems(json.RawMessage(data), "yellow", "")
	if err != nil {
		t.Fatalf("filter yellow: %v", err)
	}
	var got []json.RawMessage
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("--color yellow: got %d results, want 1 (should match #ffd400)", len(got))
	}
	if c := jsonStringField(got[0], "annotationColor"); c != "#ffd400" {
		t.Fatalf("matched wrong color: %q", c)
	}

	// --color #ffd400 (raw hex) must still match
	out, err = filterAnnotationItems(json.RawMessage(data), "#ffd400", "")
	if err != nil {
		t.Fatalf("filter #ffd400: %v", err)
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal hex: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("--color #ffd400: got %d, want 1", len(got))
	}

	// --color red must match #ff6666 but not yellow/purple
	out, err = filterAnnotationItems(json.RawMessage(data), "red", "")
	if err != nil {
		t.Fatalf("filter red: %v", err)
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal red: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("--color red: got %d, want 1", len(got))
	}
	if c := jsonStringField(got[0], "annotationColor"); c != "#ff6666" {
		t.Fatalf("red matched wrong: %q", c)
	}

	// case-insensitive name
	out, err = filterAnnotationItems(json.RawMessage(data), "YELLOW", "")
	if err != nil {
		t.Fatalf("filter YELLOW: %v", err)
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal YELLOW: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("--color YELLOW (case-insensitive): got %d, want 1", len(got))
	}

	// case-insensitive hex
	out, err = filterAnnotationItems(json.RawMessage(data), "#FFD400", "")
	if err != nil {
		t.Fatalf("filter #FFD400: %v", err)
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal #FFD400: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("--color #FFD400 (case-insensitive hex): got %d, want 1", len(got))
	}

	// --color yellow must NOT match red or purple
	out, err = filterAnnotationItems(json.RawMessage(data), "yellow", "")
	if err != nil {
		t.Fatalf("filter yellow again: %v", err)
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, raw := range got {
		if c := jsonStringField(raw, "annotationColor"); c == "#ff6666" || c == "#a28ae5" {
			t.Fatalf("--color yellow matched non-yellow %q", c)
		}
	}
}

func TestFilterAnnotationItems_ColorWithWhitespace(t *testing.T) {
	items := []map[string]any{
		{"key": "A1", "data": map[string]any{"annotationColor": "#ffd400"}},
	}
	data, _ := json.Marshal(items)
	out, err := filterAnnotationItems(json.RawMessage(data), "  yellow  ", "")
	if err != nil {
		t.Fatalf("filter: %v", err)
	}
	var got []json.RawMessage
	_ = json.Unmarshal(out, &got)
	if len(got) != 1 {
		t.Fatalf("trimmed yellow: got %d, want 1", len(got))
	}
}

func TestFilterAnnotationItems_AllColors(t *testing.T) {
	cases := []struct{ name, hex string }{
		{"yellow", "#ffd400"},
		{"red", "#ff6666"},
		{"green", "#5fb236"},
		{"blue", "#2ea8e5"},
		{"purple", "#a28ae5"},
		{"orange", "#f19837"},
	}
	for _, tc := range cases {
		items := []map[string]any{
			{"key": "A1", "data": map[string]any{"annotationColor": tc.hex}},
			{"key": "A2", "data": map[string]any{"annotationColor": "#000000"}},
		}
		data, _ := json.Marshal(items)
		out, err := filterAnnotationItems(json.RawMessage(data), tc.name, "")
		if err != nil {
			t.Fatalf("%s filter: %v", tc.name, err)
		}
		var got []json.RawMessage
		_ = json.Unmarshal(out, &got)
		if len(got) != 1 {
			t.Fatalf("%s: got %d, want 1 (hex %s)", tc.name, len(got), tc.hex)
		}
		if c := jsonStringField(got[0], "annotationColor"); c != tc.hex {
			t.Fatalf("%s matched %q, want %q", tc.name, c, tc.hex)
		}
	}
}

// Annotations are children of a paper's attachments, not of the paper, and
// Zotero returns 25 rows per request unless paged.
func TestItemsAnnotationsReadsThroughAttachments(t *testing.T) {
	const total = 30
	annotations := make([]string, 0, total)
	for i := range total {
		key := fmt.Sprintf("ANN%03d", i)
		annotations = append(annotations, `{"key":"`+key+`","data":{"key":"`+key+`","itemType":"annotation","parentItem":"PDFA2345"}}`)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit == 0 {
			limit = 25
		}
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		page := func(rows []string) {
			from := min(start, len(rows))
			_, _ = w.Write([]byte("[" + strings.Join(rows[from:min(from+limit, len(rows))], ",") + "]"))
		}
		switch r.URL.Path {
		case "/users/0/items/PAPR2345":
			_, _ = w.Write([]byte(`{"key":"PAPR2345","data":{"key":"PAPR2345","itemType":"journalArticle"}}`))
		case "/users/0/items/PAPR2345/children":
			if r.URL.Query().Get("itemType") == "annotation" {
				page(nil)
				return
			}
			// If the parent disappears, the desktop can list unrelated
			// attachments, including a standalone PDF without parentItem.
			page([]string{
				`{"key":"SOLO2345","data":{"itemType":"attachment","contentType":"application/pdf"}}`,
				`{"key":"PDFB2345","data":{"itemType":"attachment","contentType":"application/pdf","parentItem":"PAPB2345"}}`,
				`{"key":"PDFA2345","data":{"key":"PDFA2345","itemType":"attachment","contentType":"application/pdf","parentItem":"PAPR2345"}}`,
			})
		case "/users/0/items/PDFA2345/children":
			if r.URL.Query().Get("itemType") != "annotation" {
				page(nil)
				return
			}
			page(append(annotations, `{"key":"ANNOTHER","data":{"itemType":"annotation","parentItem":"PDFB2345"}}`))
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	cmd := newItemsAnnotationsCmd(&rootFlags{asJSON: true, dataSource: "live", noCache: true})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"PAPR2345"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("items annotations: %v", err)
	}
	env := decodeResultsArrayEnvelope(t, out.Bytes())
	if len(env.Results) != total {
		t.Fatalf("got %d annotations, want %d", len(env.Results), total)
	}
	if data, ok := env.Results[0]["data"].(map[string]any); !ok || data["parentItem"] != "PDFA2345" {
		t.Fatalf("results[0] = %#v, want the raw Zotero item", env.Results[0])
	}
}

// The desktop API returns an attachment's annotations only with
// itemType=annotation, so an attachment key must send nothing else.
func TestItemsAnnotationsOfAnAttachment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/users/0/items/PDFA2345":
			_, _ = w.Write([]byte(`{"key":"PDFA2345","data":{"key":"PDFA2345","itemType":"attachment","contentType":"application/pdf","linkMode":"imported_file"}}`))
		case "/users/0/items/PDFA2345/children":
			if r.URL.Query().Get("itemType") != "annotation" {
				_, _ = w.Write([]byte("[]"))
				return
			}
			_, _ = w.Write([]byte(`[{"key":"ANNA2345","data":{"key":"ANNA2345","itemType":"annotation","parentItem":"PDFA2345"}}]`))
		default:
			t.Errorf("unexpected request %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	cmd := newItemsAnnotationsCmd(&rootFlags{asJSON: true, dataSource: "live", noCache: true})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"PDFA2345"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("items annotations: %v", err)
	}
	if env := decodeResultsArrayEnvelope(t, out.Bytes()); len(env.Results) != 1 {
		t.Fatalf("results = %#v, want the attachment's annotation", env.Results)
	}
}
