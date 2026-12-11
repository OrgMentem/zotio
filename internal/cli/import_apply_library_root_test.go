// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"zotio/internal/connector"
)

// A connector save session without a target files into whatever collection
// Zotero desktop has selected. On 2026-12-06 an apply without --to filed every
// created item into the collection that happened to be open ("Trust in AI
// advice"). The session must name the library root instead.
func TestImportApplyStoredConnectorWithoutDestinationFilesIntoLibraryRoot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var mu sync.Mutex
	var targets []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/connector/getSelectedCollection":
			// Desktop has a collection selected; it must not be the target.
			_, _ = w.Write([]byte(`{"libraryID":1,"id":"C9","name":"Trust in AI advice","targets":[{"id":"L1","name":"My Library","level":0},{"id":"C9","name":"Trust in AI advice","level":1}]}`))
		case "/connector/saveItems":
			w.WriteHeader(http.StatusCreated)
		case "/connector/updateSession":
			var body struct {
				Target string `json:"target"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			targets = append(targets, body.Target)
			mu.Unlock()
			// Stop the run here: filing is what this test observes.
			http.Error(w, "stop after filing", http.StatusBadRequest)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	oldConnector, oldPing := connectorForCreate, connectorPing
	connectorForCreate = func(*rootFlags) (*connector.Client, error) {
		return connector.New(server.URL+"/connector", time.Second), nil
	}
	connectorPing = func(context.Context, *connector.Client) error { return nil }
	t.Cleanup(func() { connectorForCreate, connectorPing = oldConnector, oldPing })
	oldSnapshot := snapshotRecentParents
	snapshotRecentParents = func(context.Context, *rootFlags, time.Time) (map[string]bool, error) { return map[string]bool{}, nil }
	t.Cleanup(func() { snapshotRecentParents = oldSnapshot })

	flags := &rootFlags{asJSON: true, yes: true, via: "connector", timeout: time.Second, maxChanges: -1, configPath: testConfigFile(t, "http://127.0.0.1:23119/api/users/0")}
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))
	manifest := importManifest{SchemaVersion: importManifestSchemaVersion, Entries: []importManifestEntry{{
		Path: path, Action: "create", Status: "resolved", Title: "Paper A", Item: map[string]any{"itemType": "journalArticle", "title": "Paper A"},
	}}}
	cmd := newImportApplyCmd(flags)
	cmd.SetContext(context.Background())
	ops := importApplyOps(cmd, flags, nil, nil, manifest, "stored", false, "")
	if len(ops) != 1 {
		t.Fatalf("ops = %d, want 1", len(ops))
	}
	var sawRoot bool
	for _, change := range ops[0].Changes {
		if change.Field == "collection" && change.Add == importApplyLibraryRoot {
			sawRoot = true
		}
	}
	if !sawRoot {
		t.Fatalf("planned changes = %+v, want the preview to name the library root", ops[0].Changes)
	}
	_, _, _ = ops[0].Apply()
	mu.Lock()
	defer mu.Unlock()
	if len(targets) != 1 || targets[0] != "L1" {
		t.Fatalf("updateSession targets = %v, want [L1] (the library root, not the selected collection)", targets)
	}
}

// The preview names where a create without a collection lands, per route: only
// a stored connector session and a Web create are known to use the root.
func TestImportApplyPreviewNamesTheDestinationTheRouteUses(t *testing.T) {
	manifest := importManifest{SchemaVersion: importManifestSchemaVersion, Entries: []importManifestEntry{{
		Path: "/tmp/paper.pdf", Action: "create", Status: "resolved", Title: "Paper A",
		Item: map[string]any{"itemType": "journalArticle", "title": "Paper A"},
	}}}
	for _, tc := range []struct {
		name, via, attachMode, target, group string
		fetchPDF                             bool
		want                                 string
	}{
		{name: "stored connector", via: "connector", attachMode: "stored", want: importApplyLibraryRoot},
		{name: "web ignores a connector target", via: "web", attachMode: "stored", target: "C9", want: importApplyLibraryRoot},
		// Without a stored file or --fetch-pdf, every create is a Web create.
		{name: "metadata-only create ignores a connector target", via: "connector", attachMode: "none", target: "C9", want: importApplyLibraryRoot},
		{name: "stored connector target", via: "connector", attachMode: "stored", target: "C9", want: "connector target C9"},
		{name: "resolver fetch uses the desktop selection", via: "connector", attachMode: "none", fetchPDF: true, want: importApplyDesktopSelection},
		{name: "group write ignores a connector target", via: "auto", attachMode: "stored", target: "C9", group: "42", want: importApplyLibraryRoot},
		{name: "auto route target is conditional", via: "auto", attachMode: "stored", target: "C9", want: "connector target C9; " + importApplyLibraryRoot + " if the Web API saves it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := &rootFlags{via: tc.via, connectorTarget: tc.target, group: tc.group}
			cmd := newImportApplyCmd(flags)
			cmd.SetContext(context.Background())
			ops := importApplyOps(cmd, flags, nil, nil, manifest, tc.attachMode, tc.fetchPDF, "")
			var got []any
			for _, change := range ops[0].Changes {
				if change.Field == "collection" {
					got = append(got, change.Add)
				}
			}
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("collection changes = %v, want [%s]", got, tc.want)
			}
		})
	}
}
