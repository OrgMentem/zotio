// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/server"

	"zotio/internal/cli"
)

// Every mirrored command runs with --agent injected, so --compact is on for
// each MCP call. Compaction used to strip "content" from the text-payload
// envelope, and command_run "items cite" answered {"format":"bib"} with no
// error. The citation must reach the MCP client.
func TestMCPCommandRunTextPayloadKeepsContent(t *testing.T) {
	defer cli.SnapshotGlobals()()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ZOTERO_DATA_DIR", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(home, "missing.toml"))
	t.Setenv("ZOTERO_API_KEY", "")
	t.Setenv("ZOTERO_GROUP", "")
	t.Setenv("ZOTERO_PROFILE", "")
	t.Setenv("ZOTIO_DEMO", "")
	t.Setenv("ZOTIO_MCP_SURFACE", "facade")

	const citation = `<div class="csl-entry">Doe, J. (2024). Compact Payload Paper.</div>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users/0/items/ABCD2345" || r.URL.Query().Get("format") != "bib" {
			t.Errorf("unexpected request %s", r.URL.String())
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(citation))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	s := server.NewMCPServer("Zotero", "test", server.WithToolCapabilities(false))
	RegisterTools(s, mustLibrary(t).MCPLibrary)
	text := rpcToolResultText(t, rpc(t, s, "tools/call", map[string]any{
		"name":      "command_run",
		"arguments": map[string]any{"name": "items cite", "args": "ABCD2345"},
	}))
	var payload struct {
		Format  string `json:"format"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		t.Fatalf("command_run items cite = %q, want one JSON payload: %v", text, err)
	}
	if payload.Format != "bib" || payload.Content != citation {
		t.Fatalf("command_run items cite = %+v, want format bib and the citation as content", payload)
	}
}
