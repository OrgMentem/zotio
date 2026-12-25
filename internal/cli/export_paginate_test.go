// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type exportPaginateRequest struct {
	Start int
	Limit int
}

func newExportPaginateTestClient(t *testing.T, total int, requests *[]exportPaginateRequest) *httptest.Server {
	t.Helper()
	items := make([]json.RawMessage, total)
	for i := range items {
		items[i] = json.RawMessage(fmt.Sprintf(`{"key":"K%d","version":%d}`, i+1, i+1))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users/0/items" {
			t.Errorf("unexpected request path %q", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %q", r.Method)
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}

		start, err := strconv.Atoi(r.URL.Query().Get("start"))
		if err != nil {
			t.Errorf("bad start query %q: %v", r.URL.Query().Get("start"), err)
			http.Error(w, "bad start", http.StatusBadRequest)
			return
		}
		limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
		if err != nil {
			t.Errorf("bad limit query %q: %v", r.URL.Query().Get("limit"), err)
			http.Error(w, "bad limit", http.StatusBadRequest)
			return
		}
		*requests = append(*requests, exportPaginateRequest{Start: start, Limit: limit})

		end := start + limit
		if start > len(items) {
			start = len(items)
		}
		if end > len(items) {
			end = len(items)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(items[start:end]); err != nil {
			t.Errorf("encode page: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestResumablePaginatedFetchFullFetch(t *testing.T) {
	var requests []exportPaginateRequest
	srv := newExportPaginateTestClient(t, 250, &requests)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	flags := &rootFlags{}
	c, err := flags.newClient()
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	var got []json.RawMessage
	fetched, err := resumablePaginatedFetch(context.Background(), c, "/items", nil, 100, 0, "", "", func(page []json.RawMessage) error {
		got = append(got, page...)
		return nil
	}, "jsonl", nil)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if fetched != 250 {
		t.Fatalf("fetched = %d, want 250", fetched)
	}
	if len(got) != 250 {
		t.Fatalf("collected = %d, want 250", len(got))
	}
	if len(requests) != 3 {
		t.Fatalf("requests = %+v, want 3 pages", requests)
	}
	want := []exportPaginateRequest{{Start: 0, Limit: 100}, {Start: 100, Limit: 100}, {Start: 200, Limit: 100}}
	for i := range want {
		if requests[i] != want[i] {
			t.Fatalf("request %d = %+v, want %+v", i, requests[i], want[i])
		}
	}

	var first struct {
		Key     string `json:"key"`
		Version int    `json:"version"`
	}
	if err := json.Unmarshal(got[0], &first); err != nil {
		t.Fatalf("decode first item: %v", err)
	}
	if first.Key != "K1" || first.Version != 1 {
		t.Fatalf("first item = %+v, want K1/version 1", first)
	}
}

func TestResumablePaginatedFetchResumesFromCheckpoint(t *testing.T) {
	var requests []exportPaginateRequest
	srv := newExportPaginateTestClient(t, 250, &requests)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	flags := &rootFlags{}
	c, err := flags.newClient()
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	checkpointFile := filepath.Join(t.TempDir(), "export.checkpoint.json")
	source := exportReadSource(c, "")
	scope := exportCheckpointScope(source, "/items", map[string]string{"format": "json"}, 100, 0)
	if err := writeExportCheckpoint(checkpointFile, exportCheckpoint{Path: "/items", Scope: scope, Source: source, NextStart: 200, Fetched: 200}); err != nil {
		t.Fatalf("write checkpoint: %v", err)
	}

	var got []json.RawMessage
	fetched, err := resumablePaginatedFetch(context.Background(), c, "/items", map[string]string{"format": "json"}, 100, 0, checkpointFile, "", func(page []json.RawMessage) error {
		got = append(got, page...)
		return nil
	}, "jsonl", nil)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if fetched != 250 {
		t.Fatalf("fetched = %d, want 250", fetched)
	}
	if len(got) != 50 {
		t.Fatalf("collected = %d, want final 50", len(got))
	}
	if len(requests) != 1 {
		t.Fatalf("requests = %+v, want one resumed page", requests)
	}
	if requests[0] != (exportPaginateRequest{Start: 200, Limit: 100}) {
		t.Fatalf("request = %+v, want start 200 limit 100", requests[0])
	}

	cp, ok := readExportCheckpoint(checkpointFile)
	if !ok {
		t.Fatalf("checkpoint not readable after fetch")
	}
	if cp != (exportCheckpoint{Path: "/items", Scope: scope, Source: source, Format: "jsonl", NextStart: 250, Fetched: 250, Done: true}) {
		t.Fatalf("checkpoint = %+v, want done at 250", cp)
	}
	assertFileMode(t, checkpointFile, 0o600)
}

func TestResumablePaginatedFetchRejectsMismatchedCheckpointScope(t *testing.T) {
	var requests []exportPaginateRequest
	srv := newExportPaginateTestClient(t, 250, &requests)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	c, err := (&rootFlags{}).newClient()
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	checkpointFile := filepath.Join(t.TempDir(), "export.checkpoint.json")
	source := exportReadSource(c, "")
	if err := writeExportCheckpoint(checkpointFile, exportCheckpoint{
		Path:      "/items",
		Scope:     exportCheckpointScope(source, "/items", map[string]string{"tag": "old"}, 100, 0),
		Source:    source,
		NextStart: 100,
		Fetched:   100,
	}); err != nil {
		t.Fatalf("write checkpoint: %v", err)
	}

	_, err = resumablePaginatedFetch(context.Background(), c, "/items", map[string]string{"tag": "new"}, 100, 0, checkpointFile, "", func([]json.RawMessage) error {
		return nil
	}, "jsonl", nil)
	if err == nil || !strings.Contains(err.Error(), "checkpoint scope does not match") {
		t.Fatalf("fetch error = %v, want scope mismatch", err)
	}
	if len(requests) != 0 {
		t.Fatalf("requests = %+v, want no request for mismatched checkpoint", requests)
	}
}

func TestReadExportCheckpointMissingFile(t *testing.T) {
	if cp, ok := readExportCheckpoint(filepath.Join(t.TempDir(), "missing.json")); ok {
		t.Fatalf("readExportCheckpoint returned ok=true with %+v for missing file", cp)
	}
}

// A torn checkpoint (kill during the previous write) must read back as
// present-but-unreadable, never as absent: resume callers that collapse both
// to "no checkpoint" silently truncate the committed export data.
func TestReadExportCheckpointStatusDistinguishesCorrupt(t *testing.T) {
	dir := t.TempDir()
	if _, exists, err := readExportCheckpointStatus(filepath.Join(dir, "missing.json")); err != nil || exists {
		t.Fatalf("missing checkpoint status = (exists=%v, err=%v), want absent without error", exists, err)
	}
	corrupt := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corrupt, []byte(`{"path":"/items","next_start":`), 0o600); err != nil {
		t.Fatalf("seed corrupt checkpoint: %v", err)
	}
	if _, exists, err := readExportCheckpointStatus(corrupt); err == nil || !exists {
		t.Fatalf("corrupt checkpoint status = (exists=%v, err=%v), want present with error", exists, err)
	}
	if _, ok := readExportCheckpoint(corrupt); ok {
		t.Fatal("legacy reader reports a torn checkpoint as readable")
	}
}

// Checkpoint publication must be atomic: a crash mid-write leaves the previous
// checkpoint or nothing observable, never a torn file, and no temp files.
func TestWriteExportCheckpointPublishesAtomically(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "export.checkpoint.json")
	want := exportCheckpoint{Path: "/items", NextStart: 5, Fetched: 5}
	if err := writeExportCheckpoint(file, want); err != nil {
		t.Fatalf("write checkpoint: %v", err)
	}
	got, ok := readExportCheckpoint(file)
	if !ok || got.NextStart != 5 || got.Fetched != 5 {
		t.Fatalf("checkpoint = %+v, readable=%v; want the published record", got, ok)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read checkpoint dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("temporary checkpoint left behind: %s", entry.Name())
		}
	}
	assertFileMode(t, file, 0o600)
}

// Zotero 7 to 9 keep the library version and the count across a local edit, so
// a record that moves between pages shows only as a repeated key.
func TestResumablePaginatedFetchRefusesARepeatedKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		if start > 0 {
			start-- // the moved record pushed one boundary record onto this page
		}
		rows := make([]string, 0, 100)
		for i := start; i < start+100 && i < 150; i++ {
			rows = append(rows, fmt.Sprintf(`{"key":"K%d"}`, i))
		}
		w.Header().Set("Last-Modified-Version", "7")
		_, _ = fmt.Fprintf(w, "[%s]", strings.Join(rows, ","))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	c, err := (&rootFlags{}).newClient()
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	_, err = resumablePaginatedFetch(context.Background(), c, "/items", nil, 100, 0, "", "", func([]json.RawMessage) error { return nil }, "jsonl", nil)
	if ExitCode(err) != 9 || !strings.Contains(err.Error(), "repeats K99") {
		t.Fatalf("error = %v (exit %d), want a repeated-key refusal", err, ExitCode(err))
	}
}

// Web tag listings report Total-Results 0 (ADR 0010).
func TestExportTagsWalksPastZeroTotal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Total-Results", "0")
		w.Header().Set("Last-Modified-Version", "5")
		if r.URL.Query().Get("start") == "0" {
			_, _ = w.Write([]byte(`[{"tag":"alpha"},{"tag":"beta"}]`))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	useTestServer(t, srv)

	cmd := newExportCmd(&rootFlags{})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"tags"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("export tags: %v", err)
	}
	if got, want := out.String(), "{\"tag\":\"alpha\"}\n{\"tag\":\"beta\"}\n"; got != want {
		t.Fatalf("export tags = %q, want %q", got, want)
	}
}
