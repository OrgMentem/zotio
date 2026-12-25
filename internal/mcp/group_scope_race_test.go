// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"

	"zotio/internal/cli"
	"zotio/internal/mcp/cobratree"
	"zotio/internal/store"
)

func TestMCPNativeReadsKeepStartupProfileLibraryWhileCommandRuns(t *testing.T) {
	defer cli.SnapshotGlobals()()
	home, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ZOTERO_DATA_DIR", dataDir)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(home, "missing.toml"))
	t.Setenv("ZOTIO_DEMO", "")
	t.Setenv("ZOTERO_GROUP", "")
	t.Setenv("ZOTERO_PROFILE", "service")
	t.Setenv("ZOTIO_MCP_SURFACE", "facade")
	if err := os.Mkdir(filepath.Join(home, ".zotio"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".zotio", "profiles.json"), []byte(`{"profiles":{"service":{"name":"service","values":{"group":"11111"}},"command":{"name":"command","values":{"group":"22222"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct{ file, marker string }{
		{"data.db", "Personal"},
		{"data-group-11111.db", "Service"},
		{"data-group-22222.db", "Command"},
	} {
		db, err := store.OpenWithContext(t.Context(), filepath.Join(dataDir, fixture.file))
		if err != nil {
			t.Fatal(err)
		}
		item := fmt.Sprintf(`{"key":"ITEM2345","version":1,"data":{"key":"ITEM2345","itemType":"book","title":"%s scopeprobe"}}`, fixture.marker)
		col := fmt.Sprintf(`{"key":"COLL2345","version":1,"data":{"key":"COLL2345","name":"%s scopeprobe"}}`, fixture.marker)
		if err := db.Upsert("items", "ITEM2345", json.RawMessage(item)); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.Upsert("collections", "COLL2345", json.RawMessage(col)); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.SaveSyncState("collections", "", 1); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}

	library := mustLibrary(t).MCPLibrary
	s := server.NewMCPServer("Zotero", "test", server.WithToolCapabilities(false), server.WithResourceCapabilities(false, true))
	RegisterTools(s, library)
	RegisterResources(s, library)
	started, release := make(chan string, 1), make(chan struct{})
	cobratree.RegisterOrchestration(s, func() *cobra.Command {
		root := cli.RootCmd()
		root.AddCommand(&cobra.Command{Use: "scope-probe", RunE: func(cmd *cobra.Command, _ []string) error {
			group, err := cmd.Flags().GetString("group")
			if err != nil {
				return err
			}
			started <- group
			<-release
			return nil
		}})
		return root
	})
	assertNativeReads := func(phase string) {
		t.Helper()
		result := rpc(t, s, "tools/call", map[string]any{"name": "search", "arguments": map[string]string{"query": "scopeprobe"}})
		if text := rpcToolResultText(t, result); !strings.Contains(text, "Service scopeprobe") {
			t.Errorf("%s: search = %s, want the service library item", phase, text)
		}
		result = rpc(t, s, "resources/read", map[string]string{"uri": "zotero://collections/COLL2345/tree"})
		if text := firstResourceText(t, result); !strings.Contains(text, "Service scopeprobe") {
			t.Errorf("%s: collection tree = %s, want the service library collection", phase, text)
		}
	}
	assertNativeReads("before")

	// A command reloads its profile on invocation. Native reads keep the one
	// selected when the service started, even if the command uses another one.
	t.Setenv("ZOTERO_PROFILE", "command")
	done := make(chan []byte, 1)
	go func() {
		resp := s.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"command_run","arguments":{"name":"scope-probe"}}}`))
		raw, _ := json.Marshal(resp)
		done <- raw
	}()
	released, finished := false, false
	defer func() {
		if !released {
			close(release)
		}
		if !finished {
			<-done
		}
	}()
	select {
	case group := <-started:
		if group != "22222" {
			t.Fatalf("mirrored command group = %q, want 22222", group)
		}
	case raw := <-done:
		finished = true
		t.Fatalf("mirrored command exited before its run hook: %s", raw)
	case <-time.After(time.Second):
		t.Fatal("mirrored command did not reach its run hook")
	}
	assertNativeReads("during")
	close(release)
	released = true
	if raw := <-done; strings.Contains(string(raw), `"error"`) || strings.Contains(string(raw), `"isError":true`) {
		finished = true
		t.Fatalf("mirrored command failed: %s", raw)
	}
	finished = true
	assertNativeReads("after")
}

func TestMCPDemoDryRunKeepsNativeAndMirroredReadsOnServiceLibrary(t *testing.T) {
	defer cli.SnapshotGlobals()()
	home, dataDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ZOTERO_DATA_DIR", dataDir)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(home, "missing.toml"))
	t.Setenv("ZOTIO_DEMO", "")
	t.Setenv("ZOTERO_GROUP", "11111")
	t.Setenv("ZOTERO_PROFILE", "")
	t.Setenv("ZOTIO_MCP_SURFACE", "facade")

	library := mustLibrary(t).MCPLibrary
	demoPath := filepath.Join(dataDir, "demo.db")
	for _, fixture := range []struct{ path, venue string }{
		{library.DBPath(), "Service journal"},
		{demoPath, "Demo journal"},
	} {
		db, err := store.OpenWithContext(t.Context(), fixture.path)
		if err != nil {
			t.Fatal(err)
		}
		item := fmt.Sprintf(`{"key":"ITEM2345","version":1,"data":{"key":"ITEM2345","itemType":"journalArticle","publicationTitle":%q}}`, fixture.venue)
		if err := db.Upsert("items", "ITEM2345", json.RawMessage(item)); err != nil {
			t.Fatal(err)
		}
		if err := db.SaveSyncState("items", "", 1); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}

	s := server.NewMCPServer("Zotero", "test", server.WithToolCapabilities(false))
	RegisterTools(s, library)
	call := func(tool string, args map[string]any) string {
		t.Helper()
		return rpcToolResultText(t, rpc(t, s, "tools/call", map[string]any{"name": tool, "arguments": args}))
	}

	text := call("command_run", map[string]any{"name": "demo", "flags": map[string]any{"dry-run": true}})
	var preview struct {
		DryRun    bool   `json:"dry_run"`
		DBPath    string `json:"db_path"`
		WouldSeed bool   `json:"would_seed"`
	}
	if err := json.Unmarshal([]byte(text), &preview); err != nil || !preview.DryRun || preview.DBPath != demoPath || preview.WouldSeed {
		t.Fatalf("demo preview = %s (%v), want a dry run for the seeded sandbox at %s", text, err, demoPath)
	}

	assertSQLLibraryFrame(t, call("sql", map[string]any{
		"query": `SELECT json_extract(data, '$.data.publicationTitle') AS payload FROM resources WHERE resource_type = 'items'`,
	}), "Service journal")
	text = call("command_run", map[string]any{"name": "library stats"})
	var stats struct {
		TopVenues []struct{ Venue string } `json:"top_venues"`
	}
	if err := json.Unmarshal([]byte(text), &stats); err != nil ||
		len(stats.TopVenues) != 1 || stats.TopVenues[0].Venue != "Service journal" {
		t.Fatalf("mirrored library stats = %s (%v), want the same service journal as native SQL", text, err)
	}
}
