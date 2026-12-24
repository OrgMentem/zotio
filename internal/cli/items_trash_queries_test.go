// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"zotio/internal/store"
)

// A just-trashed item keeps its live `items` row beside an `items-trash` row
// until the next sync. No ingest queue or lookup may treat it as live.
func TestIngestQueriesLeaveOutTrashedItems(t *testing.T) {
	item := func(key, data string) json.RawMessage {
		return json.RawMessage(`{"key":"` + key + `","version":1,"data":{"key":"` + key + `",` + data + `}}`)
	}
	// Both parents lack a DOI and an abstract and are PubMed-resolvable;
	// KEPT0001's only PDF is in the trash.
	bare := `"itemType":"journalArticle","title":"Shared Lookup Title","PMID":"1","extra":"Citation Key: shared2020\nzotio: DOI added via CrossRef on 2026-01-02"`
	cited := `"itemType":"journalArticle","title":"Cited Work","DOI":"10.1/cited","extra":"Citation Key: gone2020"`
	trashed := []json.RawMessage{
		item("GONE0001", bare),
		item("GONE0002", cited),
		item("PDF00001", `"itemType":"attachment","parentItem":"KEPT0001","contentType":"application/pdf"`),
	}
	db := seedEnrichWorkQueueStore(t, append([]json.RawMessage{item("KEPT0001", bare)}, trashed...))
	writable, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = writable.Close() })
	// Written directly: a store upsert would reconcile the pair away.
	for _, raw := range trashed {
		if _, err := writable.DB().Exec(`INSERT INTO resources (id, resource_type, data) VALUES (json_extract(?1, '$.key'), 'items-trash', ?1)`, string(raw)); err != nil {
			t.Fatalf("seed trash: %v", err)
		}
	}

	ctx := context.Background()
	keys := []string{"KEPT0001", "GONE0001", "GONE0002"}
	check := func(name string, rows []map[string]any, err error, want ...string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got := []string{}
		for _, row := range rows {
			key := sqlStringValue(row["key"])
			if key == "" {
				key = sqlStringValue(row["id"])
			}
			got = append(got, key)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}

	rows, err := queryMissingPDFItems(ctx, db, "", 0, "")
	check("missing pdf", rows, err, "KEPT0001")
	if count, err := queryMissingPDFCount(ctx, db); err != nil || count != 1 {
		t.Errorf("missing pdf count = %d (err %v), want 1", count, err)
	}
	rows, err = queryRepairPDFItemsForKeys(ctx, db, 0, "", keys)
	check("repair pdf", rows, err, "KEPT0001")
	for _, category := range []string{"missing_doi", "missing_abstract", "missing_mesh"} {
		rows, err = enrichWorkQueueForKeys(ctx, db, category, 0, "", map[string]bool{"KEPT0001": true, "GONE0001": true})
		check(category, rows, err, "KEPT0001")
	}
	rows, err = queryEnrichValidationItems(ctx, db, 0, "")
	check("validation", rows, err)
	rows, err = queryEnrichProvenanceItems(ctx, db, 0, "", nil)
	check("provenance", rows, err, "KEPT0001")
	if items, err := queryImportDiscoverItems(db, scopeResult{All: true}); err != nil || len(items) != 0 {
		t.Errorf("discover sources = %v (err %v), want none", items, err)
	}
	if titles, err := queryLibraryTitleSet(db); err != nil || titles[normalizeExactTitle("Cited Work")] {
		t.Errorf("library titles = %v (err %v), want the trashed title absent", titles, err)
	}
	rows, err = queryFindItemsExact(ctx, db, findItemsQuery{Title: "Cited Work"})
	check("find exact", rows, err)
	near, _, err := queryNearTitleMatches(ctx, db.Store, "Cited Works")
	if err != nil || len(near) != 0 {
		t.Errorf("near titles = %v (err %v), want none", near, err)
	}
	cites, _, err := queryNearCiteKeyMatches(ctx, db, "shared2021")
	if err != nil || len(cites) != 1 || cites[0].ItemKey != "KEPT0001" {
		t.Errorf("near citekeys = %+v (err %v), want KEPT0001 alone", cites, err)
	}
	citekeys, err := loadCitekeyItems(db)
	if err != nil {
		t.Fatalf("citekeys: %v", err)
	}
	if conflicts := buildCitekeyConflictRowsFromItems(citekeys, false, true); len(conflicts) != 0 {
		t.Errorf("citekey conflicts = %+v, want none with a trashed duplicate", conflicts)
	}
	results, _ := buildBibcheckKeyResults([]string{"shared2020", "gone2020"}, map[string]int{"shared2020": 1, "gone2020": 1}, bibcheckItemsByCiteKey(citekeys))
	if len(results) != 2 || results[0].Status != "ok" || results[1].Status != "unknown" {
		t.Errorf("bibcheck = %+v, want the kept item ok and the trashed one unknown", results)
	}
}
