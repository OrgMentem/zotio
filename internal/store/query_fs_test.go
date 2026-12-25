// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package store

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"
)

// fsSeedRankedFulltext gives three parents PDF text that FTS ranks
// STRONG > MID > WEAK for "needle", plus a parent with blank text and one with
// none.
func fsSeedRankedFulltext(t *testing.T) *Store {
	t.Helper()
	s := queryTestStore(t)
	if _, _, err := s.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"STRONG","data":{"key":"STRONG","itemType":"journalArticle","title":"Strong"}}`),
		json.RawMessage(`{"key":"MID","data":{"key":"MID","itemType":"journalArticle","title":"Mid"}}`),
		json.RawMessage(`{"key":"WEAK","data":{"key":"WEAK","itemType":"journalArticle","title":"Weak"}}`),
		json.RawMessage(`{"key":"BLANK","data":{"key":"BLANK","itemType":"journalArticle","title":"Blank"}}`),
		json.RawMessage(`{"key":"NONE","data":{"key":"NONE","itemType":"journalArticle","title":"None"}}`),
		json.RawMessage(`{"key":"ASTRONG","data":{"key":"ASTRONG","itemType":"attachment","parentItem":"STRONG"}}`),
		json.RawMessage(`{"key":"AMID","data":{"key":"AMID","itemType":"attachment","parentItem":"MID"}}`),
		json.RawMessage(`{"key":"AWEAK","data":{"key":"AWEAK","itemType":"attachment","parentItem":"WEAK"}}`),
		json.RawMessage(`{"key":"ABLANK","data":{"key":"ABLANK","itemType":"attachment","parentItem":"BLANK"}}`),
	}); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	if _, err := s.UpsertKeyed("fulltext", []string{"ASTRONG", "AMID", "AWEAK", "ABLANK"}, []json.RawMessage{
		json.RawMessage(`{"content":"needle needle needle","indexedPages":100,"totalPages":400}`),
		json.RawMessage(`{"content":"needle needle in a slightly longer body of text","totalPages":9}`),
		json.RawMessage(`{"content":"one needle hidden among a much longer passage of unrelated words about methods, sampling, results and discussion"}`),
		json.RawMessage(`{"content":"   "}`),
	}); err != nil {
		t.Fatalf("seed full text: %v", err)
	}
	return s
}

func fsFulltextKeys(t *testing.T, s *Store, q FulltextSearch) string {
	t.Helper()
	got, err := s.SearchFulltextContext(context.Background(), q)
	if err != nil {
		t.Fatalf("SearchFulltextContext(%+v): %v", q, err)
	}
	keys := make([]string, 0, len(got))
	for _, r := range got {
		keys = append(keys, r.ItemKey)
	}
	return strings.Join(keys, ",")
}

func TestFsSearchFulltextParentKeysFilterBeforeLimit(t *testing.T) {
	s := fsSeedRankedFulltext(t)

	if got := fsFulltextKeys(t, s, FulltextSearch{Query: "needle"}); got != "STRONG,MID,WEAK" {
		t.Fatalf("unfiltered = %s, want STRONG,MID,WEAK (fixture rank order)", got)
	}
	if got := fsFulltextKeys(t, s, FulltextSearch{Query: "needle", Limit: 1}); got != "STRONG" {
		t.Fatalf("unfiltered limit 1 = %s, want STRONG", got)
	}
	// STRONG ranks first overall; outside the cohort it must not take the
	// only slot.
	if got := fsFulltextKeys(t, s, FulltextSearch{Query: "needle", Limit: 1, ParentKeys: []string{"MID", "WEAK"}}); got != "MID" {
		t.Fatalf("cohort limit 1 = %s, want MID", got)
	}
	if got := fsFulltextKeys(t, s, FulltextSearch{Query: "needle", Limit: -1, ParentKeys: []string{"WEAK", "MID"}}); got != "MID,WEAK" {
		t.Fatalf("cohort unlimited = %s, want MID,WEAK in rank order", got)
	}
	if got := fsFulltextKeys(t, s, FulltextSearch{Query: "needle", ParentKeys: []string{}}); got != "" {
		t.Fatalf("empty cohort = %s, want no hits", got)
	}
}

func TestFsFulltextIndexedParents(t *testing.T) {
	s := fsSeedRankedFulltext(t)

	got, err := s.FulltextIndexedParentsContext(context.Background(), []string{"STRONG", "MID", "WEAK", "BLANK", "NONE", "MISSING"})
	if err != nil {
		t.Fatalf("FulltextIndexedParentsContext: %v", err)
	}
	if want := map[string]bool{"STRONG": true, "MID": false, "WEAK": false}; !maps.Equal(got, want) {
		t.Fatalf("indexed = %v, want %v (blank text and no text are not searchable; only STRONG was cut)", got, want)
	}
	empty, err := s.FulltextIndexedParentsContext(context.Background(), nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("no keys = %v, %v; want an empty set", empty, err)
	}
}

// A standalone attachment has no parent item: it is its own result.
func TestFsStandaloneAttachmentOwnsItsFulltext(t *testing.T) {
	s := fsSeedRankedFulltext(t)
	if _, _, err := s.UpsertBatch("items", []json.RawMessage{json.RawMessage(`{"key":"ALONE","data":{"key":"ALONE","itemType":"attachment","title":"Alone"}}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertKeyed("fulltext", []string{"ALONE"}, []json.RawMessage{json.RawMessage(`{"content":"solitary text"}`)}); err != nil {
		t.Fatal(err)
	}
	for _, keys := range [][]string{nil, {"ALONE"}} {
		if got := fsFulltextKeys(t, s, FulltextSearch{Query: "solitary", ParentKeys: keys}); got != "ALONE" {
			t.Errorf("cohort %v = %q, want ALONE", keys, got)
		}
	}
	indexed, err := s.FulltextIndexedParentsContext(context.Background(), []string{"ALONE"})
	if _, ok := indexed["ALONE"]; err != nil || !ok {
		t.Errorf("indexed = %v (%v), want ALONE", indexed, err)
	}
}
