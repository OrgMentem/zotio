// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"zotio/internal/store"
)

type graphCollectionTestNode struct {
	Key            string                    `json:"key"`
	Name           string                    `json:"name"`
	Subcollections []graphCollectionTestNode `json:"subcollections"`
	Truncated      bool                      `json:"truncated"`
}

type graphChildTestNode struct {
	Key         string `json:"key"`
	ItemType    string `json:"item_type"`
	Title       string `json:"title"`
	ContentType string `json:"content_type"`
	LinkMode    string `json:"link_mode"`
}

type graphChildrenTestPayload struct {
	Key       string               `json:"key"`
	Children  []graphChildTestNode `json:"children"`
	Truncated bool                 `json:"truncated"`
}

type graphAttachmentsTestPayload struct {
	Key         string               `json:"key"`
	Attachments []graphChildTestNode `json:"attachments"`
	Truncated   bool                 `json:"truncated"`
}

type graphContextTestPayload struct {
	Key             string   `json:"key"`
	ItemType        string   `json:"item_type"`
	Title           string   `json:"title"`
	Parent          string   `json:"parent"`
	Collections     []string `json:"collections"`
	Tags            []string `json:"tags"`
	ChildCount      int      `json:"child_count"`
	AttachmentCount int      `json:"attachment_count"`
	Truncated       bool     `json:"truncated"`
}

func TestMCPGraphExports(t *testing.T) {
	seedMCPGraphStore(t)

	library := mustResolveMCPLibrary(t)
	treeJSON, err := library.CollectionTreeJSON(context.Background(), "COLL1")
	if err != nil {
		t.Fatalf("CollectionTreeJSON: %v", err)
	}
	var tree graphCollectionTestNode
	if err := json.Unmarshal(treeJSON, &tree); err != nil {
		t.Fatalf("decode collection tree: %v", err)
	}
	if tree.Key != "COLL1" || tree.Name != "Root" {
		t.Fatalf("collection root = %#v, want COLL1 Root", tree)
	}
	if len(tree.Subcollections) != 1 || tree.Subcollections[0].Key != "COLL2" || tree.Subcollections[0].Name != "Child" {
		t.Fatalf("collection children = %#v, want nested COLL2", tree.Subcollections)
	}

	childrenJSON, err := library.ItemChildrenJSON(context.Background(), "P1")
	if err != nil {
		t.Fatalf("ItemChildrenJSON: %v", err)
	}
	var children graphChildrenTestPayload
	if err := json.Unmarshal(childrenJSON, &children); err != nil {
		t.Fatalf("decode item children: %v", err)
	}
	if len(children.Children) != 2 || children.Children[0].Key != "A1" || children.Children[0].ItemType != "attachment" || children.Children[1].Key != "N1" {
		t.Fatalf("item children = %#v, want attachment A1 and note N1", children.Children)
	}

	attachmentsJSON, err := library.ItemAttachmentsJSON(context.Background(), "P1")
	if err != nil {
		t.Fatalf("ItemAttachmentsJSON: %v", err)
	}
	var attachments graphAttachmentsTestPayload
	if err := json.Unmarshal(attachmentsJSON, &attachments); err != nil {
		t.Fatalf("decode item attachments: %v", err)
	}
	if len(attachments.Attachments) != 1 || attachments.Attachments[0].Key != "A1" || attachments.Attachments[0].ContentType != "application/pdf" {
		t.Fatalf("item attachments = %#v, want A1 application/pdf", attachments.Attachments)
	}

	contextJSON, err := library.ItemContextJSON(context.Background(), "P1")
	if err != nil {
		t.Fatalf("ItemContextJSON: %v", err)
	}
	var itemContext graphContextTestPayload
	if err := json.Unmarshal(contextJSON, &itemContext); err != nil {
		t.Fatalf("decode item context: %v", err)
	}
	if itemContext.Key != "P1" || itemContext.Title != "Parent Item" {
		t.Fatalf("item context = %#v, want P1 Parent Item", itemContext)
	}
	if itemContext.AttachmentCount != 1 || itemContext.ChildCount != 2 {
		t.Errorf("attachment_count = %d, child_count = %d; want 1 and 2", itemContext.AttachmentCount, itemContext.ChildCount)
	}
	if !slices.Equal(itemContext.Collections, []string{"COLL1"}) || !slices.Equal(itemContext.Tags, []string{"graph"}) {
		t.Errorf("collections = %v, tags = %v; want COLL1 and graph", itemContext.Collections, itemContext.Tags)
	}
	contextJSON, err = library.ItemContextJSON(context.Background(), "A1")
	if err != nil {
		t.Fatalf("ItemContextJSON(A1): %v", err)
	}
	if err := json.Unmarshal(contextJSON, &itemContext); err != nil || itemContext.Parent != "P1" {
		t.Errorf("attachment context = %s, %v; want parent P1", contextJSON, err)
	}
}

func TestMCPGraphDerivesNoteAndCaseTitles(t *testing.T) {
	seedMCPGraphStore(t)
	lib := mustResolveMCPLibrary(t)
	db, err := store.OpenWithContext(t.Context(), lib.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"CASE","data":{"key":"CASE","itemType":"case","caseName":"A v B"}}`),
		json.RawMessage(`{"key":"NOTE","data":{"key":"NOTE","itemType":"note","parentItem":"CASE","note":"<p>First line</p><p>More</p>"}}`),
	}); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"CASE": "A v B", "NOTE": "First line"} {
		data, err := lib.ItemContextJSON(t.Context(), key)
		var got graphContextTestPayload
		if err != nil || json.Unmarshal(data, &got) != nil || got.Title != want {
			t.Errorf("context %s = %s, %v; want title %q", key, data, err, want)
		}
	}
	data, err := lib.ItemChildrenJSON(t.Context(), "CASE")
	var got graphChildrenTestPayload
	if err != nil || json.Unmarshal(data, &got) != nil || len(got.Children) != 1 || got.Children[0].Title != "First line" {
		t.Errorf("case children = %s, %v; want the note title", data, err)
	}
}

func TestMCPCollectionTreeOnlyMarksAnActualCut(t *testing.T) {
	seedMCPGraphStore(t)
	lib := mustResolveMCPLibrary(t)
	db, err := store.OpenWithContext(t.Context(), lib.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.DB().Exec(`WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i < ?)
		INSERT INTO resources(resource_type, id, data)
		SELECT 'collections', 'SUB' || i, json_object('data', json_object('parentCollection','COLL1','name','Child ' || i)) FROM seq`, graphNodeCap-2); err != nil {
		t.Fatal(err)
	}
	for _, wantCut := range []bool{false, true} {
		if wantCut {
			if err := db.Upsert("collections", "MORE", json.RawMessage(`{"key":"MORE","data":{"key":"MORE","parentCollection":"COLL1","name":"More"}}`)); err != nil {
				t.Fatal(err)
			}
		}
		data, err := lib.CollectionTreeJSON(t.Context(), "COLL1")
		var got graphCollectionTestNode
		if err != nil || json.Unmarshal(data, &got) != nil || got.Truncated != wantCut || len(got.Subcollections) != graphNodeCap-1 {
			t.Fatalf("tree: err=%v children=%d truncated=%v, want truncated=%v", err, len(got.Subcollections), got.Truncated, wantCut)
		}
	}
	if err := db.Upsert("collections", "GONE", json.RawMessage(`{"key":"GONE","data":{"key":"GONE","deleted":true}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.CollectionTreeJSON(t.Context(), "GONE"); ExitCode(err) != 3 || !strings.Contains(err.Error(), "collection GONE") {
		t.Errorf("deleted collection = %v, want collection not found", err)
	}
}

func TestMCPGraphExportHonorsCanceledContext(t *testing.T) {
	seedMCPGraphStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := mustResolveMCPLibrary(t).CollectionTreeJSON(ctx, "COLL1")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CollectionTreeJSON error = %v, want context.Canceled", err)
	}
}

func seedMCPGraphStore(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()

	collections := []json.RawMessage{
		json.RawMessage(`{"key":"COLL1","version":1,"data":{"key":"COLL1","name":"Root"}}`),
		json.RawMessage(`{"key":"COLL2","version":2,"data":{"key":"COLL2","name":"Child","parentCollection":"COLL1"}}`),
	}
	if _, _, err := db.UpsertBatch("collections", collections); err != nil {
		t.Fatalf("seed collections: %v", err)
	}

	items := []json.RawMessage{
		json.RawMessage(`{"key":"N1","version":5,"data":{"key":"N1","itemType":"note","title":"Child Note","parentItem":"P1"}}`),
		json.RawMessage(`{"key":"P1","version":3,"data":{"key":"P1","itemType":"journalArticle","title":"Parent Item","collections":["COLL1"],"tags":[{"tag":"graph"}]}}`),
		json.RawMessage(`{"key":"A1","version":4,"data":{"key":"A1","itemType":"attachment","title":"Attachment PDF","parentItem":"P1","contentType":"application/pdf","linkMode":"imported_file"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	for _, resource := range []string{"items", "collections"} {
		if err := db.SaveSyncState(resource, "", 1); err != nil {
			t.Fatalf("seed %s checkpoint: %v", resource, err)
		}
	}
}

// dropSyncCheckpoints leaves the rows of a store that only cached live reads.
func dropSyncCheckpoints(t *testing.T) {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.DB().Exec(`DELETE FROM sync_state`); err != nil {
		t.Fatal(err)
	}
}

func TestMCPResourcesRefuseMirrorWithoutCompletedPass(t *testing.T) {
	seedMCPGraphStore(t)
	dropSyncCheckpoints(t)
	library := mustResolveMCPLibrary(t)
	for name, read := range map[string]func(context.Context) ([]byte, error){
		"children":    func(ctx context.Context) ([]byte, error) { return library.ItemChildrenJSON(ctx, "P1") },
		"attachments": func(ctx context.Context) ([]byte, error) { return library.ItemAttachmentsJSON(ctx, "P1") },
		"context":     func(ctx context.Context) ([]byte, error) { return library.ItemContextJSON(ctx, "P1") },
		"related":     func(ctx context.Context) ([]byte, error) { return library.ItemRelatedJSON(ctx, "P1") },
		"tree":        func(ctx context.Context) ([]byte, error) { return library.CollectionTreeJSON(ctx, "COLL1") },
	} {
		if out, err := read(t.Context()); ExitCode(err) != 9 {
			t.Errorf("%s = %s, %v; want precondition exit 9", name, out, err)
		}
	}
	data, err := library.FreshnessJSON(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var freshness struct {
		Synced bool `json:"synced"`
	}
	if err := json.Unmarshal(data, &freshness); err != nil || freshness.Synced {
		t.Errorf("freshness = %s, %v; want synced false", data, err)
	}
}
