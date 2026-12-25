// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Exercises user-reported MCP/search/archive edge cases.

package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestFTSMatchQueryPreservesBooleanSyntax(t *testing.T) {
	cases := map[string]string{
		`automation OR algorithm`:         `"automation" OR "algorithm"`,
		`trust AND (automation OR "AI")`:  `"trust" AND ( "automation" OR "AI" )`,
		`trust AND`:                       `"trust"`,
		`OR`:                              `"OR"`,
		`trust (automation)`:              `"trust" AND ( "automation" )`,
		`"trust in automation" OR robots`: `"trust in automation" OR "robots"`,
		`trust NOT robots`:                `"trust" NOT "robots"`,
		`trust AND NOT robots`:            `"trust" NOT "robots"`,
		`(trust OR faith) robots`:         `( "trust" OR "faith" ) AND "robots"`,
		`(trust OR faith) &`:              `( "trust" OR "faith" )`,
		`(trust) (faith)`:                 `( "trust" ) AND ( "faith" )`,
		// NOT needs a left operand; without one it is the literal word.
		`NOT robots`:          `"NOT" "robots"`,
		`trust OR NOT robots`: `"trust" OR "NOT" "robots"`,
		`trust (NOT robots)`:  `"trust" AND ( "NOT" "robots" )`,
	}
	for input, want := range cases {
		if got := ftsMatchQuery(input); got != want {
			t.Fatalf("ftsMatchQuery(%q) = %q, want %q", input, got, want)
		}
	}
}

// Regression for quoted boolean keywords being miscompiled as FTS operators:
// quoting is the user's explicit request for a literal term ("AND" in
// quotes), so it must never be read as AND/OR/NOT syntax, and unquoted
// operators must keep working exactly as before.
func TestFTSMatchQueryQuotedKeywordsAreLiteralTerms(t *testing.T) {
	cases := map[string]string{
		// Quoted keyword alone: a literal term, not a dropped/miscompiled operator.
		`"AND"`: `"AND"`,
		`"NOT"`: `"NOT"`,
		// Quoted keyword beside a normal term: all three stay terms, joined
		// the same way the unquoted path joins bare adjacent terms (relying
		// on FTS5's implicit AND between space-separated terms).
		`foo "AND" bar`: `"foo" "AND" "bar"`,
		// Unquoted operators: unchanged from today's behavior.
		`foo AND bar`: `"foo" AND "bar"`,
		`foo OR bar`:  `"foo" OR "bar"`,
		`foo NOT bar`: `"foo" NOT "bar"`,
		// Unquoted operators are case-insensitive.
		`foo and bar`: `"foo" AND "bar"`,
		`foo Or bar`:  `"foo" OR "bar"`,
	}
	for input, want := range cases {
		if got := ftsMatchQuery(input); got != want {
			t.Fatalf("ftsMatchQuery(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestSearchExecutesBooleanORAndParentheses(t *testing.T) {
	s, err := OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	fixtures := map[string]json.RawMessage{
		"A": json.RawMessage(`{"key":"A","data":{"title":"trust automation"}}`),
		"B": json.RawMessage(`{"key":"B","data":{"title":"algorithm accountability"}}`),
		"C": json.RawMessage(`{"key":"C","data":{"title":"gardening"}}`),
	}
	for key, body := range fixtures {
		if err := s.Upsert("items", key, body); err != nil {
			t.Fatalf("upsert %s: %v", key, err)
		}
	}

	got, err := s.Search("automation OR algorithm", 10)
	if err != nil {
		t.Fatalf("OR search: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("OR search len = %d, want 2", len(got))
	}

	got, err = s.Search(`trust AND (automation OR "AI")`, 10)
	if err != nil {
		t.Fatalf("parenthesized search: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("parenthesized search len = %d, want 1", len(got))
	}
}

func TestSearchReturnsEmptySliceInsteadOfNil(t *testing.T) {
	s, err := OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	got, err := s.Search("definitely-not-present", 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if got == nil {
		t.Fatalf("Search returned nil slice; MCP marshals nil as null")
	}
	if len(got) != 0 {
		t.Fatalf("Search len = %d, want 0", len(got))
	}
}

func TestMigratePurgesTopAliasResourceResidue(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "data.db")
	s, err := OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := s.Upsert("items-top", "A", json.RawMessage(`{"key":"A","data":{"title":"stale"}}`)); err != nil {
		t.Fatalf("upsert items-top: %v", err)
	}
	if err := s.Upsert("collections-top", "C", json.RawMessage(`{"key":"C","data":{"name":"stale"}}`)); err != nil {
		t.Fatalf("upsert collections-top: %v", err)
	}
	if err := s.SaveSyncState("items-top", "100", 100); err != nil {
		t.Fatalf("save items-top sync state: %v", err)
	}
	if err := s.SaveSyncState("collections-top", "100", 3); err != nil {
		t.Fatalf("save collections-top sync state: %v", err)
	}
	if _, err := s.DB().Exec(`PRAGMA user_version = 2`); err != nil {
		t.Fatalf("downgrade user_version: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	s, err = OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()

	for _, resourceType := range []string{"items-top", "collections-top"} {
		var count int
		if err := s.DB().QueryRow(`SELECT COUNT(*) FROM resources WHERE resource_type = ?`, resourceType).Scan(&count); err != nil {
			t.Fatalf("count resources %s: %v", resourceType, err)
		}
		if count != 0 {
			t.Fatalf("resources %s count = %d, want 0", resourceType, count)
		}
		if err := s.DB().QueryRow(`SELECT COUNT(*) FROM sync_state WHERE resource_type = ?`, resourceType).Scan(&count); err != nil {
			t.Fatalf("count sync_state %s: %v", resourceType, err)
		}
		if count != 0 {
			t.Fatalf("sync_state %s count = %d, want 0", resourceType, count)
		}
	}
}

// FTS5 NOT is strictly binary, so a NOT with no left operand must not reach
// MATCH as an operator: every one of these used to fail with a syntax error.
func TestSearchNotWithoutLeftOperandIsALiteralWord(t *testing.T) {
	s, err := OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()
	fixtures := map[string]json.RawMessage{
		"A": json.RawMessage(`{"key":"A","data":{"title":"trust robots"}}`),
		"B": json.RawMessage(`{"key":"B","data":{"title":"trust humans"}}`),
		"C": json.RawMessage(`{"key":"C","data":{"title":"not robots"}}`),
	}
	for key, body := range fixtures {
		if err := s.Upsert("items", key, body); err != nil {
			t.Fatalf("upsert %s: %v", key, err)
		}
	}

	for _, tc := range []struct {
		query string
		want  int
	}{
		{`NOT robots`, 1},           // the literal words "not" and "robots"
		{`trust OR NOT robots`, 3},  // "trust" or both literal words
		{`trust (NOT robots)`, 0},   // no item holds trust, not and robots
		{`trust NOT robots`, 1},     // real binary NOT is unchanged
		{`trust AND NOT robots`, 1}, // and so is AND NOT
	} {
		got, err := s.Search(tc.query, 10)
		if err != nil {
			t.Fatalf("Search(%q): %v", tc.query, err)
		}
		if len(got) != tc.want {
			t.Fatalf("Search(%q) returned %d rows, want %d", tc.query, len(got), tc.want)
		}
	}
}

// The index carries the row id and the resource type beside the text. A word
// that only names a type is not a match, or a query: scope on "item" would
// cover the whole library.
func TestSearchMatchesTextNotTheResourceType(t *testing.T) {
	s, err := OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for resource, row := range map[string]string{
		"items":       `{"key":"PENG2345","data":{"key":"PENG2345","itemType":"book","title":"Penguin ecology"}}`,
		"collections": `{"key":"BIRD2345","links":{"self":{"href":"http://localhost:23119/api/users/0/collections/BIRD2345"}},"data":{"key":"BIRD2345","name":"Birds"}}`,
	} {
		if _, _, err := s.UpsertBatch(resource, []json.RawMessage{json.RawMessage(row)}); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]int{"item": 0, "items": 0, "collection": 0, "penguin": 1, "PENG2345": 1, "birds": 1, "()": 0} {
		got, err := s.Search(query, 10)
		if err != nil || len(got) != want {
			t.Errorf("Search(%q) = %d rows, %v; want %d", query, len(got), err, want)
		}
	}
	for title, want := range map[string]int{"items": 0, "penguin ecology": 1} {
		got, err := s.TitleCandidates(context.Background(), title, 10)
		if err != nil || len(got) != want {
			t.Errorf("TitleCandidates(%q) = %d rows, %v; want %d", title, len(got), err, want)
		}
	}
}

// The stored full-text row is the whole document without a key, so a match in
// it must name its item and show only the passage.
func TestSearchNamesTheItemOfAFulltextMatch(t *testing.T) {
	s, err := OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, _, err := s.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"PRNT2345","data":{"key":"PRNT2345","itemType":"book","title":"Birds"}}`),
		json.RawMessage(`{"key":"ATTC2345","data":{"key":"ATTC2345","itemType":"attachment","parentItem":"PRNT2345","title":"PDF"}}`),
	}); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"content": strings.Repeat("filler words ", 2000) + "okapi" + strings.Repeat(" more filler", 2000)})
	if _, err := s.UpsertKeyed("fulltext", []string{"ATTC2345"}, []json.RawMessage{body}); err != nil {
		t.Fatal(err)
	}
	hits, err := s.Search("okapi", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("hits = %d, %v; want 1", len(hits), err)
	}
	var hit FulltextSearchResult
	if err := json.Unmarshal(hits[0], &hit); err != nil {
		t.Fatal(err)
	}
	if hit.ItemKey != "PRNT2345" || hit.AttachmentKey != "ATTC2345" || hit.Title != "Birds" || !strings.Contains(hit.Snippet, "okapi") || len(hits[0]) > 5000 {
		t.Errorf("hit = %+v (%d bytes)", hit, len(hits[0]))
	}

	if _, _, err := s.UpsertBatch("items", []json.RawMessage{json.RawMessage(`{"key":"ALNE2345","data":{"key":"ALNE2345","itemType":"attachment","title":"Loose PDF"}}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertKeyed("fulltext", []string{"ALNE2345"}, []json.RawMessage{json.RawMessage(`{"content":"a quokka passage"}`)}); err != nil {
		t.Fatal(err)
	}
	hits, err = s.Search("quokka", 10)
	if err != nil || len(hits) != 1 || !strings.Contains(string(hits[0]), `"item_key":"ALNE2345"`) {
		t.Errorf("standalone hits = %s, %v; want its own key as the item", hits, err)
	}
}
