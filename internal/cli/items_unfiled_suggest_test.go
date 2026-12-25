// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"zotio/internal/store"
)

func seedUnfiledSuggestions(t *testing.T) {
	t.Helper()
	isolateItemsSimilarStore(t)
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var items []json.RawMessage
	addItem := func(key, collection, tag, creator, venue, itemType string) {
		t.Helper()
		collections := []string{}
		if collection != "" {
			collections = append(collections, collection)
		}
		data, err := json.Marshal(map[string]any{
			"key": key, "version": 1,
			"data": map[string]any{
				"key": key, "itemType": itemType, "title": key, "dateAdded": "2026-01-01",
				"collections": collections, "tags": []map[string]string{{"tag": tag}},
				"creators": []map[string]string{{"name": creator}}, "publicationTitle": venue,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, data)
	}
	for i := 1; i <= 3; i++ {
		addItem(fmt.Sprintf("A%d", i), "COLA", "botany", "Ada Leaf", "Plant Review", "journalArticle")
		addItem(fmt.Sprintf("B%d", i), "COLB", "astronomy", "Bea Star", "Space Review", "journalArticle")
	}
	addItem("C1", "COLC", "botany", "Ada Leaf", "Plant Review", "journalArticle")
	addItem("C2", "COLC", "geology", "Geo Rock", "Earth Review", "journalArticle")
	addItem("C3", "COLC", "history", "His Archive", "Past Review", "journalArticle")
	addItem("D1", "DELETED", "botany", "Ada Leaf", "Plant Review", "journalArticle")
	addItem("P1", "PENDING", "botany", "Ada Leaf", "Plant Review", "journalArticle")
	addItem("UAAA2345", "", "botany", "Ada Leaf", "Plant Review", "journalArticle")
	addItem("UB", "", "astronomy", "Bea Star", "Space Review", "book")
	addItem("NONE", "", "chemistry", "Cal Stone", "Chemistry Review", "journalArticle")
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatal(err)
	}
	collections := []json.RawMessage{
		json.RawMessage(`{"key":"COLA","data":{"key":"COLA","name":"Botany"}}`),
		json.RawMessage(`{"key":"COLB","data":{"key":"COLB","name":"Astronomy"}}`),
		json.RawMessage(`{"key":"COLC","data":{"key":"COLC","name":"Mixed"}}`),
		json.RawMessage(`{"key":"PENDING","data":{"key":"PENDING","name":"Pending deletion"}}`),
		json.RawMessage(`{"key":"DELETED","data":{"key":"DELETED","name":"Old Botany","deleted":true}}`),
	}
	if _, _, err := db.UpsertBatch("collections", collections); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec(`INSERT INTO pending_writes (resource_type, id, changes, deleted) VALUES ('collections', 'PENDING', '[]', 1)`); err != nil {
		t.Fatal(err)
	}
}

func runUnfiledSuggestCommand(t *testing.T, args ...string) ([]byte, error) {
	t.Helper()
	cmd := newItemsUnfiledCmd(&rootFlags{asJSON: true})
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetArgs(args)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	return out.Bytes(), err
}

func TestItemsUnfiledSuggestRanksAndExplainsCollections(t *testing.T) {
	seedUnfiledSuggestions(t)
	first, err := runUnfiledSuggestCommand(t, "--suggest")
	if err != nil {
		t.Fatal(err)
	}
	second, err := runUnfiledSuggestCommand(t, "--suggest")
	if err != nil || !bytes.Equal(first, second) {
		t.Fatalf("suggestions changed between runs: %v\n%s\n%s", err, first, second)
	}
	var envelope struct {
		Results []struct {
			Key         string              `json:"key"`
			Suggestions []unfiledSuggestion `json:"suggestions"`
			Action      string              `json:"recommended_action"`
		} `json:"results"`
	}
	if err := json.Unmarshal(first, &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Results) != 3 {
		t.Fatalf("results: %+v", envelope.Results)
	}
	want := map[string]string{"UAAA2345": "COLA", "UB": "COLB"}
	for _, row := range envelope.Results {
		if row.Key == "NONE" {
			if row.Suggestions == nil || len(row.Suggestions) != 0 || row.Action != "" {
				t.Fatalf("unmatched row: %+v", row)
			}
			continue
		}
		if len(row.Suggestions) == 0 || row.Suggestions[0].Collection != want[row.Key] ||
			row.Action != fmt.Sprintf("zotio items move %s --to %s", row.Key, want[row.Key]) {
			t.Fatalf("wrong suggestion for %s: %+v", row.Key, row)
		}
		// UA's tag, creator and venue all occur in COLA and COLC, so each
		// vote is split in two; UB's signals occur only in COLB.
		wantScore := map[string]float64{"UAAA2345": 0.5, "UB": 1}[row.Key]
		if row.Suggestions[0].Score != wantScore || row.Suggestions[0].Name == "" {
			t.Fatalf("score/name for %s: %+v", row.Key, row.Suggestions[0])
		}
		reasons := strings.Join(row.Suggestions[0].Reasons, " | ")
		for _, signal := range []string{"shared tag", "shared creator", "same venue", "matched item"} {
			if !strings.Contains(reasons, signal) {
				t.Errorf("%s reasons %q lack %q", row.Key, reasons, signal)
			}
		}
		if row.Key == "UAAA2345" && (len(row.Suggestions) != 2 ||
			row.Suggestions[1].Collection != "COLC" || row.Suggestions[1].Score != 0.17) {
			t.Fatalf("top-three voting did not discount the one-hit collection: %+v", row)
		}
		for _, suggestion := range row.Suggestions {
			if suggestion.Collection == "DELETED" || suggestion.Collection == "PENDING" {
				t.Fatalf("deleted collection suggested: %+v", row)
			}
		}
	}
	// jq '[.results[] | select(.suggestions[0].collection == "COLA")]'
	// emits a key-bearing array accepted by items move --keys-from -.
	var selected []any
	for _, row := range envelope.Results {
		if len(row.Suggestions) > 0 && row.Suggestions[0].Collection == "COLA" {
			selected = append(selected, row)
		}
	}
	pipe, err := json.Marshal(selected)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := resolveKeys(context.Background(), nil, "-", bytes.NewReader(pipe))
	if err != nil || !reflect.DeepEqual(keys, []string{"UAAA2345"}) {
		t.Fatalf("move --keys-from pipe: %v, %v", keys, err)
	}
}

func TestItemsUnfiledSuggestKeepsBestThreeAmongManyTies(t *testing.T) {
	seedUnfiledSuggestions(t)
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	members := make([]json.RawMessage, 0, 5)
	for i := 1; i <= 5; i++ {
		tag := "botany"
		if i == 5 {
			tag = "unrelated"
		}
		raw, err := json.Marshal(map[string]any{
			"key": fmt.Sprintf("T%d", i),
			"data": map[string]any{
				"key": fmt.Sprintf("T%d", i), "itemType": "journalArticle",
				"title": fmt.Sprintf("Member %d", i), "collections": []string{"COLT"},
				"tags":             []map[string]string{{"tag": tag}},
				"creators":         []map[string]string{{"name": "Ada Leaf"}},
				"publicationTitle": "Plant Review",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		members = append(members, raw)
	}
	if _, _, err := db.UpsertBatch("items", members); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.UpsertBatch("collections", []json.RawMessage{
		json.RawMessage(`{"key":"COLT","data":{"key":"COLT","name":"Many ties"}}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := runUnfiledSuggestCommand(t, "--suggest")
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Results []struct {
			Key         string              `json:"key"`
			Suggestions []unfiledSuggestion `json:"suggestions"`
		} `json:"results"`
	}
	if err := json.Unmarshal(output, &envelope); err != nil {
		t.Fatal(err)
	}
	for _, row := range envelope.Results {
		if row.Key != "UAAA2345" {
			continue
		}
		for _, suggestion := range row.Suggestions {
			if suggestion.Collection != "COLT" {
				continue
			}
			reasons := strings.Join(suggestion.Reasons, " | ")
			// The shared signals now span COLA, COLC and COLT: a third each.
			if suggestion.Score != 0.33 || !strings.Contains(reasons, "matched item T1") ||
				!strings.Contains(reasons, "matched item T2") || !strings.Contains(reasons, "matched item T3") ||
				strings.Contains(reasons, "matched item T4") || strings.Contains(reasons, "matched item T5") {
				t.Fatalf("top three among five members: %+v", suggestion)
			}
			return
		}
		t.Fatalf("COLT not suggested for UA: %+v", row.Suggestions)
	}
	t.Fatal("UA missing from unfiled results")
}

func TestItemsUnfiledSuggestIsOptInAndRespectsFilters(t *testing.T) {
	seedUnfiledSuggestions(t)
	plain, err := runUnfiledSuggestCommand(t)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(plain, []byte(`"suggestions"`)) || bytes.Contains(plain, []byte(`"recommended_action"`)) {
		t.Fatalf("plain output gained suggestion fields: %s", plain)
	}
	filtered, err := runUnfiledSuggestCommand(t, "--suggest", "--item-type", "book", "--limit", "1", "--suggest-limit", "1")
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Results []struct {
			Key         string              `json:"key"`
			Suggestions []unfiledSuggestion `json:"suggestions"`
		} `json:"results"`
	}
	if err := json.Unmarshal(filtered, &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Results) != 1 || envelope.Results[0].Key != "UB" ||
		len(envelope.Results[0].Suggestions) != 1 || envelope.Results[0].Suggestions[0].Collection != "COLB" {
		t.Fatalf("filtered results: %+v", envelope.Results)
	}
	_, err = runUnfiledSuggestCommand(t, "--suggest-limit", "2")
	if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), "--suggest-limit requires --suggest") {
		t.Fatalf("missing usage exit 2: %v", err)
	}
}

func TestItemsUnfiledSuggestNeedsLocalStore(t *testing.T) {
	isolateItemsSimilarStore(t)
	_, err := runUnfiledSuggestCommand(t, "--suggest")
	if err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "synced_store") {
		t.Fatalf("missing local store exit 9: %v", err)
	}
}

// A status tag every reader's inbox carries ("/unread" on 100 filed items in
// 18 collections, measured 2026-09-23) must not file an item by itself. Plain
// Jaccard scored an item sharing only that tag with a member carrying only
// that tag as identical, so a small collection won most of the inbox.
func TestItemsUnfiledSuggestDiscountsTagsSpreadAcrossCollections(t *testing.T) {
	isolateItemsSimilarStore(t)
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	var items, collections []json.RawMessage
	add := func(key, collection string, tags ...string) {
		t.Helper()
		tagObjects := make([]map[string]string, 0, len(tags))
		for _, tag := range tags {
			tagObjects = append(tagObjects, map[string]string{"tag": tag})
		}
		collectionKeys := []string{}
		if collection != "" {
			collectionKeys = append(collectionKeys, collection)
		}
		raw, err := json.Marshal(map[string]any{"key": key, "data": map[string]any{
			"key": key, "itemType": "journalArticle", "title": key,
			"collections": collectionKeys, "tags": tagObjects,
		}})
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, raw)
	}
	// Twelve collections each hold one member tagged only "/unread"; one of
	// them also holds the only "psilocybin" member.
	for i := 0; i < 12; i++ {
		key := fmt.Sprintf("C%02d", i)
		collections = append(collections, json.RawMessage(fmt.Sprintf(`{"key":%q,"data":{"key":%q,"name":%q}}`, key, key, key)))
		add("M"+key, key, "/unread")
	}
	add("TOPIC", "C07", "psilocybin")
	add("UNREAD", "", "/unread")
	add("PSI", "", "psilocybin", "/unread")
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.UpsertBatch("collections", collections); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	suggest := func(args ...string) map[string][]unfiledSuggestion {
		t.Helper()
		out, err := runUnfiledSuggestCommand(t, append([]string{"--suggest"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		var envelope struct {
			Results []struct {
				Key         string              `json:"key"`
				Suggestions []unfiledSuggestion `json:"suggestions"`
			} `json:"results"`
		}
		if err := json.Unmarshal(out, &envelope); err != nil {
			t.Fatal(err)
		}
		got := map[string][]unfiledSuggestion{}
		for _, row := range envelope.Results {
			got[row.Key] = row.Suggestions
		}
		return got
	}
	got := suggest()
	if len(got["UNREAD"]) != 0 {
		t.Errorf("a tag spread over twelve collections filed an item by itself: %+v", got["UNREAD"])
	}
	if len(got["PSI"]) == 0 || got["PSI"][0].Collection != "C07" {
		t.Errorf("a tag confined to one collection must still win: %+v", got["PSI"])
	}
	// The floor, not the ranking, hides the weak match: lowering it shows the
	// split score (0.56/12, rounded) instead of the old perfect 0.56.
	weak := suggest("--suggest-min-score", "0")["UNREAD"]
	if len(weak) == 0 || weak[0].Score != 0.05 {
		t.Errorf("--suggest-min-score 0 = %+v, want the split score 0.05", weak)
	}
}
