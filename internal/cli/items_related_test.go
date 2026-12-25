// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"zotio/internal/store"
)

func seedItemsRelatedStore(t *testing.T, items []json.RawMessage) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()

	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	for _, resource := range []string{"items", "collections"} {
		if err := db.SaveSyncState(resource, "", 1); err != nil {
			t.Fatalf("seed %s checkpoint: %v", resource, err)
		}
	}
}

func runItemsRelatedJSON(t *testing.T, key string) itemRelatedReport {
	t.Helper()
	flags := &rootFlags{asJSON: true}
	cmd := newItemsCmd(flags)
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetArgs([]string{"related", key})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("items related %s: %v; stdout=%s", key, err, out.String())
	}
	var report itemRelatedReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode related JSON %q: %v", out.String(), err)
	}
	return report
}

func TestItemsRelatedJSONReportsOutgoingExternalAndIncomingEdges(t *testing.T) {
	const externalURI = "https://zotero.org/users/123/items/EXT999"
	seedItemsRelatedStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"K0","version":1,"data":{"key":"K0","itemType":"journalArticle","title":"Source Paper","relations":{"dc:relation":"https://zotero.org/users/123/items/K1"}}}`),
		json.RawMessage(`{"key":"K1","version":2,"data":{"key":"K1","itemType":"journalArticle","title":"Central Paper","relations":{"dc:relation":"https://zotero.org/users/123/items/K2","owl:sameAs":"` + externalURI + `"}}}`),
		json.RawMessage(`{"key":"K2","version":3,"data":{"key":"K2","itemType":"journalArticle","title":"Target Paper"}}`),
	})

	report := runItemsRelatedJSON(t, "K1")
	if report.Key != "K1" || report.Truncated {
		t.Fatalf("report key/truncated = %q/%v, want K1/false", report.Key, report.Truncated)
	}
	if len(report.Related) != 3 {
		t.Fatalf("related edge count = %d, want 3: %#v", len(report.Related), report.Related)
	}

	outgoingK2 := report.Related[0]
	if outgoingK2.Direction != "outgoing" || outgoingK2.Predicate != "dc:relation" || outgoingK2.SourceKey != "K1" {
		t.Fatalf("first edge = %#v, want outgoing dc:relation from K1", outgoingK2)
	}
	if outgoingK2.TargetKey != "K2" || !outgoingK2.TargetPresent || outgoingK2.Title != "Target Paper" || outgoingK2.ItemType != "journalArticle" {
		t.Fatalf("outgoing K2 hydration = %#v, want present K2 with title/type", outgoingK2)
	}

	external := report.Related[1]
	if external.Direction != "outgoing" || external.Predicate != "owl:sameAs" || external.SourceKey != "K1" {
		t.Fatalf("second edge = %#v, want outgoing owl:sameAs from K1", external)
	}
	if external.TargetPresent || external.TargetKey != "" || external.TargetURI != externalURI || external.Title != "" {
		t.Fatalf("external edge = %#v, want absent target preserving URI %q", external, externalURI)
	}

	incoming := report.Related[2]
	if incoming.Direction != "incoming" || incoming.Predicate != "dc:relation" || incoming.SourceKey != "K0" {
		t.Fatalf("third edge = %#v, want incoming dc:relation from K0", incoming)
	}
	if incoming.TargetKey != "K1" || !incoming.TargetPresent || incoming.TargetURI != "https://zotero.org/users/123/items/K1" {
		t.Fatalf("incoming target = %#v, want present K1 target", incoming)
	}
	if incoming.Title != "Source Paper" || incoming.ItemType != "journalArticle" {
		t.Fatalf("incoming source summary = title %q type %q, want Source Paper/journalArticle", incoming.Title, incoming.ItemType)
	}

	mcpJSON, err := mustResolveMCPLibrary(t).ItemRelatedJSON(context.Background(), "K1")
	if err != nil {
		t.Fatalf("ItemRelatedJSON: %v", err)
	}
	var mcpReport itemRelatedReport
	if err := json.Unmarshal(mcpJSON, &mcpReport); err != nil {
		t.Fatalf("decode MCP related JSON %q: %v", string(mcpJSON), err)
	}
	if len(mcpReport.Related) != len(report.Related) || mcpReport.Related[0].TargetKey != "K2" || mcpReport.Related[2].SourceKey != "K0" {
		t.Fatalf("MCP related report = %#v, want same related graph as CLI", mcpReport)
	}
}

func TestParseZoteroItemURILibraryAndKeyAndPredicatePreservation(t *testing.T) {
	cases := []struct {
		name string
		uri  string
		want zoteroItemRef
	}{
		{name: "https user item", uri: "https://zotero.org/users/123/items/USERKEY", want: zoteroItemRef{"users/123", "USERKEY"}},
		{name: "http group item", uri: "http://zotero.org/groups/987/items/GROUPKEY", want: zoteroItemRef{"groups/987", "GROUPKEY"}},
		{name: "trailing slash", uri: "https://zotero.org/users/123/items/TRAIL/", want: zoteroItemRef{"users/123", "TRAIL"}},
		{name: "leading zeros name one group", uri: "http://zotero.org/groups/0987/items/GROUPKEY", want: zoteroItemRef{"groups/987", "GROUPKEY"}},
		{name: "my publications needs its form", uri: "http://zotero.org/users/123/publications/items/PUBKEY"},
		{name: "www host needs its form", uri: "http://www.zotero.org/users/123/items/USERKEY"},
		{name: "encoded whitespace stays in the key", uri: "http://zotero.org/users/123/items/ABCD2345%20", want: zoteroItemRef{"users/123", "ABCD2345 "}},
		{name: "never-synced personal library", uri: "http://zotero.org/users/local/abCD12/items/LOCALKEY", want: zoteroItemRef{"users/local/abCD12", "LOCALKEY"}},
		{name: "group zero", uri: "http://zotero.org/groups/0/items/GROUPKEY"},
		{name: "non zotero host", uri: "https://example.org/users/123/items/NOPE"},
		{name: "missing item segment", uri: "https://zotero.org/users/123/collections/COLL"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseZoteroItemURI(tt.uri)
			if got != tt.want || ok != (tt.want != zoteroItemRef{}) {
				t.Fatalf("parseZoteroItemURI(%q) = %#v, %v; want %#v", tt.uri, got, ok, tt.want)
			}
		})
	}

	const predicate = "dc:relation:with:colons"
	const nonZoteroURI = "https://example.org/users/123/items/NOPE"
	edges, err := outgoingRelationEdges(json.RawMessage(`{"key":"SRC","data":{"relations":{"`+predicate+`":"`+nonZoteroURI+`"}}}`), "SRC", "users/123")
	if err != nil {
		t.Fatalf("outgoingRelationEdges: %v", err)
	}
	if len(edges) != 1 {
		t.Fatalf("edges = %d, want 1: %#v", len(edges), edges)
	}
	if edges[0].Predicate != predicate || edges[0].TargetURI != nonZoteroURI || edges[0].parsedTargetKey != "" || edges[0].TargetLibrary != "" || edges[0].CrossLibrary {
		t.Fatalf("edge = %#v, want predicate key with colons and preserved non-Zotero URI without parsed key or library", edges[0])
	}
}

// A relation URI names a library as well as a key. In a group, a relation to
// KEY in the personal library or in another group is another item than KEY in
// the group: it is shown with its library and never looked up here.
func TestOutgoingRelationEdgesInGroupKeepForeignLibraries(t *testing.T) {
	raw := json.RawMessage(`{"key":"SRC","library":{"type":"group","id":12},"data":{"relations":{"dc:relation":["http://zotero.org/groups/12/items/SAMEKEY2","http://zotero.org/users/7/items/SAMEKEY2","http://zotero.org/groups/13/items/SAMEKEY2"]}}}`)
	edges, err := outgoingRelationEdges(raw, "SRC", itemRelationLibrary(raw, ""))
	if err != nil {
		t.Fatalf("outgoingRelationEdges: %v", err)
	}
	want := []struct {
		library string
		cross   bool
	}{{"groups/12", false}, {"users/7", true}, {"groups/13", true}}
	if len(edges) != len(want) {
		t.Fatalf("edges = %#v, want %d", edges, len(want))
	}
	for i, w := range want {
		e := edges[i]
		local := ""
		if !w.cross {
			local = "SAMEKEY2"
		}
		if e.TargetLibrary != w.library || e.CrossLibrary != w.cross || e.parsedTargetKey != local || e.relatedKey != local || itemRelationDisplayKey(e) != "SAMEKEY2" {
			t.Fatalf("edge[%d] = %#v, want library %s cross=%v local key %q", i, e, w.library, w.cross, local)
		}
	}
	// The group selector stands in for a row that does not name its library.
	if got := itemRelationLibrary(json.RawMessage(`{"key":"SRC"}`), "012"); got != "groups/12" {
		t.Fatalf("itemRelationLibrary without a library member in group 012 = %q, want groups/12", got)
	}
}

func TestItemsRelatedCrossLibraryTargetNeverResolvesToSameKeyHere(t *testing.T) {
	const groupURI = "http://zotero.org/groups/12/items/SAMEKEY2"
	// Another person's personal library, seen from a known personal ID.
	const otherUserURI = "http://zotero.org/users/5847066/items/SAMEKEY2"
	seedItemsRelatedStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"SRCKEY22","version":1,"library":{"type":"user","id":22893465},"data":{"key":"SRCKEY22","itemType":"journalArticle","title":"Source","relations":{"dc:relation":["http://zotero.org/users/22893465/items/LOCALKY2","` + groupURI + `","` + otherUserURI + `"]}}}`),
		json.RawMessage(`{"key":"LOCALKY2","version":1,"library":{"type":"user","id":22893465},"data":{"key":"LOCALKY2","itemType":"book","title":"Local Target"}}`),
		json.RawMessage(`{"key":"SAMEKEY2","version":1,"library":{"type":"user","id":22893465},"data":{"key":"SAMEKEY2","itemType":"book","title":"Unrelated Personal Item"}}`),
		json.RawMessage(`{"key":"OTHERSR2","version":1,"library":{"type":"user","id":22893465},"data":{"key":"OTHERSR2","itemType":"book","title":"Other","relations":{"dc:relation":"` + otherUserURI + `"}}}`),
	})

	check := func(t *testing.T, report itemRelatedReport) {
		t.Helper()
		if len(report.Related) != 3 {
			t.Fatalf("related = %#v, want the local and the two foreign outgoing edges only", report.Related)
		}
		local := report.Related[0]
		if local.TargetKey != "LOCALKY2" || !local.TargetPresent || local.CrossLibrary || local.TargetLibrary != "users/22893465" || local.Title != "Local Target" {
			t.Fatalf("local edge = %#v, want present LOCALKY2 in users/22893465", local)
		}
		for i, w := range []struct{ uri, library string }{{groupURI, "groups/12"}, {otherUserURI, "users/5847066"}} {
			foreign := report.Related[i+1]
			if foreign.TargetURI != w.uri || foreign.TargetLibrary != w.library || !foreign.CrossLibrary ||
				foreign.TargetPresent || foreign.TargetKey != "" || foreign.Title != "" || foreign.ItemType != "" {
				t.Fatalf("foreign edge = %#v, want %s target kept verbatim and not resolved to the personal SAMEKEY2", foreign, w.library)
			}
		}
	}
	check(t, runItemsRelatedJSON(t, "SRCKEY22"))

	mcpJSON, err := mustResolveMCPLibrary(t).ItemRelatedJSON(context.Background(), "SRCKEY22")
	if err != nil {
		t.Fatalf("ItemRelatedJSON: %v", err)
	}
	var mcpReport itemRelatedReport
	if err := json.Unmarshal(mcpJSON, &mcpReport); err != nil {
		t.Fatalf("decode MCP related JSON %q: %v", string(mcpJSON), err)
	}
	check(t, mcpReport)

	// Neither foreign relation names the personal SAMEKEY2, so it has no
	// incoming edge.
	if same := runItemsRelatedJSON(t, "SAMEKEY2"); len(same.Related) != 0 {
		t.Fatalf("SAMEKEY2 related = %#v, want no edges from relations into other libraries", same.Related)
	}
}

func TestItemsRelatedTruncatesIncomingEdgesAtGraphNodeCap(t *testing.T) {
	items := make([]json.RawMessage, 0, graphNodeCap+2)
	items = append(items, json.RawMessage(`{"key":"K1","version":1,"data":{"key":"K1","itemType":"journalArticle","title":"Central"}}`))
	for i := range graphNodeCap + 1 {
		items = append(items, json.RawMessage(fmt.Sprintf(`{"key":"S%03d","version":1,"data":{"key":"S%03d","itemType":"journalArticle","title":"Source %03d","relations":{"dc:relation":"https://zotero.org/users/1/items/K1"}}}`, i, i, i)))
	}
	seedItemsRelatedStore(t, items)

	report := runItemsRelatedJSON(t, "K1")
	if len(report.Related) != graphNodeCap {
		t.Fatalf("related count = %d, want graphNodeCap %d", len(report.Related), graphNodeCap)
	}
	if !report.Truncated {
		t.Fatal("truncated = false, want true after graphNodeCap+1 incoming edges")
	}
	for i, edge := range report.Related {
		if edge.Direction != "incoming" || edge.TargetKey != "K1" || !edge.TargetPresent {
			t.Fatalf("edge[%d] = %#v, want incoming present K1 edge", i, edge)
		}
	}
}

func TestItemsRelatedNotFoundExitsThree(t *testing.T) {
	seedItemsRelatedStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"K1","version":1,"data":{"key":"K1","itemType":"journalArticle","title":"Present"}}`),
	})

	flags := &rootFlags{asJSON: true}
	cmd := newItemsCmd(flags)
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetArgs([]string{"related", "MISSING"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if ExitCode(err) != 3 {
		t.Fatalf("items related missing exit = %d (err=%v), want 3", ExitCode(err), err)
	}
	if out.Len() != 0 {
		t.Fatalf("items related missing printed %q on stdout, want nothing", out.String())
	}

	if _, err := mustResolveMCPLibrary(t).ItemRelatedJSON(context.Background(), "MISSING"); ExitCode(err) != 3 {
		t.Fatalf("ItemRelatedJSON missing exit = %d (err=%v), want 3", ExitCode(err), err)
	}
}

func TestItemsRelatedRelationArrayProducesOneEdgePerURI(t *testing.T) {
	seedItemsRelatedStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"ARR","version":1,"data":{"key":"ARR","itemType":"journalArticle","title":"Array Source","relations":{"dc:relation":["https://zotero.org/users/123/items/K2","https://zotero.org/users/123/items/K3"]}}}`),
		json.RawMessage(`{"key":"K2","version":2,"data":{"key":"K2","itemType":"journalArticle","title":"Target Two"}}`),
		json.RawMessage(`{"key":"K3","version":3,"data":{"key":"K3","itemType":"book","title":"Target Three"}}`),
	})

	report := runItemsRelatedJSON(t, "ARR")
	if len(report.Related) != 2 {
		t.Fatalf("related edge count = %d, want one edge per array URI: %#v", len(report.Related), report.Related)
	}
	want := map[string]string{"K2": "Target Two", "K3": "Target Three"}
	for _, edge := range report.Related {
		if edge.Direction != "outgoing" || edge.Predicate != "dc:relation" || edge.SourceKey != "ARR" || !edge.TargetPresent {
			t.Fatalf("array edge = %#v, want outgoing present dc:relation from ARR", edge)
		}
		if want[edge.TargetKey] != edge.Title {
			t.Fatalf("array edge = %#v, want hydrated target/title in %v", edge, want)
		}
		delete(want, edge.TargetKey)
	}
	if len(want) != 0 {
		t.Fatalf("missing expected array target(s): %v", want)
	}
}

// Only DIRECTION and the LIBRARY words are zotio's own. The predicate is a key
// of the item's own relations object, the key is percent-decoded out of a
// target URI, and the title is the stored title at the other end, so the
// related table must render all three as inert data. The hostile key here is
// not hand-written: it comes back from parseZoteroItemURI, which is where
// "%09" and "%0A" in a URI turn into a real tab and a real newline.
func TestPrintItemRelatedReportRendersHostileLibraryTextAsInertData(t *testing.T) {
	ref, _ := parseZoteroItemURI("https://zotero.org/users/123/items/K1%09X%0A==%20FAKE%20HEADING%20==%1b[31m")
	decoded := ref.Key
	if !strings.ContainsAny(decoded, "\t\n\x1b") {
		t.Fatalf("parseZoteroItemURI(%q).Key = %q, want the decoded control bytes this test drives", "…%09…%0A…%1b…", decoded)
	}

	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	report := itemRelatedReport{
		Key: "K1",
		Related: []itemRelationEdge{
			{Direction: "outgoing", Predicate: "dc:relation", TargetKey: "K2", TargetPresent: true, Title: "Target Two"},
			{Direction: "outgoing", Predicate: "dc:relation", uriKey: decoded, TargetLibrary: "groups/9", CrossLibrary: true, Title: hostileLibraryText},
			{Direction: "incoming", Predicate: "owl:sameAs\t== FAKE HEADING ==", SourceKey: "K3\x1b[31m", TargetPresent: true, Title: "Citing\nPaper"},
		},
		Truncated: true,
	}
	if err := printItemRelatedReport(cmd, report); err != nil {
		t.Fatalf("printItemRelatedReport: %v", err)
	}
	body := out.String()
	assertNoTerminalInjection(t, "items related", body)
	assertOneRowPerRecord(t, "items related", body, "DIRECTION", 3)
	if !strings.Contains(body, "Truncated at ") {
		t.Fatalf("the truncation notice is gone:\n%q", body)
	}
}

// The related-item resource reads the source item, scans incoming relations
// and hydrates targets after the store opens; a cancelled request must stop
// there instead of running those queries to completion.
func TestBuildItemRelatedReportHonorsCancelledContext(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"ABCD2345","version":1,"data":{"key":"ABCD2345","itemType":"book","title":"Source"}}`),
	}); err != nil {
		t.Fatalf("seed items: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := buildItemRelatedReport(ctx, localQueryStore{db}, "ABCD2345", "", graphNodeCap); !errors.Is(err, context.Canceled) {
		t.Fatalf("buildItemRelatedReport error = %v, want context.Canceled", err)
	}
}

func TestItemsRelatedAndGraphExcludeTrashedItems(t *testing.T) {
	seedItemsRelatedStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"SRC00001","data":{"key":"SRC00001","itemType":"book","relations":{"dc:relation":"http://zotero.org/users/1/items/GONE0001"}}}`),
		json.RawMessage(`{"key":"GONE0001","data":{"key":"GONE0001","itemType":"book","title":"Trashed","relations":{"dc:relation":"http://zotero.org/users/1/items/SRC00001"}}}`),
		json.RawMessage(`{"key":"NOTE0001","data":{"key":"NOTE0001","itemType":"note","parentItem":"SRC00001","deleted":1}}`),
		json.RawMessage(`{"key":"PDF00001","data":{"key":"PDF00001","itemType":"attachment","parentItem":"SRC00001","deleted":1}}`),
	})
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("items-trash", []json.RawMessage{json.RawMessage(`{"key":"GONE0001","data":{"key":"GONE0001","itemType":"book"}}`)}); err != nil {
		t.Fatalf("seed trash: %v", err)
	}
	if _, _, err := db.UpsertBatch("collections", []json.RawMessage{
		json.RawMessage(`{"key":"COLL1","data":{"key":"COLL1","name":"Root"}}`),
		json.RawMessage(`{"key":"COLL2","data":{"key":"COLL2","name":"Gone","parentCollection":"COLL1","deleted":true}}`),
	}); err != nil {
		t.Fatalf("seed collections: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	report := runItemsRelatedJSON(t, "SRC00001")
	if len(report.Related) != 1 || report.Related[0].Direction != "outgoing" || report.Related[0].TargetPresent || report.Related[0].Title != "" {
		t.Fatalf("related = %+v, want one outgoing edge to an absent target", report.Related)
	}
	_, _, _, err = itemRelatedReportFromLocalStore(context.Background(), "GONE0001", "")
	if err == nil || err.Error() != "item is in trash: GONE0001" {
		t.Fatalf("trashed source error = %v", err)
	}

	library := mustResolveMCPLibrary(t)
	ctx := context.Background()
	for _, read := range []func(context.Context, string) ([]byte, error){library.ItemChildrenJSON, library.ItemAttachmentsJSON, library.ItemContextJSON} {
		if out, err := read(ctx, "PDF00001"); err == nil || !strings.Contains(err.Error(), "item is in trash: PDF00001") {
			t.Errorf("trashed item resource = %s, %v; want an in-trash error", out, err)
		}
	}
	for name, read := range map[string]func(context.Context, string) ([]byte, error){
		"children": library.ItemChildrenJSON, "attachments": library.ItemAttachmentsJSON,
		"context": library.ItemContextJSON, "tree": library.CollectionTreeJSON,
	} {
		key := "SRC00001"
		if name == "tree" {
			key = "COLL1"
		}
		out, err := read(ctx, key)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got struct {
			Children        []any `json:"children"`
			Attachments     []any `json:"attachments"`
			Subcollections  []any `json:"subcollections"`
			ChildCount      int   `json:"child_count"`
			AttachmentCount int   `json:"attachment_count"`
		}
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got.Children)+len(got.Attachments)+len(got.Subcollections)+got.ChildCount+got.AttachmentCount != 0 {
			t.Errorf("%s still lists trashed rows: %s", name, out)
		}
	}
}

func TestItemsRelatedSourceAndOutputFlags(t *testing.T) {
	seedItemsRelatedStore(t, []json.RawMessage{
		json.RawMessage(`{"key":"SRC00001","data":{"key":"SRC00001","itemType":"book","relations":{"dc:relation":"http://zotero.org/users/1/items/TGT00001"}}}`),
	})
	run := func(flags *rootFlags) (string, error) {
		cmd := newItemsRelatedCmd(flags)
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"SRC00001"})
		err := cmd.Execute()
		return out.String(), err
	}
	if _, err := run(&rootFlags{dataSource: "live"}); ExitCode(err) != 2 {
		t.Errorf("--data-source live error = %v, want usage error", err)
	}
	if out, err := run(&rootFlags{quiet: true}); err != nil || out != "" {
		t.Errorf("--quiet = %q, %v; want no output", out, err)
	}
	out, err := run(&rootFlags{csv: true})
	if err != nil {
		t.Fatalf("--csv: %v", err)
	}
	rows, err := csv.NewReader(strings.NewReader(out)).ReadAll()
	if err != nil || len(rows) != 2 || !slices.Contains(rows[0], "target_uri") {
		t.Errorf("--csv = %q (%v), want a header and one edge row", out, err)
	}
}
