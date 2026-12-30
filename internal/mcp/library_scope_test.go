// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/server"

	"zotio/internal/cli"
	"zotio/internal/store"
)

// With only a group base URL, the native tools and the mirrored commands read
// the group's mirror. When the configuration then names another library, the
// commands refuse instead of answering for it beside the native tools.
func TestMCPNativeAndMirroredReadsFollowTheBaseURLGroup(t *testing.T) {
	defer cli.SnapshotGlobals()()
	home, dataDir := t.TempDir(), t.TempDir()
	configPath := filepath.Join(home, "config.toml")
	t.Setenv("HOME", home)
	t.Setenv("ZOTERO_DATA_DIR", dataDir)
	t.Setenv("ZOTERO_CONFIG", configPath)
	t.Setenv("ZOTERO_BASE_URL", "")
	t.Setenv("ZOTERO_GROUP", "")
	t.Setenv("ZOTERO_PROFILE", "")
	t.Setenv("ZOTIO_DEMO", "")
	t.Setenv("ZOTIO_MCP_SURFACE", "facade")
	setBase := func(library string) {
		t.Helper()
		if err := os.WriteFile(configPath, []byte("base_url = \"https://api.zotero.org/"+library+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for file, venue := range map[string]string{"data.db": "Personal journal", "data-group-222.db": "Group journal"} {
		db, err := store.OpenWithContext(t.Context(), filepath.Join(dataDir, file))
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Upsert("items", "ITEM2345", json.RawMessage(`{"key":"ITEM2345","version":1,"data":{"key":"ITEM2345","itemType":"journalArticle","publicationTitle":"`+venue+`"}}`)); err != nil {
			t.Fatal(err)
		}
		if err := db.SaveSyncState("items", "", 1); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	// Leave a personal service library for the tests that follow.
	t.Cleanup(func() { cli.ServeMCPLibrary(cli.MCPLibrary{}) })

	start := func() *server.MCPServer {
		s := server.NewMCPServer("Zotero", "test", server.WithToolCapabilities(false))
		RegisterTools(s, mustLibrary(t).MCPLibrary)
		return s
	}
	native := func(s *server.MCPServer) string {
		return rpcToolResultText(t, rpc(t, s, "tools/call", map[string]any{"name": "sql", "arguments": map[string]string{"query": "SELECT json_extract(data, '$.data.publicationTitle') AS venue FROM resources"}}))
	}
	venues := map[string]any{"name": "command_run", "arguments": map[string]any{"name": "items venues"}}
	mirrored := func(s *server.MCPServer) string {
		raw, err := json.Marshal(s.HandleMessage(t.Context(), mustJSON(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": venues})))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}

	setBase("groups/222")
	s := start()
	if n, m := native(s), mirrored(s); !strings.Contains(n, "Group journal") || !strings.Contains(m, "Group journal") {
		t.Fatalf("native = %s\nmirrored = %s; want the group's rows", n, m)
	}
	for _, library := range []string{"groups/333", "users/1"} {
		setBase(library)
		if got := mirrored(s); !strings.Contains(got, "restart the MCP server") || strings.Contains(got, "Personal journal") {
			t.Errorf("command after a change to %s = %s, want a refusal", library, got)
		}
	}
	s = start()
	if got := mirrored(s); !strings.Contains(got, "Personal journal") {
		t.Errorf("command after the restart = %s", got)
	}
	setBase("groups/222")
	if got := mirrored(s); !strings.Contains(got, "restart the MCP server") {
		t.Errorf("command of a personal service after a change to a group = %s, want a refusal", got)
	}
}

func mustJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
