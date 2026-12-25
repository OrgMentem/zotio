// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/store"
)

// ssLocalNoon is local noon on a calendar day, in the RFC 3339 UTC form the
// API stores. Local noon keeps the day stable under DATE(x, 'localtime').
func ssLocalNoon(year int, month time.Month, day int) string {
	return time.Date(year, month, day, 12, 0, 0, 0, time.Local).UTC().Format(time.RFC3339)
}

func ssItem(key, itemType string, fields map[string]any) json.RawMessage {
	data := map[string]any{"key": key, "itemType": itemType, "dateAdded": ssLocalNoon(2022, time.June, 1)}
	for name, value := range fields {
		data[name] = value
	}
	raw, err := json.Marshal(map[string]any{"key": key, "version": 1, "data": data})
	if err != nil {
		panic(err)
	}
	return raw
}

func ssCreator(kind, first, last string) map[string]any {
	return map[string]any{"creatorType": kind, "firstName": first, "lastName": last}
}

func ssTags(names ...string) []map[string]any {
	tags := make([]map[string]any, len(names))
	for i, name := range names {
		tags[i] = map[string]any{"tag": name, "type": 0}
	}
	return tags
}

// seedSavedSearchStore mirrors a small library. Expected sets in the tests
// below are derived by hand from Zotero's search.js semantics:
//
//	A1 article  "Séance on Deep Learning"  2020-03-15  Jane Smith (author), Bob Lee (editor)
//	            tags ai, To Read; collection C1; Nature; DOI; added 2021-05-10
//	A2 book     "Gardening Basics"         "March 2019" Acme Press (single field)
//	            tag garden; collection C2; Penguin; added 2019-03-01
//	A3 article  "Learning Theory"          2021  Jane Smith (author); tag ai
//	A4 paper    "Neural Nets"              2018-07; proceedingsTitle ICML
//	A5 article  "Subtopic"                 collection C1a (child of C1)
//	B1 attachment "Full Text PDF", child of A1, tag child-only
//	N1 note, child of A3
//	T1 (trash)  "Deep trash"; TC1 attachment under T1 "Deep trash child"
func seedSavedSearchStore(t *testing.T, searches map[string]string) *store.Store {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "zotio.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	items := []json.RawMessage{
		ssItem("A1", "journalArticle", map[string]any{
			"title": "Séance on Deep Learning", "date": "2020-03-15", "publicationTitle": "Nature", "DOI": "10.1/abc",
			"creators":    []map[string]any{ssCreator("author", "Jane", "Smith"), ssCreator("editor", "Bob", "Lee")},
			"tags":        ssTags("ai", "To Read"),
			"collections": []string{"C1"},
			"dateAdded":   ssLocalNoon(2021, time.May, 10),
		}),
		ssItem("A2", "book", map[string]any{
			"title": "Gardening Basics", "date": "March 2019", "publisher": "Penguin",
			"creators":    []map[string]any{{"creatorType": "author", "name": "Acme Press"}},
			"tags":        ssTags("garden"),
			"collections": []string{"C2"},
			"dateAdded":   ssLocalNoon(2019, time.March, 1),
		}),
		ssItem("A3", "journalArticle", map[string]any{
			"title": "Learning Theory", "date": "2021",
			"creators": []map[string]any{ssCreator("author", "Jane", "Smith")},
			"tags":     ssTags("ai"),
		}),
		ssItem("A4", "conferencePaper", map[string]any{"title": "Neural Nets", "date": "2018-07", "proceedingsTitle": "ICML"}),
		ssItem("A5", "journalArticle", map[string]any{"title": "Subtopic", "collections": []string{"C1a"}}),
		ssItem("B1", "attachment", map[string]any{"title": "Full Text PDF", "parentItem": "A1", "tags": ssTags("child-only")}),
		ssItem("N1", "note", map[string]any{"parentItem": "A3"}),
		ssItem("TC1", "attachment", map[string]any{"title": "Deep trash child", "parentItem": "T1"}),
		ssItem("LIVE1", "journalArticle", map[string]any{"title": "Only reachable live"}),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	if _, _, err := db.UpsertBatch("items-trash", []json.RawMessage{
		ssItem("T1", "journalArticle", map[string]any{"title": "Deep trash"}),
	}); err != nil {
		t.Fatalf("seed trash: %v", err)
	}
	collections := []json.RawMessage{
		json.RawMessage(`{"key":"C1","version":1,"data":{"key":"C1","name":"One","parentCollection":false}}`),
		json.RawMessage(`{"key":"C1a","version":1,"data":{"key":"C1a","name":"One A","parentCollection":"C1"}}`),
		json.RawMessage(`{"key":"C2","version":1,"data":{"key":"C2","name":"Two","parentCollection":false}}`),
	}
	if _, _, err := db.UpsertBatch("collections", collections); err != nil {
		t.Fatalf("seed collections: %v", err)
	}
	for key, conditions := range searches {
		def := `{"key":"` + key + `","version":3,"data":{"key":"` + key + `","name":"search ` + key + `","conditions":` + conditions + `}}`
		if _, _, err := db.UpsertBatch("searches", []json.RawMessage{json.RawMessage(def)}); err != nil {
			t.Fatalf("seed search %s: %v", key, err)
		}
	}
	if err := db.SaveSyncState("items", "", len(items)); err != nil {
		t.Fatalf("seed items sync state: %v", err)
	}
	return db
}

func ssConds(conds ...[3]string) string {
	out := make([]map[string]string, len(conds))
	for i, c := range conds {
		out[i] = map[string]string{"condition": c[0], "operator": c[1], "value": c[2]}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func ssKeys(keys ...string) []string {
	sort.Strings(keys)
	return keys
}

// Each case is one saved search whose expected key set is written from
// Zotero's semantics, not from the evaluator's output.
func TestSavedSearchLocalEvaluatesSupportedOperators(t *testing.T) {
	cases := []struct {
		name       string
		conditions string
		want       []string
	}{
		// Text fields: case/accent-insensitive, base-field mapping.
		{"title contains folds accents", ssConds([3]string{"title", "contains", "seance"}), ssKeys("A1")},
		{"title contains is case-insensitive", ssConds([3]string{"title", "contains", "LEARNING"}), ssKeys("A1", "A3")},
		{"title is", ssConds([3]string{"title", "is", "gardening basics"}), ssKeys("A2")},
		{"title beginsWith", ssConds([3]string{"title", "beginsWith", "neural"}), ssKeys("A4")},
		{"title doesNotContain matches items without a title", ssConds([3]string{"title", "doesNotContain", "learning"}), ssKeys("A2", "A4", "A5", "B1", "LIVE1", "N1")},
		{"title isNot", ssConds([3]string{"title", "isNot", "Subtopic"}), ssKeys("A1", "A2", "A3", "A4", "B1", "LIVE1", "N1")},
		{"publicationTitle covers type-specific base fields", ssConds([3]string{"publicationTitle", "is", "icml"}), ssKeys("A4")},
		{"publisher contains", ssConds([3]string{"publisher", "contains", "pengu"}), ssKeys("A2")},
		{"field isNotEmpty", ssConds([3]string{"DOI", "isNotEmpty", ""}), ssKeys("A1")},
		{"field isEmpty", ssConds([3]string{"DOI", "isEmpty", ""}), ssKeys("A2", "A3", "A4", "A5", "B1", "LIVE1", "N1")},
		// Creators.
		{"creator contains full name", ssConds([3]string{"creator", "contains", "jane smith"}), ssKeys("A1", "A3")},
		{"creator is single-field name", ssConds([3]string{"creator", "is", "acme press"}), ssKeys("A2")},
		{"creator isNot", ssConds([3]string{"creator", "isNot", "jane smith"}), ssKeys("A2", "A4", "A5", "B1", "LIVE1", "N1")},
		{"author ignores editors", ssConds([3]string{"author", "is", "bob lee"}), ssKeys()},
		{"editor matches editors", ssConds([3]string{"editor", "is", "bob lee"}), ssKeys("A1")},
		// Tags, including child items, which carry their own tags.
		{"tag is is case-insensitive", ssConds([3]string{"tag", "is", "AI"}), ssKeys("A1", "A3")},
		{"tag contains", ssConds([3]string{"tag", "contains", "read"}), ssKeys("A1")},
		{"tag matches a child item", ssConds([3]string{"tag", "is", "child-only"}), ssKeys("B1")},
		{"tag isNot", ssConds([3]string{"tag", "isNot", "ai"}), ssKeys("A2", "A4", "A5", "B1", "LIVE1", "N1")},
		// Collections.
		{"collection is", ssConds([3]string{"collection", "is", "C1"}), ssKeys("A1")},
		{"collection is recursive", ssConds([3]string{"collection", "is", "C1"}, [3]string{"recursive", "true", ""}), ssKeys("A1", "A5")},
		{"collection isNot", ssConds([3]string{"collection", "isNot", "C2"}), ssKeys("A1", "A3", "A4", "A5", "B1", "LIVE1", "N1")},
		// Item type.
		{"itemType is", ssConds([3]string{"itemType", "is", "book"}), ssKeys("A2")},
		{"itemType isNot", ssConds([3]string{"itemType", "isNot", "journalArticle"}), ssKeys("A2", "A4", "B1", "N1")},
		// Dates: a YYYY value spans the year, isBefore/isAfter are strict.
		{"date is a year", ssConds([3]string{"date", "is", "2020"}), ssKeys("A1")},
		{"date is a month", ssConds([3]string{"date", "is", "2020-03"}), ssKeys("A1")},
		{"date is a wrong month", ssConds([3]string{"date", "is", "2020-04"}), ssKeys()},
		{"date is a day", ssConds([3]string{"date", "is", "2020-03-15"}), ssKeys("A1")},
		{"date is parses freeform month year", ssConds([3]string{"date", "is", "2019-03"}), ssKeys("A2")},
		{"date isBefore a year", ssConds([3]string{"date", "isBefore", "2020"}), ssKeys("A2", "A4")},
		{"date isAfter a year", ssConds([3]string{"date", "isAfter", "2020"}), ssKeys("A3")},
		{"date isAfter a month is after the month", ssConds([3]string{"date", "isAfter", "2019-03"}), ssKeys("A1", "A3")},
		{"date isNot", ssConds([3]string{"date", "isNot", "2020"}), ssKeys("A2", "A3", "A4", "A5", "B1", "LIVE1", "N1")},
		{"dateAdded is a day", ssConds([3]string{"dateAdded", "is", "2021-05-10"}), ssKeys("A1")},
		{"dateAdded isBefore a year", ssConds([3]string{"dateAdded", "isBefore", "2020"}), ssKeys("A2")},
		{"dateAdded isAfter a day", ssConds([3]string{"dateAdded", "isAfter", "2021-05-10"}), ssKeys("A3", "A4", "A5", "B1", "LIVE1", "N1")},
		{"dateAdded isBefore a date-time", ssConds([3]string{"dateAdded", "isBefore", "2020-01-01 00:00:00"}), ssKeys("A2")},
		// joinMode.
		{"default join is all", ssConds([3]string{"title", "contains", "learning"}, [3]string{"tag", "is", "to read"}), ssKeys("A1")},
		{"joinMode all", ssConds([3]string{"joinMode", "all", ""}, [3]string{"title", "contains", "learning"}, [3]string{"tag", "is", "garden"}), ssKeys()},
		{"joinMode any", ssConds([3]string{"joinMode", "any", ""}, [3]string{"title", "contains", "learning"}, [3]string{"tag", "is", "garden"}), ssKeys("A1", "A2", "A3")},
		// Child-item flags.
		{"noChildren drops child matches", ssConds([3]string{"tag", "is", "child-only"}, [3]string{"noChildren", "true", ""}), ssKeys()},
		{"noChildren false keeps them", ssConds([3]string{"tag", "is", "child-only"}, [3]string{"noChildren", "false", ""}), ssKeys("B1")},
		{"includeParents adds the parent", ssConds([3]string{"tag", "is", "child-only"}, [3]string{"includeParents", "true", ""}), ssKeys("A1", "B1")},
		{"includeChildren adds child notes and attachments", ssConds([3]string{"title", "is", "learning theory"}, [3]string{"includeChildren", "true", ""}), ssKeys("A3", "N1")},
		{"includeParentsAndChildren", ssConds([3]string{"title", "contains", "learning"}, [3]string{"includeParentsAndChildren", "true", ""}), ssKeys("A1", "A3", "B1", "N1")},
		{"include flags apply whatever their position", ssConds([3]string{"includeParents", "true", ""}, [3]string{"tag", "is", "child-only"}), ssKeys("A1", "B1")},
		// Trash: neither a trashed item nor its children match, even a negation.
		{"trashed items and their children never match", ssConds([3]string{"title", "contains", "trash"}), ssKeys()},
		{"trashed items are absent from a negation too", ssConds([3]string{"title", "doesNotContain", "zzz"}), ssKeys("A1", "A2", "A3", "A4", "A5", "B1", "LIVE1", "N1")},
	}

	searches := make(map[string]string, len(cases))
	for i, tc := range cases {
		searches["S"+string(rune('a'+i/26))+string(rune('a'+i%26))] = tc.conditions
	}
	db := seedSavedSearchStore(t, searches)

	for i, tc := range cases {
		key := "S" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		t.Run(tc.name, func(t *testing.T) {
			got, err := evaluateSavedSearchLocal(context.Background(), db, key)
			if err != nil {
				t.Fatalf("evaluate: %v", err)
			}
			want := tc.want
			if want == nil {
				want = []string{}
			}
			gotKeys := got.Keys
			if gotKeys == nil {
				gotKeys = []string{}
			}
			if !reflect.DeepEqual(gotKeys, want) {
				t.Fatalf("keys = %v, want %v (conditions %s)", gotKeys, want, tc.conditions)
			}
		})
	}
}

func TestSavedSearchLocalTopLevelKeysDropChildren(t *testing.T) {
	db := seedSavedSearchStore(t, map[string]string{
		"SS1": ssConds([3]string{"title", "contains", "learning"}, [3]string{"includeParentsAndChildren", "true", ""}),
	})
	got, err := evaluateSavedSearchLocal(context.Background(), db, "SS1")
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if want := ssKeys("A1", "A3", "B1", "N1"); !reflect.DeepEqual(got.Keys, want) {
		t.Fatalf("keys = %v, want %v", got.Keys, want)
	}
	if want := ssKeys("A1", "A3"); !reflect.DeepEqual(got.TopLevelKeys, want) {
		t.Fatalf("top-level keys = %v, want %v", got.TopLevelKeys, want)
	}
}

// seedAnyFieldStore extends the shared library with the items an empty
// anyField search must tell apart. Zotero 10.0.3 expands anyField contains ""
// to field/tag/note/annotationText/annotationComment/creator contains "",
// each a LIKE '%%'. That selects an item with ANY itemData value, tag,
// creator, annotation text, or annotation comment, and nothing else, so an
// item with none of those is excluded even when it is in the collection:
//
//	E1 article, empty title, in C1                      no value: excluded
//	E3 article with only a tag, in C1                   included
//	E4 book with only a creator, in C1                  included
//	E5 annotation with text, under B1                   included
//	E6 annotation with only a type, under B1            excluded
//
// N1 gains a tag so no note depends on the note index (tested separately).
func seedAnyFieldStore(t *testing.T, searches map[string]string) *store.Store {
	t.Helper()
	db := seedSavedSearchStore(t, searches)
	extra := []json.RawMessage{
		ssItem("E1", "journalArticle", map[string]any{"title": "", "collections": []string{"C1"}}),
		ssItem("E3", "journalArticle", map[string]any{"tags": ssTags("solo"), "collections": []string{"C1"}}),
		ssItem("E4", "book", map[string]any{
			"creators": []map[string]any{ssCreator("author", "Ann", "Only")}, "collections": []string{"C1"},
		}),
		ssItem("E5", "annotation", map[string]any{
			"parentItem": "B1", "annotationType": "highlight", "annotationText": "hl", "annotationComment": "",
		}),
		ssItem("E6", "annotation", map[string]any{
			"parentItem": "B1", "annotationType": "image", "annotationText": "", "annotationComment": "",
		}),
		ssItem("N1", "note", map[string]any{"parentItem": "A3", "note": "<p>x</p>", "tags": ssTags("noted")}),
	}
	if _, _, err := db.UpsertBatch("items", extra); err != nil {
		t.Fatalf("seed anyField items: %v", err)
	}
	return db
}

func evalSavedSearchKeys(t *testing.T, db *store.Store, key string) []string {
	t.Helper()
	got, err := evaluateSavedSearchLocal(context.Background(), db, key)
	if err != nil {
		t.Fatalf("evaluate %s: %v", key, err)
	}
	if got.Keys == nil {
		return []string{}
	}
	return got.Keys
}

// Zotero saves the untouched default row of a new search as
// {anyField contains ""}. It is not match-all: the collection's items that
// carry no value are dropped (joinMode all) or merely added by the
// collection itself (joinMode any).
func TestSavedSearchLocalAnyFieldEmptyContains(t *testing.T) {
	anyField := [3]string{"anyField", "contains", ""}
	collection := [3]string{"collection", "is", "C1"}
	cases := []struct {
		name       string
		conditions string
		want       []string
	}{
		{"joinMode all, recursive collection", ssConds([3]string{"joinMode", "all", ""}, collection, [3]string{"recursive", "true", ""}, anyField), ssKeys("A1", "A5", "E3", "E4")},
		{"default joinMode, anyField first", ssConds(anyField, collection, [3]string{"recursive", "true", ""}), ssKeys("A1", "A5", "E3", "E4")},
		{"joinMode all, flat collection", ssConds(collection, anyField), ssKeys("A1", "E3", "E4")},
		{"joinMode any, collection adds its valueless items", ssConds([3]string{"joinMode", "any", ""}, collection, anyField), ssKeys("A1", "A2", "A3", "A4", "A5", "B1", "E1", "E3", "E4", "E5", "LIVE1", "N1")},
		{"joinMode any, anyField alone excludes the valueless", ssConds([3]string{"joinMode", "any", ""}, anyField, [3]string{"tag", "is", "garden"}), ssKeys("A1", "A2", "A3", "A4", "A5", "B1", "E3", "E4", "E5", "LIVE1", "N1")},
		{"anyField alone", ssConds(anyField), ssKeys("A1", "A2", "A3", "A4", "A5", "B1", "E3", "E4", "E5", "LIVE1", "N1")},
		{"doesNotContain selects nothing", ssConds(collection, [3]string{"anyField", "doesNotContain", ""}), ssKeys()},
		{"doesNotContain adds nothing under joinMode any", ssConds([3]string{"joinMode", "any", ""}, [3]string{"collection", "is", "C2"}, [3]string{"anyField", "doesNotContain", ""}), ssKeys("A2")},
		{"include flags widen a contains hit", ssConds([3]string{"collection", "is", "C1"}, anyField, [3]string{"includeChildren", "true", ""}), ssKeys("A1", "B1", "E3", "E4")},
	}
	searches := make(map[string]string, len(cases))
	for i, tc := range cases {
		searches["AF"+string(rune('a'+i))] = tc.conditions
	}
	db := seedAnyFieldStore(t, searches)
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.want
			if want == nil {
				want = []string{}
			}
			got := evalSavedSearchKeys(t, db, "AF"+string(rune('a'+i)))
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("keys = %v, want %v (conditions %s)", got, want, tc.conditions)
			}
		})
	}
}

// A note matches anyField contains "" only while Zotero's note index is
// unfinished (getNoteContentSQL returns null and the note condition scans
// every note row); once built, an empty term matches no note text. The
// mirror cannot tell the two apart, so a result that differs between them is
// refused, and one that does not is returned.
func TestSavedSearchLocalAnyFieldRefusesWhenNoteIndexStateMatters(t *testing.T) {
	anyField := [3]string{"anyField", "contains", ""}
	db := seedSavedSearchStore(t, map[string]string{
		// N1 (a bare child note of A3) is in neither collection: the readings agree.
		"NA": ssConds([3]string{"collection", "is", "C1"}, anyField),
		// joinMode any lets the bare note in on the pending reading only.
		"NB": ssConds([3]string{"joinMode", "any", ""}, [3]string{"collection", "is", "C2"}, anyField),
	})
	if got, want := evalSavedSearchKeys(t, db, "NA"), ssKeys("A1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	_, err := evaluateSavedSearchLocal(context.Background(), db, "NB")
	var unsupported *savedSearchUnsupportedError
	if !errors.As(err, &unsupported) || !strings.Contains(err.Error(), "indexing note text") {
		t.Fatalf("err = %v, want a note-index refusal", err)
	}

	// A bare note placed in the collection changes the all-mode result.
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		ssItem("N2", "note", map[string]any{"note": "<p>y</p>", "collections": []string{"C1"}}),
	}); err != nil {
		t.Fatalf("seed note: %v", err)
	}
	_, err = evaluateSavedSearchLocal(context.Background(), db, "NA")
	if !errors.As(err, &unsupported) || !strings.Contains(err.Error(), "indexing note text") {
		t.Fatalf("err = %v, want a note-index refusal with the note in the collection", err)
	}
}

// Zotero keeps an itemNotes row for an attachment whose note was set and
// then cleared, and the pending-index note scan matches it. The mirror shows
// only an empty or absent note, so an attachment with no itemData value, tag,
// or creator may or may not match anyField contains "". A result that depends
// on it is refused; an attachment with its own value matches either way.
func TestSavedSearchLocalAnyFieldRefusesBareAttachment(t *testing.T) {
	anyField := [3]string{"anyField", "contains", ""}
	db := seedSavedSearchStore(t, map[string]string{
		"AA": ssConds([3]string{"collection", "is", "C3"}, anyField),
		"AB": ssConds([3]string{"collection", "is", "C3"}, anyField, [3]string{"joinMode", "all", ""}),
		"AC": ssConds([3]string{"collection", "is", "C4"}, anyField),
	})
	if _, _, err := db.UpsertBatch("collections", []json.RawMessage{
		json.RawMessage(`{"key":"C3","version":1,"data":{"key":"C3","name":"Bare","parentCollection":false}}`),
		json.RawMessage(`{"key":"C4","version":1,"data":{"key":"C4","name":"Titled","parentCollection":false}}`),
	}); err != nil {
		t.Fatalf("seed collections: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		// Only non-itemData keys, empty note: no itemData row, tag, or creator.
		ssItem("BARE", "attachment", map[string]any{
			"contentType": "application/pdf", "filename": "x.pdf", "linkMode": "imported_file",
			"note": "", "collections": []string{"C3"},
		}),
		ssItem("TITLED", "attachment", map[string]any{
			"title": "Paper PDF", "contentType": "application/pdf", "linkMode": "imported_file",
			"collections": []string{"C4"},
		}),
	}); err != nil {
		t.Fatalf("seed attachments: %v", err)
	}
	for _, key := range []string{"AA", "AB"} {
		_, err := evaluateSavedSearchLocal(context.Background(), db, key)
		var unsupported *savedSearchUnsupportedError
		if !errors.As(err, &unsupported) || !strings.Contains(err.Error(), "indexing note text") {
			t.Fatalf("%s: err = %v, want a note-index refusal for the bare attachment", key, err)
		}
	}
	if got, want := evalSavedSearchKeys(t, db, "AC"), ssKeys("TITLED"); !reflect.DeepEqual(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
}

// A definition with ANY unsupported part is refused whole, with every
// offending part named; the supported conditions next to it never produce a
// partial cohort.
func TestSavedSearchLocalRefusesUnsupportedDefinitions(t *testing.T) {
	cases := []struct {
		name       string
		conditions string
		want       []string
	}{
		{"fulltextContent", ssConds([3]string{"title", "contains", "learning"}, [3]string{"fulltextContent", "contains", "kernel"}), []string{"fulltextContent"}},
		{"note", ssConds([3]string{"note", "contains", "x"}), []string{"note: condition"}},
		{"anyField", ssConds([3]string{"anyField", "contains", "x"}), []string{`anyField: a non-empty value "x"`}},
		{"anyField doesNotContain a value", ssConds([3]string{"anyField", "doesNotContain", "x"}), []string{`anyField: a non-empty value "x"`}},
		{"anyField whitespace value", ssConds([3]string{"anyField", "contains", " "}), []string{`anyField: a non-empty value " "`}},
		{"anyField empty is", ssConds([3]string{"anyField", "is", ""}), []string{`anyField: operator "is"`}},
		{"anyField empty beginsWith", ssConds([3]string{"anyField", "beginsWith", ""}), []string{`anyField: operator "beginsWith"`}},
		{"anyField empty isNot", ssConds([3]string{"anyField", "isNot", ""}), []string{`anyField: operator "isNot"`}},
		{"year", ssConds([3]string{"year", "is", "2020"}), []string{"year"}},
		{"nested group", ssConds([3]string{"groupStart", "true", ""}, [3]string{"tag", "is", "ai"}, [3]string{"groupEnd", "true", ""}), []string{"groupStart", "groupEnd"}},
		{"nested saved search", ssConds([3]string{"savedSearch", "is", "OTHER"}), []string{"savedSearch"}},
		{"unfiled flag", ssConds([3]string{"tag", "is", "ai"}, [3]string{"unfiled", "true", ""}), []string{"unfiled"}},
		{"unknown condition", ssConds([3]string{"flibbertigibbet", "is", "x"}), []string{"flibbertigibbet"}},
		{"unsupported operator", ssConds([3]string{"title", "isBefore", "x"}), []string{`title: operator "isBefore"`}},
		{"beginsWith on a number field", ssConds([3]string{"pages", "beginsWith", "1"}), []string{`pages: operator "beginsWith"`}},
		{"isInTheLast", ssConds([3]string{"dateAdded", "isInTheLast", "3 days"}), []string{`dateAdded: operator "isInTheLast"`}},
		{"LIKE wildcard", ssConds([3]string{"title", "contains", "100%"}), []string{"LIKE wildcard"}},
		{"relative date value", ssConds([3]string{"dateAdded", "isBefore", "yesterday"}), []string{`dateAdded: value "yesterday"`}},
		{"bad join mode", ssConds([3]string{"joinMode", "some", ""}, [3]string{"tag", "is", "ai"}), []string{"joinMode"}},
		{"bad flag operator", ssConds([3]string{"noChildren", "maybe", ""}, [3]string{"tag", "is", "ai"}), []string{"noChildren"}},
		{"no match conditions", ssConds([3]string{"noChildren", "true", ""}), []string{"no match conditions"}},
		{"empty conditions", `[]`, []string{"no match conditions"}},
		// Mirrored data the evaluator cannot be sure about.
		{"collection missing from the mirror", ssConds([3]string{"collection", "is", "GONE"}), []string{`collection: key "GONE"`}},
	}
	searches := make(map[string]string, len(cases))
	for i, tc := range cases {
		searches["U"+string(rune('a'+i))] = tc.conditions
	}
	db := seedSavedSearchStore(t, searches)

	for i, tc := range cases {
		key := "U" + string(rune('a'+i))
		t.Run(tc.name, func(t *testing.T) {
			got, err := evaluateSavedSearchLocal(context.Background(), db, key)
			var unsupported *savedSearchUnsupportedError
			if !errors.As(err, &unsupported) {
				t.Fatalf("err = %v (keys %v), want *savedSearchUnsupportedError", err, got.Keys)
			}
			if len(got.Keys) != 0 {
				t.Fatalf("an unsupported definition returned a partial cohort: %v", got.Keys)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not name %q", err.Error(), want)
				}
			}
		})
	}
}

func TestSavedSearchLocalRefusesUnparseableMirroredItemDate(t *testing.T) {
	db := seedSavedSearchStore(t, map[string]string{
		"SD": ssConds([3]string{"date", "isAfter", "2000"}),
	})
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		ssItem("ODD", "journalArticle", map[string]any{"title": "Odd", "date": "sometime in spring"}),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_, err := evaluateSavedSearchLocal(context.Background(), db, "SD")
	var unsupported *savedSearchUnsupportedError
	if !errors.As(err, &unsupported) || !strings.Contains(err.Error(), "ODD") || !strings.Contains(err.Error(), "sometime in spring") {
		t.Fatalf("err = %v, want an unsupported error naming ODD and its date", err)
	}
}

func TestSavedSearchLocalAbsentDefinitionIsNotMirrored(t *testing.T) {
	db := seedSavedSearchStore(t, nil)
	_, err := evaluateSavedSearchLocal(context.Background(), db, "NOPE")
	if !errors.Is(err, errSavedSearchNotMirrored) {
		t.Fatalf("err = %v, want errSavedSearchNotMirrored", err)
	}
}

// A mirror holding only the definition (a write-through cache) never ran an
// items sync, so evaluation must refuse rather than report an empty cohort.
func TestSavedSearchLocalRefusesWhenItemsNeverSynced(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "zotio.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	def := `{"key":"SS1","version":1,"data":{"key":"SS1","name":"d","conditions":` + ssConds([3]string{"title", "contains", "x"}) + `}}`
	if _, _, err := db.UpsertBatch("searches", []json.RawMessage{json.RawMessage(def)}); err != nil {
		t.Fatalf("seed search: %v", err)
	}
	got, err := evaluateSavedSearchLocal(context.Background(), db, "SS1")
	if !errors.Is(err, errSavedSearchItemsNotSynced) {
		t.Fatalf("err = %v (keys %v), want errSavedSearchItemsNotSynced", err, got.Keys)
	}

	t.Setenv("HOME", t.TempDir())
	stubSavedSearchLiveUnavailable(t)
	r, err := resolveScopeLive(context.Background(), &rootFlags{quiet: true, timeout: time.Second}, localQueryStore{Store: db}, scopeSpec{Type: "saved-search", Value: "SS1"})
	if err != nil {
		t.Fatalf("resolveScopeLive: %v", err)
	}
	if r.Precondition != preconditionLiveLocalAPI || len(r.Keys) != 0 || !strings.Contains(r.PreconditionDetail, "items sync") {
		t.Fatalf("result = %+v, want the unmet precondition naming the missing items sync", r)
	}
}

// includeParentsAndChildren is independent of includeParents: a later
// includeParents=false must not cancel the combined flag (Zotero search.js
// ORs them).
func TestSavedSearchLocalCombinedFlagSurvivesLaterIncludeParentsFalse(t *testing.T) {
	db := seedSavedSearchStore(t, map[string]string{
		"SS1": ssConds([3]string{"title", "contains", "full text"}, [3]string{"includeParentsAndChildren", "true", ""}, [3]string{"includeParents", "false", ""}),
		"SS2": ssConds([3]string{"title", "contains", "séance"}, [3]string{"includeParentsAndChildren", "true", ""}, [3]string{"includeChildren", "false", ""}),
	})
	got, err := evaluateSavedSearchLocal(context.Background(), db, "SS1")
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if want := ssKeys("A1", "B1"); !reflect.DeepEqual(got.Keys, want) {
		t.Fatalf("parent expansion keys = %v, want %v", got.Keys, want)
	}
	got, err = evaluateSavedSearchLocal(context.Background(), db, "SS2")
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if want := ssKeys("A1", "B1"); !reflect.DeepEqual(got.Keys, want) {
		t.Fatalf("child expansion keys = %v, want %v", got.Keys, want)
	}
}

// stubSavedSearchLiveUnavailable makes the live path report the desktop as
// unreachable, the state the local evaluator exists for.
func stubSavedSearchLiveUnavailable(t *testing.T) {
	t.Helper()
	old := savedSearchLiveClient
	savedSearchLiveClient = func(context.Context, *rootFlags) (*client.Client, string, error) {
		return nil, "Zotero desktop local API is not reachable", nil
	}
	t.Cleanup(func() { savedSearchLiveClient = old })
}

func TestResolveScopeLiveFallsBackToLocalEvaluationWhenDesktopUnavailable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubSavedSearchLiveUnavailable(t)
	db := seedSavedSearchStore(t, map[string]string{
		"SS1": ssConds([3]string{"title", "contains", "learning"}, [3]string{"includeChildren", "true", ""}),
		"SSX": ssConds([3]string{"title", "contains", "learning"}, [3]string{"fulltextContent", "contains", "kernel"}),
	})
	flags := &rootFlags{quiet: true, timeout: time.Second}

	t.Run("supported search resolves top-level keys with provenance", func(t *testing.T) {
		r, err := resolveScopeLive(context.Background(), flags, localQueryStore{Store: db}, scopeSpec{Type: "saved-search", Value: "SS1"})
		if err != nil {
			t.Fatalf("resolveScopeLive: %v", err)
		}
		if r.Precondition != "" || r.PreconditionDetail != "" {
			t.Fatalf("precondition = %q (%s), want cleared by local evaluation", r.Precondition, r.PreconditionDetail)
		}
		if want := []string{"A1", "A3"}; !reflect.DeepEqual(r.Keys, want) {
			t.Fatalf("keys = %v, want %v (children dropped like the live arm)", r.Keys, want)
		}
		for _, want := range []string{"SS1", "local mirror", "not reachable"} {
			if !strings.Contains(r.LocalEvaluation, want) {
				t.Fatalf("LocalEvaluation = %q, want it to mention %q", r.LocalEvaluation, want)
			}
		}
	})

	t.Run("unsupported condition keeps the precondition and names it", func(t *testing.T) {
		r, err := resolveScopeLive(context.Background(), flags, localQueryStore{Store: db}, scopeSpec{Type: "saved-search", Value: "SSX"})
		if err != nil {
			t.Fatalf("resolveScopeLive: %v", err)
		}
		if r.Precondition != preconditionLiveLocalAPI || len(r.Keys) != 0 || r.LocalEvaluation != "" {
			t.Fatalf("result = %+v, want the unmet precondition and no partial cohort", r)
		}
		for _, want := range []string{"fulltextContent", "not reachable"} {
			if !strings.Contains(r.PreconditionDetail, want) {
				t.Fatalf("detail = %q, want it to mention %q", r.PreconditionDetail, want)
			}
		}
		if code := ExitCode(scopePreconditionErr(context.Background(), nil, flags, "library health", r)); code != 9 {
			t.Fatalf("refusal exit = %d, want 9", code)
		}
	})

	t.Run("absent from the mirror keeps the precondition", func(t *testing.T) {
		r, err := resolveScopeLive(context.Background(), flags, localQueryStore{Store: db}, scopeSpec{Type: "saved-search", Value: "NOPE"})
		if err != nil {
			t.Fatalf("resolveScopeLive: %v", err)
		}
		if r.Precondition != preconditionLiveLocalAPI || len(r.Keys) != 0 || !strings.Contains(r.PreconditionDetail, "not in the mirror") {
			t.Fatalf("result = %+v, want the unmet precondition naming the missing mirror row", r)
		}
	})

	t.Run("data-source live never falls back", func(t *testing.T) {
		liveOnly := &rootFlags{quiet: true, timeout: time.Second, dataSource: "live"}
		r, err := resolveScopeLive(context.Background(), liveOnly, localQueryStore{Store: db}, scopeSpec{Type: "saved-search", Value: "SS1"})
		if err != nil {
			t.Fatalf("resolveScopeLive: %v", err)
		}
		if r.Precondition != preconditionLiveLocalAPI || len(r.Keys) != 0 || r.LocalEvaluation != "" {
			t.Fatalf("result = %+v, want the plain live precondition", r)
		}
	})
}

// Live stays authoritative: with the desktop answering, the mirror is never
// consulted, even when it holds a different answer.
func TestResolveScopeLivePrefersLiveOverLocalEvaluation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db := seedSavedSearchStore(t, map[string]string{
		"SS1": ssConds([3]string{"title", "contains", "learning"}),
	})
	stubSavedSearchLocalAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/users/0/searches/SS1/items" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`[{"key":"LIVE1","data":{}}]`))
	})
	r, err := resolveScopeLive(context.Background(), &rootFlags{quiet: true, timeout: 5 * time.Second}, localQueryStore{Store: db}, scopeSpec{Type: "saved-search", Value: "SS1"})
	if err != nil {
		t.Fatalf("resolveScopeLive: %v", err)
	}
	if want := []string{"LIVE1"}; !reflect.DeepEqual(r.Keys, want) || r.LocalEvaluation != "" {
		t.Fatalf("result = %+v, want the live cohort %v without local provenance", r, want)
	}
}

// A desktop that answers 403 (local API access off) cannot execute the
// search, so the mirror takes over.
func TestResolveScopeLiveFallsBackToLocalEvaluationOnForbidden(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db := seedSavedSearchStore(t, map[string]string{
		"SS1": ssConds([3]string{"tag", "is", "garden"}),
	})
	stubSavedSearchLocalAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/searches/SS1/items") {
			http.Error(w, "Local API is not enabled", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})
	r, err := resolveScopeLive(context.Background(), &rootFlags{quiet: true, timeout: 5 * time.Second}, localQueryStore{Store: db}, scopeSpec{Type: "saved-search", Value: "SS1"})
	if err != nil {
		t.Fatalf("resolveScopeLive: %v", err)
	}
	if want := []string{"A2"}; r.Precondition != "" || !reflect.DeepEqual(r.Keys, want) || !strings.Contains(r.LocalEvaluation, "HTTP 403") {
		t.Fatalf("result = %+v, want local cohort %v naming the 403", r, want)
	}
}

// The real definition reaches the fallback without a caller-supplied store.
func TestResolveScopeLiveLocalFallbackOpensTheDefaultMirror(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("ZOTIO_DEMO", "0")
	stubSavedSearchLiveUnavailable(t)

	dbPath, err := defaultDBPath("zotio")
	if err != nil {
		t.Fatalf("default db path: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir store dir: %v", err)
	}
	seeded, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open default store: %v", err)
	}
	if _, _, err := seeded.UpsertBatch("items", []json.RawMessage{
		ssItem("ONLY1", "book", map[string]any{"title": "Offline"}),
	}); err != nil {
		t.Fatalf("seed item: %v", err)
	}
	def := `{"key":"SD","version":1,"data":{"key":"SD","name":"d","conditions":` + ssConds([3]string{"title", "is", "offline"}) + `}}`
	if _, _, err := seeded.UpsertBatch("searches", []json.RawMessage{json.RawMessage(def)}); err != nil {
		t.Fatalf("seed search: %v", err)
	}
	if err := seeded.SaveSyncState("items", "", 1); err != nil {
		t.Fatalf("seed sync state: %v", err)
	}
	if err := seeded.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	r, err := resolveScopeLive(context.Background(), &rootFlags{quiet: true, timeout: time.Second}, localQueryStore{}, scopeSpec{Type: "saved-search", Value: "SD"})
	if err != nil {
		t.Fatalf("resolveScopeLive: %v", err)
	}
	if want := []string{"ONLY1"}; r.Precondition != "" || !reflect.DeepEqual(r.Keys, want) {
		t.Fatalf("result = %+v, want %v from the default mirror", r, want)
	}
}

// An intersection keeps the provenance of every saved-search arm that was
// evaluated locally, joined in operand order; a plain arm adds none. When any
// arm is refused, the combined result carries the precondition and no
// provenance for a cohort that never formed.
func TestResolveScopeIntersectionCarriesLocalEvaluationFromEachSavedSearchArm(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stubSavedSearchLiveUnavailable(t)
	db := seedSavedSearchStore(t, map[string]string{
		"SS1": ssConds([3]string{"title", "contains", "learning"}),
		"SS2": ssConds([3]string{"tag", "is", "to read"}),
		"SSX": ssConds([3]string{"fulltextContent", "contains", "kernel"}),
	})
	flags := &rootFlags{quiet: true, timeout: time.Second}
	resolve := func(expr string) scopeResult {
		t.Helper()
		spec, err := parseScopeSpec(expr)
		if err != nil {
			t.Fatalf("parseScopeSpec(%q): %v", expr, err)
		}
		r, err := resolveScopeLive(context.Background(), flags, localQueryStore{Store: db}, spec)
		if err != nil {
			t.Fatalf("resolveScopeLive(%q): %v", expr, err)
		}
		return r
	}

	both := resolve("saved-search:SS1 AND saved-search:SS2")
	if both.Precondition != "" || !reflect.DeepEqual(both.Keys, []string{"A1"}) {
		t.Fatalf("result = %+v, want keys [A1] with the precondition cleared", both)
	}
	first, second := strings.Index(both.LocalEvaluation, "saved search SS1"), strings.Index(both.LocalEvaluation, "saved search SS2")
	if first < 0 || second < first || !strings.Contains(both.LocalEvaluation, "; ") {
		t.Fatalf("LocalEvaluation = %q, want SS1's then SS2's provenance joined with %q", both.LocalEvaluation, "; ")
	}

	mixed := resolve("saved-search:SS2 AND tag:ai")
	if !reflect.DeepEqual(mixed.Keys, []string{"A1"}) || strings.Count(mixed.LocalEvaluation, "saved search") != 1 {
		t.Fatalf("result = %+v, want keys [A1] and exactly one saved-search provenance", mixed)
	}

	refused := resolve("saved-search:SS1 AND saved-search:SSX")
	if refused.Precondition != preconditionLiveLocalAPI || len(refused.Keys) != 0 || refused.LocalEvaluation != "" {
		t.Fatalf("result = %+v, want the unmet precondition with no keys and no provenance", refused)
	}
	if !strings.Contains(refused.PreconditionDetail, "fulltextContent") {
		t.Fatalf("detail = %q, want it to name fulltextContent", refused.PreconditionDetail)
	}
}

// `searches run` prints what Zotero's /searches/:key/items returns: the
// search's matches (S) plus attachments and notes whose parent is in S,
// annotations of those attachments, and annotations whose parent is in S.
// Trashed descendants stay out, an unmatched parent's children stay out, and
// the top-level cohort (Keys, TopLevelKeys) never changes.
func TestSavedSearchLocalItemsIncludeDescendantsOfMatches(t *testing.T) {
	db := seedSavedSearchStore(t, map[string]string{
		"SD": ssConds([3]string{"tag", "is", "grp"}),
	})
	grp := ssTags("grp")
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		// A matched parent with an attachment (with annotations) and a note.
		ssItem("P1", "journalArticle", map[string]any{"title": "Matched", "tags": grp}),
		ssItem("PA1", "attachment", map[string]any{"title": "pdf", "parentItem": "P1"}),
		ssItem("PANN1", "annotation", map[string]any{"parentItem": "PA1", "annotationType": "highlight"}),
		ssItem("PANN2", "annotation", map[string]any{"parentItem": "PA1", "annotationType": "note"}),
		ssItem("PN1", "note", map[string]any{"parentItem": "P1", "note": "<p>n</p>"}),
		// A matched top-level attachment with an annotation.
		ssItem("SA", "attachment", map[string]any{"title": "standalone", "tags": grp}),
		ssItem("SANN", "annotation", map[string]any{"parentItem": "SA", "annotationType": "highlight"}),
		// An unmatched parent with children, one of which matches itself.
		ssItem("U1", "journalArticle", map[string]any{"title": "Unmatched"}),
		ssItem("UA", "attachment", map[string]any{"title": "other pdf", "parentItem": "U1"}),
		ssItem("UANN", "annotation", map[string]any{"parentItem": "UA", "annotationType": "highlight"}),
		ssItem("UN", "note", map[string]any{"parentItem": "U1", "note": "<p>u</p>"}),
		ssItem("UM", "attachment", map[string]any{"title": "matching child", "parentItem": "U1", "tags": grp}),
		ssItem("UMANN", "annotation", map[string]any{"parentItem": "UM", "annotationType": "highlight"}),
		// A trashed child of a matched parent, and its annotation.
		ssItem("PT", "attachment", map[string]any{"title": "trashed pdf", "parentItem": "P1"}),
		ssItem("PTANN", "annotation", map[string]any{"parentItem": "PT", "annotationType": "highlight"}),
	}); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	if _, _, err := db.UpsertBatch("items-trash", []json.RawMessage{
		ssItem("PT", "attachment", map[string]any{"title": "trashed pdf", "parentItem": "P1"}),
	}); err != nil {
		t.Fatalf("seed trash: %v", err)
	}

	got, err := evaluateSavedSearchLocal(context.Background(), db, "SD")
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if want := ssKeys("P1", "SA", "UM"); !reflect.DeepEqual(got.Keys, want) {
		t.Fatalf("keys = %v, want %v", got.Keys, want)
	}
	if want := ssKeys("P1", "SA"); !reflect.DeepEqual(got.TopLevelKeys, want) {
		t.Fatalf("top-level keys = %v, want %v", got.TopLevelKeys, want)
	}
	itemKeys := make([]string, len(got.Items))
	for i, raw := range got.Items {
		var row struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatalf("decode item: %v", err)
		}
		itemKeys[i] = row.Key
	}
	// Matches P1, SA, UM; descendants PA1+PN1 (of P1), PANN1+PANN2 (annotations
	// of PA1, an attachment under P1), SANN (annotation of SA), UMANN (annotation
	// of UM). Not U1/UA/UN/UANN (U1 is not in S) and not PT/PTANN (trashed).
	want := ssKeys("P1", "SA", "UM", "PA1", "PN1", "PANN1", "PANN2", "SANN", "UMANN")
	if !reflect.DeepEqual(itemKeys, want) {
		t.Fatalf("items = %v, want %v", itemKeys, want)
	}
}

// A cohort chosen by zotio's replay of a saved search must say so in the
// machine-readable report (not only in a stderr notice a CI job, --quiet run
// or MCP caller never sees), and the human notice must reach the command's own
// stderr writer.
func TestLibraryHealthSavedSearchLocalEvaluationIsReportedInTheScopeBlock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTIO_DEMO", "0")
	stubSavedSearchLiveUnavailable(t)

	dbPath := helpersTestDefaultDBPath(t, "zotio")
	seeded, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := seeded.UpsertBatch("items", []json.RawMessage{
		ssItem("ONLY1", "book", map[string]any{"title": "Offline"}),
		ssItem("OTHER", "book", map[string]any{"title": "Elsewhere"}),
	}); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	def := `{"key":"SD","version":1,"data":{"key":"SD","name":"d","conditions":` + ssConds([3]string{"title", "is", "offline"}) + `}}`
	if _, _, err := seeded.UpsertBatch("searches", []json.RawMessage{json.RawMessage(def)}); err != nil {
		t.Fatalf("seed search: %v", err)
	}
	if err := seeded.SaveSyncState("items", "", 2); err != nil {
		t.Fatalf("seed sync state: %v", err)
	}
	if err := seeded.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	var notice bytes.Buffer
	flags := &rootFlags{asJSON: true, timeout: time.Second, errorOutput: &notice}
	out, _, err := hsRunHealthCmd(t, flags, "--for", "quick", "--scope", "saved-search:SD")
	if err != nil {
		t.Fatalf("library health --scope saved-search:SD: %v", err)
	}
	var report healthReport
	if jerr := json.Unmarshal([]byte(out), &report); jerr != nil {
		t.Fatalf("decode report %q: %v", out, jerr)
	}
	if got := report.Scope.LocalEvaluation; !strings.Contains(got, "saved search SD") || !strings.Contains(got, "local mirror") {
		t.Fatalf("scope.local_evaluation = %q, want the mirror-evaluation provenance", got)
	}
	if !strings.Contains(notice.String(), "notice: saved search SD") {
		t.Fatalf("command stderr = %q, want the notice routed through the command's error writer", notice.String())
	}

	// --quiet silences the human notice, never the structured field: the
	// --report file still carries it.
	notice.Reset()
	reportPath := filepath.Join(t.TempDir(), "report.json")
	quiet := &rootFlags{asJSON: true, quiet: true, timeout: time.Second, errorOutput: &notice}
	if _, _, err = hsRunHealthCmd(t, quiet, "--for", "quick", "--scope", "saved-search:SD", "--report", reportPath); err != nil {
		t.Fatalf("library health --quiet: %v", err)
	}
	if notice.Len() != 0 {
		t.Fatalf("--quiet still printed %q", notice.String())
	}
	written, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read --report file: %v", err)
	}
	if !strings.Contains(string(written), "local_evaluation") {
		t.Fatalf("--quiet report lacks local_evaluation: %q", written)
	}
}

// A mutation planned over a mirror-evaluated saved-search cohort carries the
// provenance in its envelope warnings, so a consumer can see Zotero did not
// draw the cohort the writes were planned from.
func TestCreatorsRenameSavedSearchLocalEvaluationIsAnEnvelopeWarning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTIO_DEMO", "0")
	stubSavedSearchLiveUnavailable(t)

	seeded, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := seeded.UpsertBatch("items", []json.RawMessage{
		ssItem("ONLY1", "book", map[string]any{"title": "Offline", "creators": []map[string]any{ssCreator("author", "Jane", "Smith")}}),
	}); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	def := `{"key":"SD","version":1,"data":{"key":"SD","name":"d","conditions":` + ssConds([3]string{"title", "is", "offline"}) + `}}`
	if _, _, err := seeded.UpsertBatch("searches", []json.RawMessage{json.RawMessage(def)}); err != nil {
		t.Fatalf("seed search: %v", err)
	}
	if err := seeded.SaveSyncState("items", "", 1); err != nil {
		t.Fatalf("seed sync state: %v", err)
	}
	if err := seeded.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	env := writePlaneTestMustRunMutationCmd(t, "creators rename", newCreatorsRenameCmd,
		&rootFlags{asJSON: true, timeout: time.Second, maxChanges: -1, allowDestructive: true, errorOutput: &bytes.Buffer{}},
		"--from", "Jane Smith", "--to", "Jane Q Smith", "--scope", "saved-search:SD")
	if len(env.Plan.Operations) != 1 {
		t.Fatalf("plan = %+v, want the one item in the cohort; env=%+v", env.Plan, env)
	}
	if len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "saved search SD") {
		t.Fatalf("warnings = %v, want the mirror-evaluation provenance", env.Warnings)
	}
}

// Zotero's recursive walk skips a trashed subcollection and what is below it.
// The Web API flags only the top-most trashed collection.
func TestSavedSearchLocalRecursiveSkipsTrashedSubcollections(t *testing.T) {
	db := seedSavedSearchStore(t, map[string]string{
		"RECUR":  ssConds([3]string{"collection", "is", "C1"}, [3]string{"recursive", "true", ""}),
		"DIRECT": ssConds([3]string{"collection", "is", "C1a"}),
	})
	if _, _, err := db.UpsertBatch("collections", []json.RawMessage{
		json.RawMessage(`{"key":"C1a","version":2,"data":{"key":"C1a","name":"One A","parentCollection":"C1","deleted":true}}`),
		json.RawMessage(`{"key":"C1b","version":2,"data":{"key":"C1b","name":"Below","parentCollection":"C1a"}}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		ssItem("BELOW", "book", map[string]any{"title": "Below", "collections": []string{"C1b"}}),
	}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(evalSavedSearchKeys(t, db, "RECUR"), ","); got != "A1" {
		t.Errorf("recursive C1 = %s, want A1 only", got)
	}
	if got := strings.Join(evalSavedSearchKeys(t, db, "DIRECT"), ","); got != "A5" {
		t.Errorf("direct C1a = %s, want A5", got)
	}
}

// A live read of a trashed item caches it among the live rows, flagged, before
// a sync has read the trash.
func TestSavedSearchLocalSkipsItemsFlaggedDeleted(t *testing.T) {
	db := seedSavedSearchStore(t, map[string]string{"FLAG": ssConds([3]string{"title", "contains", "flagged"})})
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		ssItem("F1", "book", map[string]any{"title": "Flagged one", "deleted": 1}),
		ssItem("F2", "attachment", map[string]any{"title": "Flagged child", "parentItem": "F1"}),
		ssItem("F3", "book", map[string]any{"title": "Flagged by name only"}),
	}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(evalSavedSearchKeys(t, db, "FLAG"), ","); got != "F3" {
		t.Errorf("matches = %s, want F3 only", got)
	}
}
