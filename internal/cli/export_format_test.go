// Copyright 2026 OrgMentem. Licensed under MIT.

package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// An unknown --format is a usage error raised before any request, so a typo
// costs no API traffic and never falls through to JSON output.
func TestExportRejectsUnknownFormatBeforeFetching(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"key":"K1"}]`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	cmd := newExportCmd(&rootFlags{asJSON: true})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"items", "--format", "bogus"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("export --format bogus succeeded, want a usage error")
	}
	if ExitCode(err) != 2 {
		t.Errorf("ExitCode(%v) = %d, want 2", err, ExitCode(err))
	}
	for _, want := range []string{"bogus", "jsonl", "json"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("server received %d requests, want 0", n)
	}
	if out.Len() != 0 {
		t.Errorf("stdout = %q, want empty", out.String())
	}
}

func TestWriteExportRejectsNullResource(t *testing.T) {
	for _, format := range []string{"json", "jsonl"} {
		var out bytes.Buffer
		if _, err := writeExport(&out, format, []byte("null\n"), 0); err == nil || out.Len() != 0 {
			t.Fatalf("%s exported a missing resource: %q, err=%v", format, out.String(), err)
		}
	}
}

func TestExportLimitBoundsOversizedPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"key":"K1"},{"key":"K2"}]`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	cmd := newExportCmd(&rootFlags{dataSource: "live", noCache: true})
	cmd.SetArgs([]string{"items", "--limit", "1"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.Execute(); err != nil || out.String() != "{\"key\":\"K1\"}\n" {
		t.Fatalf("limited export = %q, err=%v", out.String(), err)
	}
}

func TestWriteExportJSONPreservesLargeNumbersAndLimit(t *testing.T) {
	var out bytes.Buffer
	count, err := writeExport(&out, "json", []byte(`[{"id":9007199254740993},{"id":2}]`), 1)
	if err != nil || count != 1 || !strings.Contains(out.String(), "9007199254740993") || strings.Contains(out.String(), `"id": 2`) {
		t.Fatalf("JSON export: count=%d output=%q err=%v", count, out.String(), err)
	}
}

// JSONL is one compact JSON object per line. The Zotero APIs return records
// pretty-printed, and writing them as returned made one record span dozens of
// lines, so a line reader could not parse the export.
func TestWriteExportJSONLWritesOneCompactObjectPerLine(t *testing.T) {
	data := []byte("[\n  {\n    \"key\": \"K1\",\n    \"data\": {\"title\": \"A\"}\n  },\n  {\n    \"key\": \"K2\"\n  }\n]")
	var out bytes.Buffer
	count, err := writeExport(&out, "jsonl", data, 0)
	if err != nil {
		t.Fatalf("writeExport: %v", err)
	}
	want := "{\"key\":\"K1\",\"data\":{\"title\":\"A\"}}\n{\"key\":\"K2\"}\n"
	if count != 2 || out.String() != want {
		t.Fatalf("writeExport = %d records, %q; want 2 records, %q", count, out.String(), want)
	}
}
