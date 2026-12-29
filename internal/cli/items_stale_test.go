// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"zotio/internal/store"
)

func TestItemsStaleFiltersAndLimit(t *testing.T) {
	today := time.Now().UTC()
	date := func(days int) string {
		return today.AddDate(0, 0, -days).Format("2006-01-02") + "T12:00:00Z"
	}
	item := func(key, typ string, days int) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"key":%q,"version":1,"data":{"key":%q,"itemType":%q,"title":%q,"dateAdded":%q}}`, key, key, typ, key, date(days)))
	}
	child := func(key, typ, parent, contentType string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"key":%q,"version":1,"data":{"key":%q,"itemType":%q,"parentItem":%q,"contentType":%q,"dateAdded":%q}}`, key, key, typ, parent, contentType, date(50)))
	}
	db := seedStoreWithItems(t, []json.RawMessage{
		item("OLD", "book", 40), item("NONPDF", "book", 39),
		item("PDF", "book", 38), item("ANNOT", "book", 37),
		item("BOTH", "book", 36), item("INSIDE", "book", 31),
		item("BOUNDARY", "book", 30), item("YOUNG", "book", 29),
		child("NOTE", "note", "OLD", ""),
		child("OTHER", "attachment", "NONPDF", "text/plain"),
		child("PDFCHILD", "attachment", "PDF", "application/pdf"),
		// Zotero annotations hang off an attachment, never the top-level item.
		child("ANNOTEPUB", "attachment", "ANNOT", "application/epub+zip"),
		child("ANNOTCHILD", "annotation", "ANNOTEPUB", ""),
		child("BOTH_PDF", "attachment", "BOTH", "application/pdf"),
		child("BOTH_ANNOT", "annotation", "BOTH_PDF", ""),
	})
	for _, tc := range []struct {
		name          string
		noPDF, noAnno bool
		limit         int
		want          []string
	}{
		{"default excludes both", false, false, 0, []string{"OLD", "NONPDF", "INSIDE", "BOUNDARY"}},
		{"only PDF excluded", true, false, 0, []string{"OLD", "NONPDF", "ANNOT", "INSIDE", "BOUNDARY"}},
		{"only annotation excluded", false, true, 0, []string{"OLD", "NONPDF", "PDF", "INSIDE", "BOUNDARY"}},
		{"both excluded", true, true, 0, []string{"OLD", "NONPDF", "INSIDE", "BOUNDARY"}},
		{"limit after age ordering", true, true, 2, []string{"OLD", "NONPDF"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := queryStaleItems(t.Context(), db, 30, tc.noPDF, tc.noAnno, tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			keys := make([]string, 0, len(rows))
			for _, row := range rows {
				keys = append(keys, sqlStringValue(row["key"]))
			}
			if !reflect.DeepEqual(keys, tc.want) {
				t.Errorf("stale keys = %v, want %v", keys, tc.want)
			}
		})
	}
}

func TestItemsStaleCommandEnvelopeAndInvalidDays(t *testing.T) {
	cmd := newItemsStaleCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SetArgs([]string{"--older-than-days", "-1"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err == nil || ExitCode(err) != 2 {
		t.Fatalf("negative --older-than-days error = %v, want a usage error (exit 2)", err)
	}

	seedLocalQueryPlannerDB(t)
	db, err := store.OpenWithContext(t.Context(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"STALE_COMMAND","version":1,"data":{"key":"STALE_COMMAND","itemType":"book","dateAdded":"2020-01-01"}}`),
	}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	cmd = newItemsStaleCmd(&rootFlags{asJSON: true, maxChanges: -1})
	cmd.SetArgs([]string{"--older-than-days", "30"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Results []struct {
			Key string `json:"key"`
		} `json:"results"`
	}
	if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
		t.Fatalf("decode command output %q: %v", out.String(), err)
	}
	if len(envelope.Results) != 1 || envelope.Results[0].Key != "STALE_COMMAND" {
		t.Errorf("stale command results = %v, want [STALE_COMMAND]", envelope.Results)
	}
}

// Without statistics SQLite prefers the item-type index for a child lookup and
// reads every attachment once per item, which is quadratic.
func TestStaleItemsQueryLooksChildrenUpByParent(t *testing.T) {
	db := seedStoreWithItems(t, nil)
	query, args := staleItemsQuery(30, true, true, 0)
	rows, err := db.QueryRaw("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for _, row := range rows {
		fmt.Fprintln(&plan, sqlStringValue(row["detail"]))
	}
	for _, alias := range []string{"a", "att"} {
		if !strings.Contains(plan.String(), "SEARCH "+alias+" USING INDEX idx_resources_parent_key") {
			t.Errorf("child %s is not looked up by parent_key:\n%s", alias, plan.String())
		}
	}
	if strings.Contains(plan.String(), "idx_resources_item_type") {
		t.Errorf("plan scans by item type:\n%s", plan.String())
	}
}
