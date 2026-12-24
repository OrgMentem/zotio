// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Exercises the local item query planner and FTS document.

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func queryTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "q.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestQueryContextPreCanceledContextReturnsError(t *testing.T) {
	s := queryTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	rows, err := s.QueryContext(ctx, "SELECT 1")
	if rows != nil {
		_ = rows.Close()
	}
	if err == nil {
		t.Fatalf("QueryContext with canceled context returned nil error")
	}
}

func TestQueryRowContextRetriesBusyDatabase(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "busy.db")
	holder, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatalf("open lock holder: %v", err)
	}
	holder.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = holder.Close() })
	if _, err := holder.Exec(`CREATE TABLE entries (value TEXT)`); err != nil {
		t.Fatalf("create entries: %v", err)
	}
	if _, err := holder.Exec(`INSERT INTO entries (value) VALUES ('retried')`); err != nil {
		t.Fatalf("seed entries: %v", err)
	}
	if _, err := holder.Exec(`BEGIN EXCLUSIVE`); err != nil {
		t.Fatalf("acquire exclusive lock: %v", err)
	}
	t.Cleanup(func() { _, _ = holder.Exec(`ROLLBACK`) })

	queryDB, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatalf("open query database: %v", err)
	}
	s := &Store{db: queryDB}
	t.Cleanup(func() { _ = s.Close() })

	released := make(chan error, 1)
	go func() {
		time.Sleep(25 * time.Millisecond)
		_, err := holder.Exec(`COMMIT`)
		released <- err
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var value string
	if err := s.QueryRowContext(ctx, `SELECT value FROM entries`).Scan(&value); err != nil {
		t.Fatalf("QueryRowContext did not retry SQLITE_BUSY: %v", err)
	}
	if err := <-released; err != nil {
		t.Fatalf("release exclusive lock: %v", err)
	}
	if value != "retried" {
		t.Errorf("value = %q, want %q", value, "retried")
	}
}

func itemKeys(t *testing.T, rows []json.RawMessage) []string {
	t.Helper()
	keys := make([]string, 0, len(rows))
	for _, r := range rows {
		var o map[string]any
		if err := json.Unmarshal(r, &o); err != nil {
			t.Fatalf("decode row: %v", err)
		}
		keys = append(keys, o["key"].(string))
	}
	return keys
}

func seedItems(t *testing.T, s *Store) {
	t.Helper()
	items := []json.RawMessage{
		json.RawMessage(`{"key":"A","version":1,"data":{"key":"A","itemType":"journalArticle","title":"Beta","date":"2020","collections":["COL1"],"tags":[{"tag":"ml"}],"creators":[{"lastName":"Zhang"}]}}`),
		json.RawMessage(`{"key":"B","version":1,"data":{"key":"B","itemType":"journalArticle","title":"Alpha","date":"2022","collections":["COL1","COL2"],"tags":[{"tag":"nlp"}],"abstractNote":"about transformers"}}`),
		json.RawMessage(`{"key":"C","version":1,"data":{"key":"C","itemType":"book","title":"Gamma","date":"2019","collections":["COL2"],"tags":[{"tag":"ml"}]}}`),
		json.RawMessage(`{"key":"D","version":1,"data":{"key":"D","itemType":"attachment","title":"scan.pdf","parentItem":"A"}}`),
	}
	if _, _, err := s.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func seedParentScopedItems(t *testing.T, s *Store) {
	t.Helper()
	items := []json.RawMessage{
		json.RawMessage(`{"key":"P1","version":1,"data":{"key":"P1","itemType":"book","title":"Parent One"}}`),
		json.RawMessage(`{"key":"P2","version":1,"data":{"key":"P2","itemType":"book","title":"Parent Two"}}`),
		json.RawMessage(`{"key":"C1","version":1,"data":{"key":"C1","itemType":"attachment","title":"Alpha Attachment","parentItem":"P1"}}`),
		json.RawMessage(`{"key":"C2","version":1,"data":{"key":"C2","itemType":"note","title":"Beta Note","parentItem":"P1"}}`),
		json.RawMessage(`{"key":"C3","version":1,"data":{"key":"C3","itemType":"note","title":"Other Parent Note","parentItem":"P2"}}`),
		json.RawMessage(`{"key":"T1","version":1,"data":{"key":"T1","itemType":"journalArticle","title":"Top Level"}}`),
	}
	if _, _, err := s.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed parent-scoped items: %v", err)
	}
}

func TestQueryItems_ParentAndItemType(t *testing.T) {
	s := queryTestStore(t)
	seedParentScopedItems(t, s)

	got, err := s.QueryItemsContext(context.Background(), ItemQuery{Parent: "P1", Sort: "title", Direction: "asc"})
	if err != nil {
		t.Fatalf("QueryItems parent: %v", err)
	}
	if keys := itemKeys(t, got); len(keys) != 2 || keys[0] != "C1" || keys[1] != "C2" {
		t.Fatalf("parent=P1 keys = %v, want [C1 C2]", keys)
	}

	got, err = s.QueryItemsContext(context.Background(), ItemQuery{Parent: "P1", ItemType: "note", Sort: "title", Direction: "asc"})
	if err != nil {
		t.Fatalf("QueryItems parent+itemType: %v", err)
	}
	if keys := itemKeys(t, got); len(keys) != 1 || keys[0] != "C2" {
		t.Fatalf("parent=P1 itemType=note keys = %v, want [C2]", keys)
	}
}

func TestQueryItems_ItemTypeAndSort(t *testing.T) {
	s := queryTestStore(t)
	seedItems(t, s)

	// itemType filter + title ascending.
	got, err := s.QueryItemsContext(context.Background(), ItemQuery{ItemType: "journalArticle", Sort: "title", Direction: "asc"})
	if err != nil {
		t.Fatalf("QueryItems: %v", err)
	}
	if keys := itemKeys(t, got); len(keys) != 2 || keys[0] != "B" || keys[1] != "A" {
		t.Fatalf("title asc keys = %v, want [B A]", keys)
	}

	// date descending across all items.
	got, err = s.QueryItemsContext(context.Background(), ItemQuery{Sort: "date", Direction: "desc"})
	if err != nil {
		t.Fatalf("QueryItems: %v", err)
	}
	// D (attachment) has no date -> NULL sorts last under DESC; B(2022) C? wait books too
	keys := itemKeys(t, got)
	if len(keys) != 4 || keys[0] != "B" || keys[1] != "A" || keys[2] != "C" {
		t.Fatalf("date desc keys = %v, want B,A,C first", keys)
	}
}

// Orders follow the desktop local API: date* fields are newest first without a
// direction, others ascending; a direction applies without a sort field; dates
// compare as dates and institutional creators by name.
func TestQueryItems_SortMatchesZoteroDefaults(t *testing.T) {
	s := queryTestStore(t)
	if _, _, err := s.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"OLD","meta":{"parsedDate":"2021-03","creatorSummary":"Zeta Institute"},"data":{"key":"OLD","itemType":"book","title":"b","date":"March 2021","dateAdded":"2020-01-01T00:00:00Z","dateModified":"2020-01-01T00:00:00Z","accessDate":"2020-01-01T00:00:00Z","language":"fr","creators":[{"name":"Zeta Institute"}]}}`),
		json.RawMessage(`{"key":"NEW","meta":{"parsedDate":"2019","creatorSummary":"Adams"},"data":{"key":"NEW","itemType":"case","caseName":"c","date":"2019","dateAdded":"2024-01-01T00:00:00Z","dateModified":"2024-01-01T00:00:00Z","accessDate":"2024-01-01T00:00:00Z","language":"en","creators":[{"lastName":"Adams"}]}}`),
		json.RawMessage(`{"key":"NOTE","data":{"key":"NOTE","itemType":"note","note":"<p>a &amp; first</p><p>zzz</p>","dateAdded":"2022-01-01T00:00:00Z","dateModified":"2022-01-01T00:00:00Z"}}`),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for _, tc := range []struct{ sort, direction, want string }{
		{"", "", "NEW,NOTE,OLD"},
		{"", "asc", "OLD,NOTE,NEW"},
		{"dateAdded", "", "NEW,NOTE,OLD"},
		{"dateModified", "", "NEW,NOTE,OLD"},
		{"date", "", "OLD,NEW,NOTE"},
		{"accessDate", "", "NOTE,OLD,NEW"},
		{"language", "desc", "OLD,NEW,NOTE"},
		{"creator", "", "NOTE,NEW,OLD"},
		{"title", "", "NOTE,OLD,NEW"},
	} {
		got, err := s.QueryItemsContext(context.Background(), ItemQuery{Sort: tc.sort, Direction: tc.direction})
		if err != nil {
			t.Fatalf("sort=%q: %v", tc.sort, err)
		}
		if keys := strings.Join(itemKeys(t, got), ","); keys != tc.want {
			t.Errorf("sort=%q direction=%q = %s, want %s", tc.sort, tc.direction, keys, tc.want)
		}
	}
}

func TestQueryItems_TagCollectionTopLimit(t *testing.T) {
	s := queryTestStore(t)
	seedItems(t, s)

	// Tag membership.
	got, _ := s.QueryItemsContext(context.Background(), ItemQuery{Tag: "ml", Sort: "title", Direction: "asc"})
	if keys := itemKeys(t, got); len(keys) != 2 || keys[0] != "A" || keys[1] != "C" {
		t.Fatalf("tag=ml keys = %v, want [A C]", keys)
	}

	// Collection membership.
	got, _ = s.QueryItemsContext(context.Background(), ItemQuery{Collection: "COL2", Sort: "title", Direction: "asc"})
	if keys := itemKeys(t, got); len(keys) != 2 || keys[0] != "B" || keys[1] != "C" {
		t.Fatalf("collection=COL2 keys = %v, want [B C]", keys)
	}

	// Top-only excludes the attachment child D.
	got, _ = s.QueryItemsContext(context.Background(), ItemQuery{TopOnly: true})
	for _, k := range itemKeys(t, got) {
		if k == "D" {
			t.Fatalf("TopOnly returned child item D: %v", itemKeys(t, got))
		}
	}
	if len(got) != 3 {
		t.Fatalf("TopOnly count = %d, want 3", len(got))
	}

	// Limit + start pagination over title-asc order [B, A, C, D].
	got, _ = s.QueryItemsContext(context.Background(), ItemQuery{Sort: "title", Direction: "asc", Limit: 2, Start: 1})
	if keys := itemKeys(t, got); len(keys) != 2 || keys[0] != "A" || keys[1] != "C" {
		t.Fatalf("limit/start keys = %v, want [A C]", keys)
	}
}

func TestQueryItems_QuickSearch(t *testing.T) {
	s := queryTestStore(t)
	seedItems(t, s)

	// Quick search hits the curated FTS doc (abstractNote of B).
	got, err := s.QueryItemsContext(context.Background(), ItemQuery{Query: "transformers"})
	if err != nil {
		t.Fatalf("QueryItems q: %v", err)
	}
	if keys := itemKeys(t, got); len(keys) != 1 || keys[0] != "B" {
		t.Fatalf("q=transformers keys = %v, want [B]", keys)
	}

	// Creator last name is indexed in the document.
	got, _ = s.QueryItemsContext(context.Background(), ItemQuery{Query: "Zhang"})
	if keys := itemKeys(t, got); len(keys) != 1 || keys[0] != "A" {
		t.Fatalf("q=Zhang keys = %v, want [A]", keys)
	}

	// No matches is an empty result, not an error.
	got, err = s.QueryItemsContext(context.Background(), ItemQuery{Query: "nonexistentterm"})
	if err != nil {
		t.Fatalf("QueryItems empty: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("q=nonexistentterm count = %d, want 0", len(got))
	}
}

// QueryItems' FTS join must scope to resource_type: an items row must never be
// returned because a same-keyed foreign resource (collection/tag/search) FTS
// row matches the search text. Regression for the join omitting
// `AND r.resource_type = f.resource_type`.
func TestQueryItems_QuickSearchIgnoresForeignResourceTypeMatches(t *testing.T) {
	s := queryTestStore(t)
	const key = "SHARED01"
	if err := s.Upsert("items", key, json.RawMessage(`{"key":"SHARED01","version":1,"data":{"key":"SHARED01","itemType":"journalArticle","title":"itemtitleonly"}}`)); err != nil {
		t.Fatalf("seed item: %v", err)
	}
	if err := s.Upsert("collections", key, json.RawMessage(`{"key":"SHARED01","version":1,"data":{"key":"SHARED01","name":"collnamematch"}}`)); err != nil {
		t.Fatalf("seed collection: %v", err)
	}

	// A term present only in the same-keyed collection must not surface the item.
	got, err := s.QueryItemsContext(context.Background(), ItemQuery{Query: "collnamematch"})
	if err != nil {
		t.Fatalf("QueryItems collnamematch: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("q=collnamematch returned %v, want none (FTS join must scope to resource_type)", itemKeys(t, got))
	}

	// The item's own text still matches.
	got, err = s.QueryItemsContext(context.Background(), ItemQuery{Query: "itemtitleonly"})
	if err != nil {
		t.Fatalf("QueryItems itemtitleonly: %v", err)
	}
	if keys := itemKeys(t, got); len(keys) != 1 || keys[0] != key {
		t.Fatalf("q=itemtitleonly keys = %v, want [%s]", keys, key)
	}
}

func TestQueryTrash_DefaultOrderSupportsNestedAndFlatPayloads(t *testing.T) {
	s := queryTestStore(t)
	trash := []json.RawMessage{
		json.RawMessage(`{"key":"NESTED_OLD","data":{"key":"NESTED_OLD","dateModified":"2026-07-01T10:00:00Z"}}`),
		json.RawMessage(`{"key":"FLAT_NEW","dateModified":"2026-07-03T10:00:00Z"}`),
		json.RawMessage(`{"key":"TIE_B","data":{"key":"TIE_B","dateModified":"2026-07-02T10:00:00Z"}}`),
		json.RawMessage(`{"key":"TIE_A","dateModified":"2026-07-02T10:00:00Z"}`),
	}
	if _, _, err := s.UpsertBatch("items-trash", trash); err != nil {
		t.Fatalf("seed trash: %v", err)
	}
	if _, _, err := s.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"LIVE_NEWER","data":{"key":"LIVE_NEWER","dateModified":"2026-07-04T10:00:00Z"}}`),
	}); err != nil {
		t.Fatalf("seed live item isolation sentinel: %v", err)
	}

	got, err := s.QueryTrashContext(context.Background(), TrashQuery{})
	if err != nil {
		t.Fatalf("QueryTrash: %v", err)
	}
	if keys := itemKeys(t, got); !equalItemKeys(keys, []string{"FLAT_NEW", "TIE_A", "TIE_B", "NESTED_OLD"}) {
		t.Fatalf("trash keys = %v, want [FLAT_NEW TIE_A TIE_B NESTED_OLD]", keys)
	}
}

func TestQueryTrash_AppliesOffsetAndLimitAfterDefaultOrder(t *testing.T) {
	s := queryTestStore(t)
	trash := []json.RawMessage{
		json.RawMessage(`{"key":"A","data":{"key":"A","dateModified":"2026-07-01T10:00:00Z"}}`),
		json.RawMessage(`{"key":"B","data":{"key":"B","dateModified":"2026-07-04T10:00:00Z"}}`),
		json.RawMessage(`{"key":"C","data":{"key":"C","dateModified":"2026-07-03T10:00:00Z"}}`),
		json.RawMessage(`{"key":"D","data":{"key":"D","dateModified":"2026-07-02T10:00:00Z"}}`),
	}
	if _, _, err := s.UpsertBatch("items-trash", trash); err != nil {
		t.Fatalf("seed trash: %v", err)
	}

	got, err := s.QueryTrashContext(context.Background(), TrashQuery{Start: 1, Limit: 2})
	if err != nil {
		t.Fatalf("QueryTrash page: %v", err)
	}
	if keys := itemKeys(t, got); !equalItemKeys(keys, []string{"C", "D"}) {
		t.Fatalf("trash page keys = %v, want [C D]", keys)
	}
}

func TestQueryTrash_EmptyRegardlessOfSyncState(t *testing.T) {
	t.Run("synced empty", func(t *testing.T) {
		s := queryTestStore(t)
		if err := s.SaveSyncState("items-trash", "", 0); err != nil {
			t.Fatalf("save trash sync state: %v", err)
		}
		got, err := s.QueryTrashContext(context.Background(), TrashQuery{})
		if err != nil {
			t.Fatalf("QueryTrash synced empty: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("QueryTrash synced empty returned %d rows, want 0", len(got))
		}
		_, syncedAt, _, err := s.GetSyncState("items-trash")
		if err != nil || syncedAt.IsZero() {
			t.Fatalf("items-trash sync state = %v, %v; want non-zero timestamp", syncedAt, err)
		}
	})

	t.Run("unsynced empty", func(t *testing.T) {
		s := queryTestStore(t)
		got, err := s.QueryTrashContext(context.Background(), TrashQuery{})
		if err != nil {
			t.Fatalf("QueryTrash unsynced empty: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("QueryTrash unsynced empty returned %d rows, want 0", len(got))
		}
		_, syncedAt, _, err := s.GetSyncState("items-trash")
		if err != nil || !syncedAt.IsZero() {
			t.Fatalf("items-trash sync state = %v, %v; want zero timestamp", syncedAt, err)
		}
	})
}

func equalItemKeys(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestBuildSearchDocument(t *testing.T) {
	doc := buildSearchDocument("items", json.RawMessage(`{"key":"K1","data":{"title":"Deep Learning","creators":[{"lastName":"LeCun"}],"tags":[{"tag":"ai"}],"abstractNote":"neural nets"}}`))
	for _, want := range []string{"K1", "Deep Learning", "LeCun", "ai", "neural nets"} {
		if !contains(doc, want) {
			t.Errorf("item doc %q missing %q", doc, want)
		}
	}
	if got := buildSearchDocument("fulltext", json.RawMessage(`{"content":"PDF body","indexedPages":1}`)); got != "PDF body" {
		t.Errorf("fulltext doc = %q, want PDF body", got)
	}
	// Other non-item resources keep raw JSON indexing.
	raw := `{"id":"x","field":"value"}`
	if got := buildSearchDocument("papers", json.RawMessage(raw)); got != raw {
		t.Errorf("non-item doc = %q, want raw JSON", got)
	}
}

func contains(haystack, needle string) bool {
	return len(needle) == 0 || (len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestQuerySimilarityCandidatesExcludesChildrenAndTrashCoexistence(t *testing.T) {
	s := queryTestStore(t)
	items := []json.RawMessage{
		json.RawMessage(`{"key":"KEEP","data":{"key":"KEEP","itemType":"journalArticle","title":"Keep"}}`),
		json.RawMessage(`{"key":"TRASHED","data":{"key":"TRASHED","itemType":"book","title":"Stale live row"}}`),
		json.RawMessage(`{"key":"ATT","data":{"key":"ATT","itemType":"attachment","parentItem":"KEEP"}}`),
		json.RawMessage(`{"key":"NOTE","data":{"key":"NOTE","itemType":"note"}}`),
	}
	if _, _, err := s.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed similarity items: %v", err)
	}
	if _, _, err := s.UpsertBatch("items-trash", []json.RawMessage{
		json.RawMessage(`{"key":"TRASHED","data":{"key":"TRASHED","itemType":"book","title":"Trash copy"}}`),
	}); err != nil {
		t.Fatalf("seed trash coexistence: %v", err)
	}

	got, err := s.QuerySimilarityCandidatesContext(context.Background())
	if err != nil {
		t.Fatalf("QuerySimilarityCandidates: %v", err)
	}
	if len(got) != 1 || got[0].Key != "KEEP" {
		t.Fatalf("candidate keys = %+v, want only KEEP", got)
	}
}

func TestVisitSimilarityFulltextDocumentsExcludesTrashedParents(t *testing.T) {
	s := queryTestStore(t)
	items := []json.RawMessage{
		json.RawMessage(`{"key":"KEEP","data":{"key":"KEEP","itemType":"journalArticle"}}`),
		json.RawMessage(`{"key":"TRASHED","data":{"key":"TRASHED","itemType":"journalArticle"}}`),
		json.RawMessage(`{"key":"AKEEP","data":{"key":"AKEEP","itemType":"attachment","parentItem":"KEEP"}}`),
		json.RawMessage(`{"key":"ATRASH","data":{"key":"ATRASH","itemType":"attachment","parentItem":"TRASHED"}}`),
	}
	if _, _, err := s.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed fulltext parents: %v", err)
	}
	if _, _, err := s.UpsertBatch("items-trash", []json.RawMessage{
		json.RawMessage(`{"key":"TRASHED","data":{"key":"TRASHED","itemType":"journalArticle"}}`),
	}); err != nil {
		t.Fatalf("seed trashed parent: %v", err)
	}
	if _, err := s.UpsertKeyed(
		"fulltext",
		[]string{"ATRASH", "AKEEP"},
		[]json.RawMessage{
			json.RawMessage(`{"content":"excluded"}`),
			json.RawMessage(`{"content":"included"}`),
		},
	); err != nil {
		t.Fatalf("seed fulltext documents: %v", err)
	}

	var got []SimilarityFulltextDocument
	err := s.VisitSimilarityFulltextDocumentsContext(context.Background(), func(doc SimilarityFulltextDocument) error {
		got = append(got, doc)
		return nil
	})
	if err != nil {
		t.Fatalf("VisitSimilarityFulltextDocuments: %v", err)
	}
	if len(got) != 1 || got[0].AttachmentKey != "AKEEP" || got[0].ParentItemKey != "KEEP" {
		t.Fatalf("fulltext documents = %+v, want only AKEEP under KEEP", got)
	}
}

func TestSearchAnnotationsRanksFiltersAndResolvesItems(t *testing.T) {
	s := queryTestStore(t)
	ann := func(key, parent, text, comment, color, added string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(
			`{"key":%q,"data":{"key":%q,"itemType":"annotation","parentItem":%q,"annotationText":%q,"annotationComment":%q,"annotationColor":%q,"dateAdded":%q}}`,
			key, key, parent, text, comment, color, added))
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"PAPER","data":{"key":"PAPER","itemType":"journalArticle","title":"Trust in Science"}}`),
		json.RawMessage(`{"key":"GONE","data":{"key":"GONE","itemType":"journalArticle","title":"Trashed Paper"}}`),
		json.RawMessage(`{"key":"PDF","data":{"key":"PDF","itemType":"attachment","parentItem":"PAPER"}}`),
		json.RawMessage(`{"key":"PDFGONE","data":{"key":"PDFGONE","itemType":"attachment","parentItem":"GONE"}}`),
		// Dense match: bm25 must rank it above the passing mention.
		ann("DENSE", "PDF", "Trust builds trust; trusted sources earn trust", "", "#ffd400", "2024-01-01T00:00:00Z"),
		ann("PASSING", "PDF", "A long passage about methods, sampling, and in passing trust", "", "#FFD400", "2024-01-03T00:00:00Z"),
		ann("COMMENT", "PDF", "Unrelated highlight", "revisit trust argument", "#ff6666", "2024-01-02T00:00:00Z"),
		ann("NOMATCH", "PDF", "Nothing relevant", "", "#ffd400", "2024-01-04T00:00:00Z"),
		ann("ORPHAN", "MISSINGPDF", "trust without a mirrored parent", "", "#5fb236", "2023-12-01T00:00:00Z"),
		ann("INTRASH", "PDF", "trust but trashed", "", "#ffd400", "2023-01-01T00:00:00Z"),
		ann("UNDERGONE", "PDFGONE", "trust under a trashed paper", "", "#ffd400", "2023-01-01T00:00:00Z"),
	}
	if _, _, err := s.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed annotation items: %v", err)
	}
	if _, _, err := s.UpsertBatch("items-trash", []json.RawMessage{
		json.RawMessage(`{"key":"INTRASH","data":{"key":"INTRASH","itemType":"annotation"}}`),
		json.RawMessage(`{"key":"GONE","data":{"key":"GONE","itemType":"journalArticle"}}`),
	}); err != nil {
		t.Fatalf("seed trash: %v", err)
	}

	keys := func(q AnnotationSearch) []string {
		t.Helper()
		got, err := s.SearchAnnotationsContext(context.Background(), q)
		if err != nil {
			t.Fatalf("SearchAnnotationsContext(%+v): %v", q, err)
		}
		out := make([]string, 0, len(got))
		for _, r := range got {
			var obj struct {
				Key string `json:"key"`
			}
			if err := json.Unmarshal(r.Data, &obj); err != nil {
				t.Fatalf("decode hit: %v", err)
			}
			out = append(out, obj.Key)
		}
		return out
	}

	for _, tc := range []struct {
		name string
		q    AnnotationSearch
		want []string
	}{
		// Stemming (trusted), comment matches, trash exclusion at all
		// three levels, orphans kept, bm25 order.
		{"ranked stemmed matches", AnnotationSearch{Query: "trust"}, []string{"DENSE", "COMMENT", "ORPHAN", "PASSING"}},
		{"limit applies after ranking", AnnotationSearch{Query: "trust", Limit: 1}, []string{"DENSE"}},
		{"color spellings are case-insensitive", AnnotationSearch{Query: "trust", Colors: []string{"yellow", "#ffd400"}}, []string{"DENSE", "PASSING"}},
		{"color filter precedes limit", AnnotationSearch{Query: "trust", Colors: []string{"#ff6666"}, Limit: 1}, []string{"COMMENT"}},
		{"phrase", AnnotationSearch{Query: `"revisit trust"`}, []string{"COMMENT"}},
		{"boolean NOT", AnnotationSearch{Query: "trust NOT argument"}, []string{"DENSE", "ORPHAN", "PASSING"}},
		{"blank query lists newest first", AnnotationSearch{Query: "  ", Colors: []string{"#ffd400"}}, []string{"NOMATCH", "PASSING", "DENSE"}},
		{"no match is empty", AnnotationSearch{Query: "zzznomatch"}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := keys(tc.q)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("keys = %v, want %v", got, tc.want)
			}
		})
	}

	got, err := s.SearchAnnotationsContext(context.Background(), AnnotationSearch{Query: "trust"})
	if err != nil {
		t.Fatalf("SearchAnnotationsContext: %v", err)
	}
	for _, r := range got {
		orphan := strings.Contains(string(r.Data), `"ORPHAN"`)
		if orphan && (r.ItemKey != "" || r.ItemTitle != "") {
			t.Fatalf("orphan resolved to %q/%q, want empty", r.ItemKey, r.ItemTitle)
		}
		if !orphan && (r.ItemKey != "PAPER" || r.ItemTitle != "Trust in Science") {
			t.Fatalf("hit %s resolved to %q/%q, want PAPER/Trust in Science", r.Data, r.ItemKey, r.ItemTitle)
		}
	}
}

// A parent filter must apply before LIMIT: otherwise a higher-ranked hit in
// another item fills the limit and the in-scope hit is lost.
func TestSearchAnnotationsParentKeysFilterPrecedesLimit(t *testing.T) {
	s := queryTestStore(t)
	if _, _, err := s.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"OUT","data":{"key":"OUT","itemType":"journalArticle","title":"Out"}}`),
		json.RawMessage(`{"key":"IN","data":{"key":"IN","itemType":"journalArticle","title":"In"}}`),
		json.RawMessage(`{"key":"OUTPDF","data":{"key":"OUTPDF","itemType":"attachment","parentItem":"OUT"}}`),
		json.RawMessage(`{"key":"INPDF","data":{"key":"INPDF","itemType":"attachment","parentItem":"IN"}}`),
		json.RawMessage(`{"key":"OUTA","data":{"key":"OUTA","itemType":"annotation","parentItem":"OUTPDF","annotationText":"trust trust trust trust"}}`),
		json.RawMessage(`{"key":"INA","data":{"key":"INA","itemType":"annotation","parentItem":"INPDF","annotationText":"a long passage that mentions trust once among many other words"}}`),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for _, tc := range []struct {
		name string
		keys []string
		want []string
	}{
		{"nil is unfiltered", nil, []string{"OUTA"}},
		{"scope keeps in-scope hit under limit", []string{"IN"}, []string{"INA"}},
		{"empty scope matches nothing", []string{}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.SearchAnnotationsContext(context.Background(), AnnotationSearch{Query: "trust", Limit: 1, ParentKeys: tc.keys})
			if err != nil {
				t.Fatalf("SearchAnnotationsContext: %v", err)
			}
			out := []string{}
			for _, r := range got {
				var obj struct {
					Key string `json:"key"`
				}
				_ = json.Unmarshal(r.Data, &obj)
				out = append(out, obj.Key)
			}
			if strings.Join(out, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("keys = %v, want %v", out, tc.want)
			}
		})
	}
}

// A standalone attachment (no parentItem) owns its annotations itself: a
// scope that names the attachment, directly or as a collection member, must
// return them.
func TestSearchAnnotationsParentKeysMatchStandaloneAttachment(t *testing.T) {
	s := queryTestStore(t)
	if _, _, err := s.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"PAPER","data":{"key":"PAPER","itemType":"journalArticle","title":"Paper","collections":["COLL"]}}`),
		json.RawMessage(`{"key":"PAPERPDF","data":{"key":"PAPERPDF","itemType":"attachment","parentItem":"PAPER"}}`),
		json.RawMessage(`{"key":"SOLOPDF","data":{"key":"SOLOPDF","itemType":"attachment","collections":["COLL"]}}`),
		json.RawMessage(`{"key":"PAPERA","data":{"key":"PAPERA","itemType":"annotation","parentItem":"PAPERPDF","annotationText":"trust in the paper"}}`),
		json.RawMessage(`{"key":"SOLOA","data":{"key":"SOLOA","itemType":"annotation","parentItem":"SOLOPDF","annotationText":"trust in the standalone pdf"}}`),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for _, tc := range []struct {
		name string
		keys []string
		want []string
	}{
		{"item scope names the attachment", []string{"SOLOPDF"}, []string{"SOLOA"}},
		// The collection cohort is every member key: PAPER and SOLOPDF.
		{"collection scope contains the attachment", []string{"PAPER", "SOLOPDF"}, []string{"PAPERA", "SOLOA"}},
		{"child attachment key is not its own owner", []string{"PAPERPDF"}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.SearchAnnotationsContext(context.Background(), AnnotationSearch{Query: "trust", ParentKeys: tc.keys})
			if err != nil {
				t.Fatalf("SearchAnnotationsContext: %v", err)
			}
			out := []string{}
			for _, r := range got {
				var obj struct {
					Key string `json:"key"`
				}
				_ = json.Unmarshal(r.Data, &obj)
				out = append(out, obj.Key)
			}
			sort.Strings(out)
			if strings.Join(out, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("keys = %v, want %v", out, tc.want)
			}
		})
	}
}

// Upsert accepts flat payloads (fields at the root, no "data" envelope), so
// color filtering and the parent title must read that shape too.
func TestSearchAnnotationsReadsFlatPayloads(t *testing.T) {
	s := queryTestStore(t)
	if _, _, err := s.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"FLATP","itemType":"book","title":"Flat Paper"}`),
		json.RawMessage(`{"key":"FLATPDF","itemType":"attachment","parentItem":"FLATP"}`),
		json.RawMessage(`{"key":"FLATA","itemType":"annotation","parentItem":"FLATPDF","annotationText":"flat needle","annotationColor":"#ffd400"}`),
	}); err != nil {
		t.Fatalf("seed flat items: %v", err)
	}
	got, err := s.SearchAnnotationsContext(context.Background(), AnnotationSearch{Query: "needle", Colors: []string{"yellow", "#ffd400"}})
	if err != nil {
		t.Fatalf("SearchAnnotationsContext: %v", err)
	}
	if len(got) != 1 || got[0].ItemKey != "FLATP" || got[0].ItemTitle != "Flat Paper" {
		t.Fatalf("flat results = %+v, want FLATA under FLATP/Flat Paper", got)
	}
}

func TestSearchFulltextResolvesParentItemContext(t *testing.T) {
	s := queryTestStore(t)
	items := []json.RawMessage{
		json.RawMessage(`{"key":"KEEP","data":{"key":"KEEP","itemType":"journalArticle","title":"Kept Paper"}}`),
		json.RawMessage(`{"key":"TRASHED","data":{"key":"TRASHED","itemType":"journalArticle","title":"Trashed Paper"}}`),
		json.RawMessage(`{"key":"AKEEP","data":{"key":"AKEEP","itemType":"attachment","parentItem":"KEEP"}}`),
		json.RawMessage(`{"key":"ATRASH","data":{"key":"ATRASH","itemType":"attachment","parentItem":"TRASHED"}}`),
	}
	if _, _, err := s.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed full-text search items: %v", err)
	}
	if _, _, err := s.UpsertBatch("items-trash", []json.RawMessage{
		json.RawMessage(`{"key":"TRASHED","data":{"key":"TRASHED","itemType":"journalArticle"}}`),
	}); err != nil {
		t.Fatalf("seed full-text search trash: %v", err)
	}
	if _, err := s.UpsertKeyed(
		"fulltext",
		[]string{"AKEEP", "ATRASH", "ORPHAN"},
		[]json.RawMessage{
			json.RawMessage(`{"content":"before uniquely searchable passage after"}`),
			json.RawMessage(`{"content":"uniquely searchable passage in trash"}`),
			json.RawMessage(`{"content":"uniquely searchable passage without parent"}`),
		},
	); err != nil {
		t.Fatalf("seed full-text search documents: %v", err)
	}

	got, err := s.SearchFulltextContext(context.Background(), FulltextSearch{Query: "uniquely searchable", Limit: 10})
	if err != nil {
		t.Fatalf("SearchFulltextContext: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("full-text results = %+v, want one resolved live parent", got)
	}
	if got[0].ItemKey != "KEEP" || got[0].AttachmentKey != "AKEEP" || got[0].Title != "Kept Paper" {
		t.Fatalf("full-text result = %+v", got[0])
	}
	if !strings.Contains(got[0].Snippet, "uniquely searchable") {
		t.Fatalf("full-text snippet = %q, want matching passage", got[0].Snippet)
	}

	for _, structuralToken := range []string{"content", "fulltext"} {
		unrelated, err := s.SearchFulltextContext(context.Background(), FulltextSearch{Query: structuralToken, Limit: 10})
		if err != nil {
			t.Fatalf("SearchFulltextContext(%q): %v", structuralToken, err)
		}
		if len(unrelated) != 0 {
			t.Fatalf("structural token %q returned unrelated results: %+v", structuralToken, unrelated)
		}
	}

	oversized := strings.Repeat("界", maxFulltextSnippetBytes) + " boundaryneedle " + strings.Repeat("界", maxFulltextSnippetBytes)
	if _, err := s.UpsertKeyed("fulltext", []string{"AKEEP"}, []json.RawMessage{
		json.RawMessage(fmt.Sprintf(`{"content":%q}`, oversized)),
	}); err != nil {
		t.Fatalf("replace oversized full text: %v", err)
	}
	bounded, err := s.SearchFulltextContext(context.Background(), FulltextSearch{Query: "boundaryneedle", Limit: 10})
	if err != nil {
		t.Fatalf("SearchFulltextContext oversized: %v", err)
	}
	if len(bounded) != 1 {
		t.Fatalf("bounded full-text results = %+v, want one", bounded)
	}
	if len(bounded[0].Snippet) > maxFulltextSnippetBytes || !utf8.ValidString(bounded[0].Snippet) {
		t.Fatalf("bounded full-text snippet = bytes %d valid %v", len(bounded[0].Snippet), utf8.ValidString(bounded[0].Snippet))
	}
}
func TestSearchByTypeContext(t *testing.T) {
	s := queryTestStore(t)

	// Two resource types both containing the same FTS term. A missing
	// resource_type predicate would return both; correct predicate narrows.
	const sharedTerm = "uniquelytypedtoken"
	if err := s.Upsert("items", "ST01", json.RawMessage(`{"key":"ST01","data":{"key":"ST01","itemType":"journalArticle","title":"`+sharedTerm+`"}}`)); err != nil {
		t.Fatalf("seed item ST01: %v", err)
	}
	if err := s.Upsert("collections", "STCOLL", json.RawMessage(`{"key":"STCOLL","data":{"key":"STCOLL","name":"`+sharedTerm+`"}}`)); err != nil {
		t.Fatalf("seed collection STCOLL: %v", err)
	}
	if err := s.Upsert("items", "ST02", json.RawMessage(`{"key":"ST02","data":{"key":"ST02","itemType":"book","title":"`+sharedTerm+` again"}}`)); err != nil {
		t.Fatalf("seed item ST02: %v", err)
	}

	t.Run("type predicate narrows results", func(t *testing.T) {
		gotItems, err := s.SearchByTypeContext(context.Background(), sharedTerm, "items", 10)
		if err != nil {
			t.Fatalf("SearchByType items: %v", err)
		}
		if len(gotItems) != 2 {
			t.Fatalf("SearchByType items len = %d, want 2", len(gotItems))
		}
		for _, r := range gotItems {
			var o map[string]any
			_ = json.Unmarshal(r, &o)
			// Ensure the predicate did not leak a collection row.
			if _, ok := o["name"]; ok {
				t.Fatalf("SearchByType items returned a collection row: %s", string(r))
			}
		}

		gotColl, err := s.SearchByTypeContext(context.Background(), sharedTerm, "collections", 10)
		if err != nil {
			t.Fatalf("SearchByType collections: %v", err)
		}
		if len(gotColl) != 1 {
			t.Fatalf("SearchByType collections len = %d, want 1", len(gotColl))
		}
		var co map[string]any
		_ = json.Unmarshal(gotColl[0], &co)
		if co["key"] != "STCOLL" {
			t.Fatalf("SearchByType collections row = %s, want key STCOLL", string(gotColl[0]))
		}

		// A type with no match returns empty, not an error.
		gotTags, err := s.SearchByTypeContext(context.Background(), sharedTerm, "tags", 10)
		if err != nil {
			t.Fatalf("SearchByType tags: %v", err)
		}
		if len(gotTags) != 0 {
			t.Fatalf("SearchByType tags len = %d, want 0", len(gotTags))
		}
	})

	t.Run("limit contract matches Search", func(t *testing.T) {
		const clampTerm = "clampchecktoken"
		for i := 0; i < 60; i++ {
			k := fmt.Sprintf("CLP%03d", i)
			body := fmt.Sprintf(`{"key":%q,"data":{"key":%q,"itemType":"journalArticle","title":%q}}`, k, k, clampTerm+" "+k)
			if err := s.Upsert("items", k, json.RawMessage(body)); err != nil {
				t.Fatalf("seed clamp item %s: %v", k, err)
			}
		}
		got, err := s.SearchByTypeContext(context.Background(), clampTerm, "items", 5)
		if err != nil {
			t.Fatalf("SearchByType limit 5: %v", err)
		}
		if len(got) != 5 {
			t.Fatalf("SearchByType limit 5 len = %d, want 5", len(got))
		}
		// A limit of 0 applies the interactive default of 50.
		got, err = s.SearchByTypeContext(context.Background(), clampTerm, "items", 0)
		if err != nil {
			t.Fatalf("SearchByType limit 0: %v", err)
		}
		if len(got) != 50 {
			t.Fatalf("SearchByType limit 0 len = %d, want 50 (interactive default)", len(got))
		}
		// A negative limit means no limit, so a caller can enumerate the whole
		// cohort for one resource type. Clamping it to 50 here would silently
		// truncate that enumeration and diverge from Search.
		for _, lim := range []int{-1, -100} {
			got, err := s.SearchByTypeContext(context.Background(), clampTerm, "items", lim)
			if err != nil {
				t.Fatalf("SearchByType limit %d: %v", lim, err)
			}
			if len(got) != 60 {
				t.Fatalf("SearchByType limit %d len = %d, want all 60 (negative means no limit)", lim, len(got))
			}
		}
		got, err = s.SearchByTypeContext(context.Background(), clampTerm, "items", 60)
		if err != nil {
			t.Fatalf("SearchByType limit 60: %v", err)
		}
		if len(got) != 60 {
			t.Fatalf("SearchByType limit 60 len = %d, want 60", len(got))
		}
		if !strings.Contains(string(got[0]), clampTerm) {
			t.Fatalf("SearchByType result missing search term: %s", string(got[0]))
		}
	})
}

func TestQueryCollectionChildrenOrdersAndPaginates(t *testing.T) {
	s := queryTestStore(t)
	collections := []json.RawMessage{
		json.RawMessage(`{"key":"Z","version":1,"data":{"name":"Beta","parentCollection":"P"}}`),
		json.RawMessage(`{"key":"A","version":1,"data":{"name":"Alpha","parentCollection":"P"}}`),
		json.RawMessage(`{"key":"B","version":1,"data":{"name":"Beta","parentCollection":"P"}}`),
		json.RawMessage(`{"key":"X","version":1,"data":{"name":"Other","parentCollection":"Q"}}`),
	}
	if _, _, err := s.UpsertBatch("collections", collections); err != nil {
		t.Fatalf("seed collections: %v", err)
	}
	for _, tc := range []struct {
		q    CollectionQuery
		want string
	}{
		{CollectionQuery{Parent: "P"}, "A,B,Z"},
		{CollectionQuery{Parent: "P", Limit: 1, Start: 1}, "B"},
		{CollectionQuery{Parent: "P", Start: 2}, "Z"},
		{CollectionQuery{Parent: "P", Start: 4}, ""},
	} {
		got, err := s.QueryCollectionChildrenContext(context.Background(), tc.q)
		if err != nil {
			t.Fatalf("query %+v: %v", tc.q, err)
		}
		if keys := strings.Join(itemKeys(t, got), ","); keys != tc.want {
			t.Errorf("query %+v: keys %q, want %q", tc.q, keys, tc.want)
		}
	}
}

func TestQueryTagsFiltersOrdersAndPaginates(t *testing.T) {
	s := queryTestStore(t)
	tags := []json.RawMessage{
		json.RawMessage(`{"tag":"Beta","meta":{"type":0,"numItems":1}}`),
		json.RawMessage(`{"tag":"alphabet","meta":{"type":1,"numItems":1}}`),
		json.RawMessage(`{"tag":"Alpha","meta":{"type":0,"numItems":1}}`),
		json.RawMessage(`{"tag":"100% reviewed","meta":{"type":0,"numItems":1}}`),
		json.RawMessage(`{"tag":"Under_score","meta":{"type":0,"numItems":1}}`),
		json.RawMessage(`{"tag":"A B","meta":{"type":0,"numItems":1}}`),
	}
	if _, _, err := s.UpsertBatch("tags", tags); err != nil {
		t.Fatalf("seed tags: %v", err)
	}

	got, err := s.QueryTagsContext(context.Background(), TagQuery{Query: "PH", QueryMode: "contains"})
	if err != nil {
		t.Fatalf("contains query: %v", err)
	}
	if names := tagNames(t, got); !equalStrings(names, []string{"Alpha", "alphabet"}) {
		t.Fatalf("contains names = %v, want [Alpha alphabet]", names)
	}

	got, err = s.QueryTagsContext(context.Background(), TagQuery{Query: "Alp", QueryMode: "startsWith", Limit: 1, Start: 1})
	if err != nil {
		t.Fatalf("startsWith pagination: %v", err)
	}
	if names := tagNames(t, got); !equalStrings(names, []string{"alphabet"}) {
		t.Fatalf("startsWith page = %v, want [alphabet]", names)
	}

	got, err = s.QueryTagsContext(context.Background(), TagQuery{Query: " B", QueryMode: "contains"})
	if err != nil {
		t.Fatalf("whitespace query: %v", err)
	}
	if names := tagNames(t, got); !equalStrings(names, []string{"A B"}) {
		t.Fatalf("whitespace query names = %v, want [A B]", names)
	}

	for query, want := range map[string]string{"100%": "100% reviewed", "Under_": "Under_score"} {
		got, err = s.QueryTagsContext(context.Background(), TagQuery{Query: query})
		if err != nil {
			t.Fatalf("literal query %q: %v", query, err)
		}
		if names := tagNames(t, got); !equalStrings(names, []string{want}) {
			t.Fatalf("literal query %q names = %v, want [%s]", query, names, want)
		}
	}

	if _, err := s.QueryTagsContext(context.Background(), TagQuery{QueryMode: "prefix"}); err == nil {
		t.Fatal("invalid query mode returned nil error")
	}
}

// Live tag filtering folds with strings.ToLower; SQLite's LIKE folds ASCII
// only, which hid "Écologie" from the query "é".
func TestQueryTagsFoldsNonASCIICase(t *testing.T) {
	s := queryTestStore(t)
	if _, _, err := s.UpsertBatch("tags", []json.RawMessage{
		json.RawMessage(`{"tag":"Écologie","meta":{"type":0,"numItems":1}}`),
		json.RawMessage(`{"tag":"economy","meta":{"type":0,"numItems":1}}`),
		json.RawMessage(`{"tag":"ΣΟΦΙΑ","meta":{"type":0,"numItems":1}}`),
	}); err != nil {
		t.Fatalf("seed tags: %v", err)
	}
	for _, tc := range []struct{ query, mode, want string }{
		{"é", "contains", "Écologie"},
		{"éco", "startsWith", "Écologie"},
		{"σοφ", "contains", "ΣΟΦΙΑ"},
	} {
		got, err := s.QueryTagsContext(context.Background(), TagQuery{Query: tc.query, QueryMode: tc.mode})
		if err != nil {
			t.Fatalf("QueryTags %q: %v", tc.query, err)
		}
		if len(got) != 1 || !strings.Contains(string(got[0]), tc.want) {
			t.Errorf("q=%q mode=%s = %s, want only %s", tc.query, tc.mode, got, tc.want)
		}
	}
}

func TestQueryTagsCollectionScopeUsesItemTagMembership(t *testing.T) {
	s := queryTestStore(t)
	tags := []json.RawMessage{
		json.RawMessage(`{"tag":"Manual","meta":{"type":0,"numItems":1}}`),
		json.RawMessage(`{"tag":"Shared","meta":{"type":0,"numItems":1}}`),
		json.RawMessage(`{"tag":"Shared","meta":{"type":1,"numItems":1}}`),
		json.RawMessage(`{"tag":"Elsewhere","meta":{"type":0,"numItems":1}}`),
	}
	if _, _, err := s.UpsertBatch("tags", tags); err != nil {
		t.Fatalf("seed tags: %v", err)
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"C1","data":{"key":"C1","itemType":"book","collections":["COL1"],"tags":[{"tag":"Manual","type":0},{"tag":"Shared","type":1}]}}`),
		json.RawMessage(`{"key":"C2","data":{"key":"C2","itemType":"book","collections":["COL2"],"tags":[{"tag":"Elsewhere","type":0},{"tag":"Shared","type":0}]}}`),
	}
	if _, _, err := s.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed items: %v", err)
	}

	got, err := s.QueryTagsContext(context.Background(), TagQuery{Name: "Shared"})
	if err != nil {
		t.Fatalf("exact duplicate-name query: %v", err)
	}
	if names := tagNamesWithTypes(t, got); !equalStrings(names, []string{"Shared:0", "Shared:1"}) {
		t.Fatalf("exact duplicate-name tags = %v, want [Shared:0 Shared:1]", names)
	}

	got, err = s.QueryTagsContext(context.Background(), TagQuery{Collection: "COL1"})
	if err != nil {
		t.Fatalf("collection query: %v", err)
	}
	if names := tagNamesWithTypes(t, got); !equalStrings(names, []string{"Manual:0", "Shared:1"}) {
		t.Fatalf("collection tags = %v, want [Manual:0 Shared:1]", names)
	}
}

func tagNames(t *testing.T, rows []json.RawMessage) []string {
	t.Helper()
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		var tag struct {
			Tag string `json:"tag"`
		}
		if err := json.Unmarshal(row, &tag); err != nil {
			t.Fatalf("decode tag %s: %v", string(row), err)
		}
		names = append(names, tag.Tag)
	}
	return names
}

func tagNamesWithTypes(t *testing.T, rows []json.RawMessage) []string {
	t.Helper()
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		var tag struct {
			Tag  string `json:"tag"`
			Meta struct {
				Type int `json:"type"`
			} `json:"meta"`
		}
		if err := json.Unmarshal(row, &tag); err != nil {
			t.Fatalf("decode tag %s: %v", string(row), err)
		}
		names = append(names, fmt.Sprint(tag.Tag, ":", tag.Meta.Type))
	}
	return names
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// A single-character term matches a large share of any library through the
// porter tokenizer while telling nothing about which item is meant, so it is
// dropped before the OR expression is built. Asserted on the query AND on a
// real search, because the query is only interesting for what it stops
// matching.
func TestTitleCandidatesDropSingleCharacterTerms(t *testing.T) {
	if got, want := titleCandidateMatchQuery("A Study of X Networks"), `"Study" OR "of" OR "Networks"`; got != want {
		t.Errorf("match query = %s, want %s", got, want)
	}

	s := queryTestStore(t)
	if _, _, err := s.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"SNGL","version":1,"data":{"key":"SNGL","itemType":"journalArticle","title":"A Study of Random Forests"}}`),
	}); err != nil {
		t.Fatalf("seed single-letter title: %v", err)
	}
	// The index really does hold "a" for that item, so the drop is what keeps
	// it out of the candidate set rather than the tokenizer never matching.
	var indexed int
	row := s.DB().QueryRowContext(context.Background(),
		`SELECT count(*) FROM resources_fts WHERE resources_fts MATCH '"a"'`)
	if err := row.Scan(&indexed); err != nil {
		t.Fatalf("probing the index for a one-character term: %v", err)
	}
	if indexed == 0 {
		t.Fatal(`the index holds no "a" term, so this test cannot show what the drop prevents`)
	}
	rows, err := s.TitleCandidates(context.Background(), "A", 10)
	if err != nil {
		t.Fatalf("TitleCandidates: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("candidates = %d, want none: a one-character title names no item", len(rows))
	}
}

// Past roughly two dozen terms the extra words add candidates without changing
// which candidate ranks first, so the OR expression is capped rather than
// growing one clause per word of a very long title.
func TestTitleCandidateMatchQueryCapsTheTermCount(t *testing.T) {
	words := make([]string, 0, titleCandidateMaxTerms*2)
	for i := range titleCandidateMaxTerms * 2 {
		words = append(words, fmt.Sprintf("term%02d", i))
	}
	query := titleCandidateMatchQuery(strings.Join(words, " "))

	terms := strings.Split(query, " OR ")
	if len(terms) != titleCandidateMaxTerms {
		t.Fatalf("terms = %d, want the cap of %d", len(terms), titleCandidateMaxTerms)
	}
	// The cap keeps the leading terms: a title is truncated from the end, not
	// sampled, so the query stays the prefix of what the caller typed.
	if terms[0] != `"term00"` || terms[len(terms)-1] != fmt.Sprintf(`"term%02d"`, titleCandidateMaxTerms-1) {
		t.Errorf("terms = %v, want term00..term%02d", terms, titleCandidateMaxTerms-1)
	}
	if strings.Contains(query, fmt.Sprintf("term%02d", titleCandidateMaxTerms)) {
		t.Errorf("query kept a term past the cap: %s", query)
	}
}

// A library synced by an older binary keeps its FTS row under that binary's
// rowid scheme; the current writer deletes only the row under the current
// scheme and inserts its own, so one item ends up with two indexed documents.
// A real 4906-item library held two 'items' documents for 4063 of its items —
// one rowid from sha256(resource_type\x00id), one from an FNV-1a hash of the
// same string — and `items find --title` printed the same key, title and score
// twice in near_title_matches, spending two of five suggestion slots on one
// suggestion.
//
// So the candidate query must return one row per ITEM, not one per document.
// The second document is seeded the way the residue really looks, and the
// count is asserted first: without it the test would pass on a store that
// never held the duplicate at all.
func TestTitleCandidatesReturnAnItemOnceWhenTheIndexHoldsTwoDocuments(t *testing.T) {
	s := queryTestStore(t)
	if _, _, err := s.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"FB2YZV5Z","version":1,"data":{"key":"FB2YZV5Z","itemType":"journalArticle","title":"Bushfire investigations in Australia"}}`),
	}); err != nil {
		t.Fatalf("seed item: %v", err)
	}
	legacy := fnv.New64a()
	_, _ = legacy.Write([]byte("items\x00FB2YZV5Z"))
	legacyRowID := int64(legacy.Sum64() & 0x7FFFFFFFFFFFFFFF)
	if legacyRowID == ftsRowID("items", "FB2YZV5Z") {
		t.Fatal("the legacy rowid collides with the current one, so this seeds no second document")
	}
	if _, err := s.DB().ExecContext(context.Background(),
		`INSERT INTO resources_fts (rowid, id, resource_type, content) VALUES (?, 'FB2YZV5Z', 'items', ?)`,
		legacyRowID, "Bushfire investigations in Australia journalArticle FB2YZV5Z",
	); err != nil {
		t.Fatalf("seed the legacy index row: %v", err)
	}

	var documents int
	if err := s.DB().QueryRowContext(context.Background(),
		`SELECT count(*) FROM resources_fts WHERE id = 'FB2YZV5Z' AND resource_type = 'items'`,
	).Scan(&documents); err != nil {
		t.Fatalf("count indexed documents: %v", err)
	}
	if documents != 2 {
		t.Fatalf("indexed documents = %d, want 2: the duplicate this defends against is not present", documents)
	}

	rows, err := s.TitleCandidates(context.Background(), "Bushfire investigations in Australia", 10)
	if err != nil {
		t.Fatalf("TitleCandidates: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("candidates = %d, want 1: two indexed documents are still one item\n%s", len(rows), rows)
	}
}
