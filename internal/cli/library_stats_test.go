// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"zotio/internal/store"
)

func TestQueryLibraryItemsAddedGroupsCiteableItems(t *testing.T) {
	db, err := store.OpenWithContext(t.Context(), filepath.Join(t.TempDir(), "stats.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"A","data":{"key":"A","itemType":"journalArticle","dateAdded":"2026-08-24T01:00:00Z"}}`),
		json.RawMessage(`{"key":"B","data":{"key":"B","itemType":"book","dateAdded":"2026-08-01T02:00:00Z"}}`),
		json.RawMessage(`{"key":"C","data":{"key":"C","itemType":"report","dateAdded":"2026-07-31T23:00:00Z"}}`),
		json.RawMessage(`{"key":"ATT","data":{"key":"ATT","itemType":"attachment","parentItem":"A","dateAdded":"2026-08-24T01:01:00Z"}}`),
		json.RawMessage(`{"key":"NO-DATE","data":{"key":"NO-DATE","itemType":"document"}}`),
		json.RawMessage(`{"key":"CHILD","data":{"key":"CHILD","itemType":"book","parentItem":"A","dateAdded":"2026-08-24T01:02:00Z"}}`),
		json.RawMessage(`{"key":"MONTH-ZERO","data":{"key":"MONTH-ZERO","itemType":"journalArticle","dateAdded":"2026-00-01T00:00:00Z"}}`),
		json.RawMessage(`{"key":"MONTH-THIRTEEN","data":{"key":"MONTH-THIRTEEN","itemType":"journalArticle","dateAdded":"2026-13-01T00:00:00Z"}}`),
		json.RawMessage(`{"key":"INVALID-DAY","data":{"key":"INVALID-DAY","itemType":"journalArticle","dateAdded":"2026-02-30T00:00:00Z"}}`),
		json.RawMessage(`{"key":"MALFORMED","data":{"key":"MALFORMED","itemType":"journalArticle","dateAdded":"2026garbage"}}`),
	}); err != nil {
		t.Fatalf("seed statistics items: %v", err)
	}
	queryDB := localQueryStore{db}

	months, err := queryLibraryItemsAdded(t.Context(), queryDB, "month")
	if err != nil {
		t.Fatalf("query monthly intake: %v", err)
	}
	if len(months) != 2 || months[0] != (libraryAddedCount{Period: "2026-08", Count: 2}) || months[1] != (libraryAddedCount{Period: "2026-07", Count: 1}) {
		t.Fatalf("monthly intake = %+v", months)
	}

	years, err := queryLibraryItemsAdded(t.Context(), queryDB, "year")
	if err != nil {
		t.Fatalf("query yearly intake: %v", err)
	}
	if len(years) != 1 || years[0] != (libraryAddedCount{Period: "2026", Count: 3}) {
		t.Fatalf("yearly intake = %+v", years)
	}
}

func TestQueryLibraryStatsIncludesRequestedIntakeBucket(t *testing.T) {
	db, err := store.OpenWithContext(t.Context(), filepath.Join(t.TempDir(), "stats-envelope.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"A","data":{"key":"A","itemType":"journalArticle","date":"2025","dateAdded":"2026-08-24T01:00:00Z"}}`),
	}); err != nil {
		t.Fatalf("seed statistics item: %v", err)
	}

	stats, err := queryLibraryStats(t.Context(), localQueryStore{db}, 10, 20, "month")
	if err != nil {
		t.Fatalf("query library stats: %v", err)
	}
	if stats.AddedBy != "month" || len(stats.ItemsAdded) != 1 || stats.ItemsAdded[0].Period != "2026-08" {
		t.Fatalf("stats intake = added_by %q rows %+v", stats.AddedBy, stats.ItemsAdded)
	}
}

func TestLibraryStatsRejectsUnknownAddedBy(t *testing.T) {
	cmd := newLibraryStatsCmd(&rootFlags{})
	cmd.SetArgs([]string{"--added-by", "week"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "invalid --added-by") {
		t.Fatalf("Execute() error = %v", err)
	}
}

func TestLibraryStatsReadsYearsFromFreeformDates(t *testing.T) {
	db := seedStoreWithItems(t, []json.RawMessage{
		json.RawMessage(`{"key":"A","data":{"key":"A","itemType":"book","date":"19 March 1998","collections":["COL"]}}`),
		json.RawMessage(`{"key":"B","data":{"key":"B","itemType":"book","date":"March 3, 2017","collections":["COL"]}}`),
		json.RawMessage(`{"key":"C","data":{"key":"C","itemType":"book","date":"Spring 2020","collections":["COL"]}}`),
		json.RawMessage(`{"key":"D","meta":{"parsedDate":"2019-05"},"data":{"key":"D","itemType":"book","date":"5/19","collections":["COL"]}}`),
		json.RawMessage(`{"key":"E","data":{"key":"E","itemType":"book","date":"5/2019","collections":["COL"]}}`),
		json.RawMessage(`{"key":"F","data":{"key":"F","itemType":"book","date":"n.d.","collections":["COL"]}}`),
		json.RawMessage(`{"key":"G","data":{"key":"G","itemType":"book","date":"1455-1501","collections":["COL"]}}`),
		json.RawMessage(`{"key":"H","data":{"key":"H","itemType":"book","date":"20210315","collections":["COL"]}}`),
	})

	stats, err := queryLibraryStats(t.Context(), db, 10, 3, "")
	if err != nil {
		t.Fatalf("query library stats: %v", err)
	}
	want := []libraryYearCount{{Year: "2021", Count: 1}, {Year: "2020", Count: 1}, {Year: "2019", Count: 2}}
	if !slices.Equal(stats.ItemsByYear, want) {
		t.Fatalf("items_by_year = %+v, want %+v", stats.ItemsByYear, want)
	}

	total, minYear, maxYear, err := queryCollectionStatsSummary(t.Context(), db, "COL")
	if err != nil {
		t.Fatalf("query collection stats: %v", err)
	}
	if total != 8 || minYear != "1455" || maxYear != "2021" {
		t.Fatalf("collection summary = %d %q-%q, want 8 1455-2021", total, minYear, maxYear)
	}
}

func TestStatsVenuesTrimWhitespaceAndCountConferenceName(t *testing.T) {
	db := seedStoreWithItems(t, []json.RawMessage{
		json.RawMessage(`{"key":"A","data":{"key":"A","itemType":"journalArticle","publicationTitle":"Nature","collections":["COL"]}}`),
		json.RawMessage(`{"key":"B","data":{"key":"B","itemType":"journalArticle","publicationTitle":"\tNature\n","collections":["COL"]}}`),
		json.RawMessage(`{"key":"C","data":{"key":"C","itemType":"book","publicationTitle":"\t","collections":["COL"]}}`),
		json.RawMessage(`{"key":"D","data":{"key":"D","itemType":"conferencePaper","conferenceName":"NeurIPS","publisher":"Curran","collections":["COL"]}}`),
	})

	stats, err := queryLibraryStats(t.Context(), db, 10, 0, "")
	if err != nil {
		t.Fatalf("query library stats: %v", err)
	}
	want := []libraryVenueCount{{Venue: "Nature", Count: 2}, {Venue: "NeurIPS", Count: 1}}
	if !slices.Equal(stats.TopVenues, want) {
		t.Fatalf("library top_venues = %+v, want %+v", stats.TopVenues, want)
	}

	rows, err := queryCollectionTopVenues(t.Context(), db, "COL", 10)
	if err != nil {
		t.Fatalf("query collection venues: %v", err)
	}
	got := map[string]int{}
	for _, row := range rows {
		got[sqlStringValue(row["venue"])] = sqlIntValue(row["count"])
	}
	if !maps.Equal(got, map[string]int{"Nature": 2, "NeurIPS": 1}) {
		t.Fatalf("collection venues = %v", got)
	}
}

// trashInMirror records the trash the way the write-through of `items trash`
// does: a row under items-trash beside the live row.
func trashInMirror(t *testing.T, db *store.Store, keys ...string) {
	t.Helper()
	for _, key := range keys {
		raw, err := db.Get("items", key)
		if err != nil {
			t.Fatalf("read %s: %v", key, err)
		}
		if _, err := db.UpsertKeyed("items-trash", []string{key}, []json.RawMessage{raw}); err != nil {
			t.Fatalf("trash %s: %v", key, err)
		}
	}
}

func TestStatsExcludeTrashedItemsAndAttachments(t *testing.T) {
	db := seedStoreWithItems(t, []json.RawMessage{
		json.RawMessage(`{"key":"KEEP","data":{"key":"KEEP","itemType":"journalArticle","date":"2001","publicationTitle":"Kept","dateAdded":"2026-01-01T00:00:00Z","collections":["COL"]}}`),
		json.RawMessage(`{"key":"GONE","data":{"key":"GONE","itemType":"book","date":"2002","publisher":"Gone","dateAdded":"2026-01-02T00:00:00Z","collections":["COL"]}}`),
		json.RawMessage(`{"key":"FLAG","data":{"key":"FLAG","itemType":"report","date":"2003","publisher":"Flag","deleted":1,"dateAdded":"2026-01-03T00:00:00Z","collections":["COL"]}}`),
		json.RawMessage(`{"key":"PDF","data":{"key":"PDF","itemType":"attachment","parentItem":"KEEP","contentType":"application/pdf"}}`),
	})
	trashInMirror(t, db.Store, "GONE", "PDF")

	stats, err := queryLibraryStats(t.Context(), db, 10, 0, "year")
	if err != nil {
		t.Fatalf("query library stats: %v", err)
	}
	if !slices.Equal(stats.ItemsByType, []libraryTypeCount{{ItemType: "journalArticle", Count: 1}}) ||
		!slices.Equal(stats.ItemsByYear, []libraryYearCount{{Year: "2001", Count: 1}}) ||
		!slices.Equal(stats.ItemsAdded, []libraryAddedCount{{Period: "2026", Count: 1}}) ||
		!slices.Equal(stats.TopVenues, []libraryVenueCount{{Venue: "Kept", Count: 1}}) ||
		stats.PDFCoverage != (libraryPDFCoverage{TotalItems: 1}) {
		t.Fatalf("library stats count trashed rows: %+v", stats)
	}

	total, minYear, maxYear, err := queryCollectionStatsSummary(t.Context(), db, "COL")
	if err != nil {
		t.Fatalf("query collection stats: %v", err)
	}
	pdfs, err := queryCollectionPDFCount(t.Context(), db, "COL")
	if err != nil {
		t.Fatalf("query collection pdfs: %v", err)
	}
	venues, err := queryCollectionTopVenues(t.Context(), db, "COL", 0)
	if err != nil {
		t.Fatalf("query collection venues: %v", err)
	}
	if total != 1 || minYear != "2001" || maxYear != "2001" || pdfs != 0 || len(venues) != 1 {
		t.Fatalf("collection stats count trashed rows: total=%d years=%s-%s pdfs=%d venues=%v", total, minYear, maxYear, pdfs, venues)
	}
}

// seedCommandMirror writes a mirror at the default path of an isolated HOME, so
// a test can run a command against it. completed says whether the items
// resource finished a sync pass; without it only collections have one.
func seedCommandMirror(t *testing.T, completed bool, items ...string) *store.Store {
	t.Helper()
	restore := SnapshotGlobals()
	t.Cleanup(restore)
	setActiveGroupID("")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTIO_DEMO", "")
	t.Setenv("ZOTERO_HOME", "")
	t.Setenv("ZOTERO_DATA_DIR", "")
	path, err := defaultDBPath("zotio")
	if err != nil {
		t.Fatalf("defaultDBPath: %v", err)
	}
	db, err := store.OpenWithContext(t.Context(), path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, _, err := db.UpsertBatch("collections", []json.RawMessage{
		json.RawMessage(`{"key":"COL","version":1,"data":{"key":"COL","name":"Col"}}`),
	}); err != nil {
		t.Fatalf("seed collection: %v", err)
	}
	raw := make([]json.RawMessage, len(items))
	for i, item := range items {
		raw[i] = json.RawMessage(item)
	}
	if _, _, err := db.UpsertBatch("items", raw); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	resource := "collections"
	if completed {
		resource = "items"
	}
	if err := db.SaveSyncState(resource, "", len(items)); err != nil {
		t.Fatalf("save sync state: %v", err)
	}
	return db
}

func TestStatsAndGapsRefuseMirrorWithoutCompletedItemsPass(t *testing.T) {
	seedCommandMirror(t, false)
	for name, cmd := range map[string]*cobra.Command{
		"library stats":     newLibraryStatsCmd(&rootFlags{}),
		"collections stats": newCollectionsStatsCmd(&rootFlags{}),
		"collections gaps":  newCollectionsGapsCmd(&rootFlags{}),
	} {
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		args := []string{}
		if name != "library stats" {
			args = []string{"COL"}
		}
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil || ExitCode(err) != 9 {
			t.Errorf("%s = %v, want exit 9", name, err)
		}
	}
}
