// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"zotio/internal/store"
)

func TestTagsInventoryAggregationAndCollectionScope(t *testing.T) {
	seedLocalQueryPlannerDB(t)
	db, err := store.OpenWithContext(t.Context(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"I1","version":1,"data":{"key":"I1","itemType":"book","collections":["CBCB2222"],"tags":[{"tag":" Atlas ","type":0},{"tag":"Mixed","type":0},{"tag":"Only"},{"tag":"Alpha"},{"tag":" Variant "},{"tag":"Variant"},{"tag":"ParentChild"},{"tag":"   "}]}}`),
		json.RawMessage(`{"key":"I2","version":1,"data":{"key":"I2","itemType":"book","collections":["CBCB2222"],"tags":[{"tag":"Atlas"},{"tag":"Mixed","type":1},{"tag":"Only"},{"tag":"Alpha"}]}}`),
		json.RawMessage(`{"key":"I3","version":1,"data":{"key":"I3","itemType":"book","collections":["CDCD3333"],"tags":[{"tag":"Atlas"},{"tag":"alpha"}]}}`),
		json.RawMessage(`{"key":"I4","version":1,"data":{"key":"I4","itemType":"book","collections":[],"tags":[{"tag":"Mixed","type":0},{"tag":"Ambiguous"}]}}`),
		json.RawMessage(`{"key":"I5","version":1,"data":{"key":"I5","itemType":"book","collections":["CBCB2222","CDCD3333"],"tags":[{"tag":"Linked"},{"tag":"Ambiguous"}]}}`),
		json.RawMessage(`{"key":"A","version":1,"data":{"key":"A","itemType":"journalArticle","title":"Beta","date":"2020","collections":["CBCB2222"],"tags":[{"tag":"ml"}],"creators":[{"lastName":"Zhang"}]}}`),
		json.RawMessage(`{"key":"B","version":1,"data":{"key":"B","itemType":"journalArticle","title":"Alpha","date":"2022","collections":["CBCB2222","CDCD3333"],"tags":[{"tag":"nlp"}]}}`),
		json.RawMessage(`{"key":"CHILD","version":1,"data":{"key":"CHILD","itemType":"attachment","parentItem":"I1","collections":[],"tags":[{"tag":"Ghost"},{"tag":"Atlas"},{"tag":"ParentChild"}]}}`),
	}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, _, err := db.UpsertBatch("collections", []json.RawMessage{
		json.RawMessage(`{"key":"FAKE","version":1,"data":{"key":"FAKE","itemType":"book","collections":["CBCB2222"],"tags":[{"tag":"Atlas"}]}}`),
		json.RawMessage(`{"key":"CBCB2222","version":1,"data":{"key":"CBCB2222","name":"One"}}`),
	}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, collection string
		want             []tagInventoryItem
	}{
		{"all collections", "", []tagInventoryItem{
			{Tag: "Atlas", CollectionCount: 3, LibraryCount: 3, CollectionOnly: true},
			{Tag: "Alpha", CollectionCount: 2, LibraryCount: 2, CollectionOnly: true},
			{Tag: "Ambiguous", CollectionCount: 2, LibraryCount: 2},
			{Tag: "Linked", CollectionCount: 2, LibraryCount: 1, CollectionOnly: true},
			{Tag: "Mixed", CollectionCount: 2, LibraryCount: 3},
			{Tag: "ml", CollectionCount: 2, LibraryCount: 2, CollectionOnly: true},
			{Tag: "nlp", CollectionCount: 2, LibraryCount: 1, CollectionOnly: true},
			{Tag: "Only", CollectionCount: 2, LibraryCount: 2, CollectionOnly: true},
			{Tag: "Variant", CollectionCount: 2, LibraryCount: 1, CollectionOnly: true},
			{Tag: "alpha", CollectionCount: 1, LibraryCount: 1, CollectionOnly: true},
			{Tag: "ParentChild", CollectionCount: 1, LibraryCount: 1, CollectionOnly: true},
		}},
		{"CBCB2222", "CBCB2222", []tagInventoryItem{
			{Tag: "Alpha", CollectionCount: 2, LibraryCount: 2, CollectionOnly: true},
			{Tag: "Atlas", CollectionCount: 2, LibraryCount: 3},
			{Tag: "Mixed", CollectionCount: 2, LibraryCount: 3},
			{Tag: "Only", CollectionCount: 2, LibraryCount: 2, CollectionOnly: true},
			{Tag: "Variant", CollectionCount: 2, LibraryCount: 1, CollectionOnly: true},
			{Tag: "Ambiguous", CollectionCount: 1, LibraryCount: 2},
			{Tag: "Linked", CollectionCount: 1, LibraryCount: 1, CollectionOnly: true},
			{Tag: "ml", CollectionCount: 1, LibraryCount: 2},
			{Tag: "nlp", CollectionCount: 1, LibraryCount: 1, CollectionOnly: true},
			{Tag: "ParentChild", CollectionCount: 1, LibraryCount: 1, CollectionOnly: true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newTagsInventoryCmd(&rootFlags{asJSON: true})
			if tc.collection != "" {
				cmd.SetArgs([]string{"--collection", tc.collection})
			}
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			var env struct {
				Results []tagInventoryItem `json:"results"`
			}
			if err := json.Unmarshal(out.Bytes(), &env); err != nil {
				t.Fatalf("decode inventory %q: %v", out.String(), err)
			}
			got := env.Results
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("inventory = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestTagInventoryOrdersCaseVariantsDeterministically(t *testing.T) {
	var rows []map[string]any
	for _, tag := range []string{"aI", "ai", "AI", "Ai"} {
		rows = append(rows, map[string]any{"item_key": "K", "tag_json": `{"tag":"` + tag + `"}`, "coll_key_json": `"C"`})
	}
	for range 50 {
		var got []string
		for _, row := range buildTagInventory(rows, rows, "") {
			got = append(got, row.Tag)
		}
		if !slices.Equal(got, []string{"AI", "Ai", "aI", "ai"}) {
			t.Fatalf("order = %v, want byte order among case variants", got)
		}
	}
}

// Without --collection the inventory covers the library, so a tag carried only
// by unfiled items appears with no collection use.
func TestTagInventoryListsTagsOfUnfiledItems(t *testing.T) {
	library := []map[string]any{{"item_key": "K", "tag_json": `{"tag":"loose"}`}}
	want := []tagInventoryItem{{Tag: "loose", LibraryCount: 1}}
	if got := buildTagInventory(nil, library, ""); !reflect.DeepEqual(got, want) {
		t.Errorf("unscoped inventory = %+v, want %+v", got, want)
	}
	if got := buildTagInventory(nil, library, "CBCB2222"); len(got) != 0 {
		t.Errorf("scoped inventory = %+v, want none", got)
	}
}
