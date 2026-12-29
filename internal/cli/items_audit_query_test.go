// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// and the single-scan audit summary so the json_extract -> indexed-column and
// multi-scan -> conditional-aggregation rewrites stay behavior-preserving.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"zotio/internal/store"

	"github.com/spf13/cobra"
)

func seedAuditStore(t *testing.T) localQueryStore {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// P1: journalArticle, no PDF, no DOI, no abstract, no tags.
	// P2: journalArticle WITH a PDF attachment, DOI, abstract, and a tag.
	// P3: book, no PDF, no abstract, no tags (a missing-PDF candidate type).
	items := []json.RawMessage{
		json.RawMessage(`{"key":"P1","version":1,"data":{"key":"P1","itemType":"journalArticle","title":"P1","collections":["COL1"]}}`),
		json.RawMessage(`{"key":"P2","version":1,"data":{"key":"P2","itemType":"journalArticle","title":"P2","DOI":"10/x","abstractNote":"abs","tags":[{"tag":"t"}],"collections":["COL1"]}}`),
		json.RawMessage(`{"key":"A2","version":1,"data":{"key":"A2","itemType":"attachment","parentItem":"P2","contentType":"application/pdf"}}`),
		json.RawMessage(`{"key":"P3","version":1,"data":{"key":"P3","itemType":"book","title":"P3","collections":["COL2"]}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return localQueryStore{db}
}

func TestQueryMissingPDFItems_IndexedColumns(t *testing.T) {
	db := seedAuditStore(t)

	rows, err := queryMissingPDFItems(context.Background(), db, "", 0, "")
	if err != nil {
		t.Fatalf("queryMissingPDFItems: %v", err)
	}
	got := map[string]bool{}
	for _, r := range rows {
		got[sqlStringValue(r["key"])] = true
	}
	// P1 and P3 lack a PDF child; P2 has one and must be excluded.
	if !got["P1"] || !got["P3"] {
		t.Errorf("missing-PDF keys = %v, want P1 and P3", got)
	}
	if got["P2"] {
		t.Error("P2 has a PDF attachment and must not be reported")
	}
	if len(got) != 2 {
		t.Errorf("missing-PDF count = %d, want 2 (%v)", len(got), got)
	}

	count, err := queryMissingPDFCount(context.Background(), db)
	if err != nil {
		t.Fatalf("queryMissingPDFCount: %v", err)
	}
	if count != 2 {
		t.Errorf("queryMissingPDFCount = %d, want 2", count)
	}

	// The --type filter narrows to a single item type via the indexed column.
	books, err := queryMissingPDFItems(context.Background(), db, "book", 0, "")
	if err != nil {
		t.Fatalf("queryMissingPDFItems(book): %v", err)
	}
	if len(books) != 1 || sqlStringValue(books[0]["key"]) != "P3" {
		t.Errorf("missing-PDF books = %v, want [P3]", books)
	}

	collection, err := queryMissingPDFItems(context.Background(), db, "", 0, "COL1")
	if err != nil {
		t.Fatalf("queryMissingPDFItems(collection): %v", err)
	}
	if len(collection) != 1 || sqlStringValue(collection[0]["key"]) != "P1" {
		t.Errorf("missing-PDF COL1 items = %v, want [P1]", collection)
	}

	parsed, err := parseMissingPDFKeys("ABCD2345,ABCD2345")
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed) != 1 || parsed[0] != "ABCD2345" {
		t.Fatalf("parseMissingPDFKeys = %v, want one deduplicated key", parsed)
	}
	if _, err := parseMissingPDFKeys("P3"); ExitCode(err) != 2 {
		t.Fatalf("parseMissingPDFKeys(P3) error = %v, want a usage error (exit 2)", err)
	}
	exact, err := queryMissingPDFItemsForKeys(context.Background(), db, "", 0, "", []string{"P3"})
	if err != nil {
		t.Fatalf("queryMissingPDFItemsForKeys: %v", err)
	}
	if len(exact) != 1 || sqlStringValue(exact[0]["key"]) != "P3" {
		t.Errorf("exact missing-PDF keys = %v, want [P3]", exact)
	}
}

func TestQueryItemsAuditSummary_SingleScan(t *testing.T) {
	db := seedAuditStore(t)

	summary, err := queryItemsAuditSummary(context.Background(), db)
	if err != nil {
		t.Fatalf("queryItemsAuditSummary: %v", err)
	}
	// P1, P2, P3 are top-level; A2 is P2's attachment. Scoring A2 for fields an
	// attachment cannot have is what made the counts exceed the library size.
	if summary.TopLevelItems != 3 {
		t.Errorf("TopLevelItems = %d, want 3", summary.TopLevelItems)
	}
	// P1 + P3 lack a PDF (P2 has one).
	if summary.MissingPDF != 2 {
		t.Errorf("MissingPDF = %d, want 2", summary.MissingPDF)
	}
	// P1 and P3 lack an abstract; P2 has one; A2 is not counted.
	if summary.MissingAbstract != 2 {
		t.Errorf("MissingAbstract = %d, want 2 (A2 is an attachment)", summary.MissingAbstract)
	}
	// Only P1 is a DOI-bearing type without a DOI (P2 has one; book/attachment excluded).
	if summary.MissingDOI != 1 {
		t.Errorf("MissingDOI = %d, want 1", summary.MissingDOI)
	}
	// P1 and P3 have no tags; P2 has one; A2 is not counted.
	if summary.MissingTags != 2 {
		t.Errorf("MissingTags = %d, want 2 (A2 is an attachment)", summary.MissingTags)
	}
	// No count may exceed the denominator.
	for name, count := range map[string]int{
		"missing_abstract": summary.MissingAbstract,
		"missing_doi":      summary.MissingDOI,
		"missing_tags":     summary.MissingTags,
		"missing_citation": summary.MissingCitation,
	} {
		if count > summary.TopLevelItems {
			t.Errorf("%s = %d exceeds the %d top-level items it is measured against", name, count, summary.TopLevelItems)
		}
	}
}

// The per-check listings must agree with the summary, or --missing-tags lists
// items the summary never counted.
func TestItemsAuditRowQueriesSkipChildItems(t *testing.T) {
	db := seedAuditStore(t)

	abstracts, err := queryMissingAbstractItems(context.Background(), db, 0, "")
	if err != nil {
		t.Fatalf("queryMissingAbstractItems: %v", err)
	}
	tags, err := queryMissingTagsItems(context.Background(), db, 0)
	if err != nil {
		t.Fatalf("queryMissingTagsItems: %v", err)
	}
	for name, rows := range map[string][]map[string]any{
		"missing-abstract": abstracts,
		"missing-tags":     tags,
	} {
		if len(rows) != 2 {
			t.Errorf("%s returned %d rows, want 2 top-level items: %v", name, len(rows), rows)
		}
		for _, row := range rows {
			if key := sqlStringValue(row["key"]); key == "A2" {
				t.Errorf("%s listed attachment A2", name)
			}
		}
	}
}

func seedCitationStore(t *testing.T) localQueryStore {
	t.Helper()
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	items := []json.RawMessage{
		// C1: complete journalArticle (creators+title+date+publicationTitle).
		json.RawMessage(`{"key":"C1","version":1,"data":{"key":"C1","itemType":"journalArticle","title":"Complete","creators":[{"lastName":"A","creatorType":"author"}],"date":"2020","publicationTitle":"J"}}`),
		// C2: journalArticle with only a title.
		json.RawMessage(`{"key":"C2","version":1,"data":{"key":"C2","itemType":"journalArticle","title":"OnlyTitle"}}`),
		// C3: book with creators+title+date but no publisher.
		json.RawMessage(`{"key":"C3","version":1,"data":{"key":"C3","itemType":"book","title":"Bk","creators":[{"lastName":"B","creatorType":"author"}],"date":"2019"}}`),
		// C4: attachment (not citeable; excluded).
		json.RawMessage(`{"key":"C4","version":1,"data":{"key":"C4","itemType":"attachment","parentItem":"C1","contentType":"application/pdf"}}`),
		// C5: webpage with core fields; no type-specific venue requirement.
		json.RawMessage(`{"key":"C5","version":1,"data":{"key":"C5","itemType":"webpage","title":"W","creators":[{"lastName":"C","creatorType":"author"}],"date":"2021"}}`),
		// C6: complete conferencePaper. Its venue lives in proceedingsTitle,
		// because Zotero's conferencePaper has no publicationTitle field at all;
		// testing publicationTitle here flagged every conference paper forever.
		json.RawMessage(`{"key":"C6","version":1,"data":{"key":"C6","itemType":"conferencePaper","title":"Conf","creators":[{"lastName":"D","creatorType":"author"}],"date":"2022","proceedingsTitle":"Proc"}}`),
		// C7: complete preprint. Its venue lives in repository, for the same reason.
		json.RawMessage(`{"key":"C7","version":1,"data":{"key":"C7","itemType":"preprint","title":"Pre","creators":[{"lastName":"E","creatorType":"author"}],"date":"2023","repository":"arXiv"}}`),
		// C8: conferencePaper with no proceedingsTitle: genuinely incomplete.
		json.RawMessage(`{"key":"C8","version":1,"data":{"key":"C8","itemType":"conferencePaper","title":"NoProc","creators":[{"lastName":"F","creatorType":"author"}],"date":"2024"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return localQueryStore{db}
}

func TestCitationAudit(t *testing.T) {
	db := seedCitationStore(t)

	rows, err := queryCitationIncompleteItems(context.Background(), db, 0, "")
	if err != nil {
		t.Fatalf("queryCitationIncompleteItems: %v", err)
	}
	got := map[string]string{}
	for _, r := range rows {
		got[sqlStringValue(r["key"])] = sqlStringValue(r["missing"])
	}
	for _, k := range []string{"C1", "C4", "C5", "C6", "C7"} {
		if m, bad := got[k]; bad {
			t.Errorf("%s should be citation-complete/excluded, got missing=%q", k, m)
		}
	}
	if m := got["C2"]; !strings.Contains(m, "creators") || !strings.Contains(m, "date") || !strings.Contains(m, "publicationTitle") {
		t.Errorf("C2 missing = %q, want creators+date+publicationTitle", m)
	}
	if m := got["C3"]; m != "publisher" {
		t.Errorf("C3 missing = %q, want 'publisher'", m)
	}
	if m := got["C8"]; m != "proceedingsTitle" {
		t.Errorf("C8 missing = %q, want 'proceedingsTitle'", m)
	}
	if len(got) != 3 {
		t.Errorf("citation-incomplete count = %d, want 3 (%v)", len(got), got)
	}

	summary, err := queryItemsAuditSummary(context.Background(), db)
	if err != nil {
		t.Fatalf("queryItemsAuditSummary: %v", err)
	}
	// The summary scan and the listing share one generated predicate, so this
	// count must equal the number of rows the listing returned above.
	if summary.MissingCitation != len(got) {
		t.Errorf("summary.MissingCitation = %d, want %d (the listed rows)", summary.MissingCitation, len(got))
	}
}

// The render fields are the fixer's business, never the check's. If this test
// ever fails because the check grew a volume or pages arm, read the comment on
// citationRenderFields first: on a real 1216-item library that arm flagged 20
// of 20 conference papers and 29 of 30 book sections, all of them correct.
func TestCitationCheckIgnoresRenderFieldsButTheFixerQueueDoesNot(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	items := []json.RawMessage{
		// Identity-complete, render-incomplete, DOI-bearing: invisible to the
		// check, queued for the fixer.
		json.RawMessage(`{"key":"R1","version":1,"data":{"key":"R1","itemType":"journalArticle","title":"No Volume","creators":[{"lastName":"A","creatorType":"author"}],"date":"2020","publicationTitle":"J","DOI":"10.1/r1"}}`),
		// Same, but with no DOI: nothing can verify it, so it is queued nowhere.
		json.RawMessage(`{"key":"R2","version":1,"data":{"key":"R2","itemType":"journalArticle","title":"No DOI","creators":[{"lastName":"B","creatorType":"author"}],"date":"2020","publicationTitle":"J"}}`),
		// Fully complete: in neither.
		json.RawMessage(`{"key":"R3","version":1,"data":{"key":"R3","itemType":"journalArticle","title":"Complete","creators":[{"lastName":"C","creatorType":"author"}],"date":"2020","publicationTitle":"J","DOI":"10.1/r3","volume":"1","issue":"2","pages":"3-4"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	store := localQueryStore{db}

	checked, err := queryCitationIncompleteItems(context.Background(), store, 0, "")
	if err != nil {
		t.Fatalf("queryCitationIncompleteItems: %v", err)
	}
	if len(checked) != 0 {
		t.Fatalf("check reported %+v, want nothing: every item is identity-complete", checked)
	}

	queued, err := queryCitationEnrichCandidates(context.Background(), store, 0, "")
	if err != nil {
		t.Fatalf("queryCitationEnrichCandidates: %v", err)
	}
	keys := map[string]bool{}
	for _, r := range queued {
		keys[sqlStringValue(r["key"])] = true
	}
	if len(keys) != 1 || !keys["R1"] {
		t.Fatalf("fixer queue = %v, want only R1 (DOI-bearing and render-incomplete)", keys)
	}
}

func TestQueryPDFAttachments(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	items := []json.RawMessage{
		json.RawMessage(`{"key":"AT1","version":1,"data":{"key":"AT1","itemType":"attachment","parentItem":"P1","contentType":"application/pdf","linkMode":"imported_file","filename":"a.pdf"}}`),
		json.RawMessage(`{"key":"AT2","version":1,"data":{"key":"AT2","itemType":"attachment","parentItem":"P1","contentType":"application/pdf","linkMode":"linked_url"}}`),
		json.RawMessage(`{"key":"AT3","version":1,"data":{"key":"AT3","itemType":"attachment","parentItem":"P2","contentType":"text/html","linkMode":"imported_url"}}`),
		json.RawMessage(`{"key":"AT4","version":1,"data":{"key":"AT4","itemType":"attachment","parentItem":"P2","contentType":"application/pdf","linkMode":"linked_file","filename":"b.pdf"}}`),
		json.RawMessage(`{"key":"IT1","version":1,"data":{"key":"IT1","itemType":"journalArticle","title":"T"}}`),
		// P1 carries a DOI, P2 does not: the broken-attachment fixer is only
		// offered for the resolvable half, so the parent's DOI has to travel
		// with the attachment row.
		json.RawMessage(`{"key":"P1","version":1,"data":{"key":"P1","itemType":"journalArticle","title":"Parent one","DOI":"10.1/x"}}`),
		json.RawMessage(`{"key":"P2","version":1,"data":{"key":"P2","itemType":"journalArticle","title":"Parent two"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	rows, err := queryPDFAttachments(context.Background(), localQueryStore{db}, 0)
	if err != nil {
		t.Fatalf("queryPDFAttachments: %v", err)
	}
	got := map[string]bool{}
	for _, r := range rows {
		got[sqlStringValue(r["key"])] = true
	}
	if !got["AT1"] || !got["AT4"] {
		t.Errorf("want AT1 (imported_file) and AT4 (linked_file), got %v", got)
	}
	if got["AT2"] || got["AT3"] || got["IT1"] {
		t.Errorf("excluded a linked_url/non-pdf/non-attachment incorrectly: %v", got)
	}
	if len(got) != 2 {
		t.Errorf("count = %d, want 2 (%v)", len(got), got)
	}
	byKey := map[string]map[string]any{}
	for _, r := range rows {
		byKey[sqlStringValue(r["key"])] = r
	}
	if got := sqlStringValue(byKey["AT1"]["parent_doi"]); got != "10.1/x" {
		t.Errorf("AT1 parent_doi = %q, want the parent's 10.1/x", got)
	}
	if got := sqlStringValue(byKey["AT4"]["parent_doi"]); got != "" {
		t.Errorf("AT4 parent_doi = %q, want empty: P2 has no DOI", got)
	}
}

// A file that exists but fails verification needs inspection, not an
// automatic replacement, even if a parent DOI makes a lookup possible.
func TestBrokenAttachmentUnusableFileAvoidsRepair(t *testing.T) {
	for _, reason := range []string{"not-a-file", "empty", "not-a-pdf", "unreadable"} {
		for _, md5 := range []string{"", "abc123"} {
			row := map[string]any{"key": "AT1", "parent": "P1", "parent_doi": "10.1/x", "md5": md5}
			f := brokenAttachmentFinding(row, "/tmp/paper.pdf", reason, FindingSource{Kind: "local"})
			if f.Evidence["reason"] != reason || f.Autofixable || f.RecommendedAction == nil || f.RecommendedAction.Command != "" || f.RecommendedAction.Text == "" {
				t.Errorf("reason %q, md5 %q: expected manual inspection, got %+v", reason, md5, f)
			}
		}
	}
}

// In a 4,912-item library, 175 attachments never had a file, and 4 were
// unresolvable because the mirror still held rows the desktop had deleted.
// Both once reported "missing" and the same repair command, which
// re-attaches nothing for a row whose item is gone.
//
// file_vanished had no member in that library. It keeps its own branch
// because an md5 proves a real file existed, so an open-access re-fetch
// would substitute a different PDF than the one the library refers to.
func TestBrokenAttachmentFindingPicksRemedyPerClass(t *testing.T) {
	for _, tc := range []struct {
		name        string
		row         map[string]any
		reason      string
		wantReason  string
		wantCommand string
		wantManual  bool
	}{
		{
			name:        "never downloaded, parent has a DOI",
			row:         map[string]any{"key": "AT1", "parent": "P1", "parent_doi": "10.1/x", "md5": "", "name": "a.pdf"},
			reason:      "missing",
			wantReason:  brokenAttachmentNeverDownloaded,
			wantCommand: "zotio items enrich --repair-pdf --keys-from -",
		},
		{
			name:       "never downloaded, no DOI to look up",
			row:        map[string]any{"key": "AT4", "parent": "P2", "parent_doi": nil, "md5": "", "name": "b.pdf"},
			reason:     "missing",
			wantReason: brokenAttachmentNeverDownloaded,
			wantManual: true,
		},
		{
			name:       "parent DOI is blank padding",
			row:        map[string]any{"key": "AT5", "parent": "P3", "parent_doi": "   ", "md5": "", "name": "c.pdf"},
			reason:     "missing",
			wantReason: brokenAttachmentNeverDownloaded,
			wantManual: true,
		},
		{
			// The checksum proves a real file existed. Unpaywall would
			// substitute a different copy, so the DOI must NOT win here.
			name:       "file vanished, and the parent has a DOI",
			row:        map[string]any{"key": "AT6", "parent": "P4", "parent_doi": "10.1/y", "md5": "d41d8cd98f00", "name": "d.pdf"},
			reason:     "missing",
			wantReason: brokenAttachmentFileVanished,
			wantManual: true,
		},
		{
			name:        "mirror holds an attachment the desktop does not",
			row:         map[string]any{"key": "AT7", "parent": "P5", "parent_doi": "10.1/z", "md5": "", "name": "e.pdf"},
			reason:      "unresolved",
			wantReason:  brokenAttachmentStaleMirror,
			wantCommand: "zotio sync",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := brokenAttachmentFinding(tc.row, "/tmp/gone.pdf", tc.reason, FindingSource{Kind: "local"})
			if f.Kind != "broken_attachment_file" || f.Severity != sevCritical {
				t.Fatalf("finding = %+v, want a critical broken_attachment_file", f)
			}
			if got := sqlStringValue(f.Evidence["reason"]); got != tc.wantReason {
				t.Errorf("reason = %q, want %q", got, tc.wantReason)
			}
			// The fixer reads ItemKey through --keys-from, and an attachment
			// key is never a member of an item cohort.
			if f.ItemKey != sqlStringValue(tc.row["parent"]) {
				t.Errorf("ItemKey = %q, want the parent item key", f.ItemKey)
			}
			if f.Evidence["attachment"] != sqlStringValue(tc.row["key"]) {
				t.Errorf("evidence attachment = %v, want the attachment key kept for a human re-link", f.Evidence["attachment"])
			}
			if tc.wantManual {
				if f.Autofixable || f.RecommendedAction.Command != "" || f.RecommendedAction.Text == "" {
					t.Fatalf("action = %+v (autofix %v), want manual-only prose", f.RecommendedAction, f.Autofixable)
				}
				return
			}
			if !f.Autofixable || f.RecommendedAction.Command != tc.wantCommand {
				t.Fatalf("action = %+v (autofix %v), want command %q", f.RecommendedAction, f.Autofixable, tc.wantCommand)
			}
		})
	}
}

// The md5 column is what separates the classes, so it has to reach the builder
// from SQL, not just exist in Zotero.
func TestQueryPDFAttachmentsCarriesMD5(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	items := []json.RawMessage{
		json.RawMessage(`{"key":"AHAS","version":1,"data":{"key":"AHAS","itemType":"attachment","parentItem":"P1","contentType":"application/pdf","linkMode":"imported_file","filename":"h.pdf","md5":"abc123"}}`),
		json.RawMessage(`{"key":"ANONE","version":1,"data":{"key":"ANONE","itemType":"attachment","parentItem":"P1","contentType":"application/pdf","linkMode":"imported_file","filename":"n.pdf"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	rows, err := queryPDFAttachments(context.Background(), localQueryStore{db}, 0)
	if err != nil {
		t.Fatalf("queryPDFAttachments: %v", err)
	}
	got := map[string]string{}
	for _, r := range rows {
		got[sqlStringValue(r["key"])] = sqlStringValue(r["md5"])
	}
	if got["AHAS"] != "abc123" {
		t.Errorf("AHAS md5 = %q, want abc123", got["AHAS"])
	}
	if got["ANONE"] != "" {
		t.Errorf("ANONE md5 = %q, want empty: an absent md5 must not read as a checksum", got["ANONE"])
	}
}

// --repair-pdf inverts the missing-pdf predicate: the item it repairs already
// owns a PDF child, so the queue that finds "no PDF" can never reach it. This
// is the gap that left broken_attachment_file with no fixer.
func TestRepairPDFQueueReachesItemsThatAlreadyHaveAPDF(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	items := []json.RawMessage{
		json.RawMessage(`{"key":"P1","version":1,"data":{"key":"P1","itemType":"journalArticle","title":"Has a broken pdf","DOI":"10.1/x","dateAdded":"2026-01-01T00:00:00Z"}}`),
		json.RawMessage(`{"key":"AT1","version":1,"data":{"key":"AT1","itemType":"attachment","parentItem":"P1","contentType":"application/pdf","linkMode":"imported_file","filename":"a.pdf"}}`),
		json.RawMessage(`{"key":"P9","version":1,"data":{"key":"P9","itemType":"journalArticle","title":"Not named","DOI":"10.1/y","dateAdded":"2026-01-02T00:00:00Z"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	q := localQueryStore{db}

	missing, err := queryMissingPDFItemsForKeys(context.Background(), q, "", 0, "", []string{"P1"})
	if err != nil {
		t.Fatalf("queryMissingPDFItemsForKeys: %v", err)
	}
	if len(missing) != 0 {
		t.Fatalf("missing-pdf queue = %+v, want nothing: P1 already owns a PDF child", missing)
	}

	repair, err := queryRepairPDFItemsForKeys(context.Background(), q, 0, "", []string{"P1"})
	if err != nil {
		t.Fatalf("queryRepairPDFItemsForKeys: %v", err)
	}
	if len(repair) != 1 || sqlStringValue(repair[0]["key"]) != "P1" {
		t.Fatalf("repair queue = %+v, want exactly P1", repair)
	}
	if got := sqlStringValue(repair[0]["doi"]); got != "10.1/x" {
		t.Errorf("doi = %q, want the DOI the Unpaywall lookup needs", got)
	}

	// The queue is a filter on the named keys, never a broadening: an unnamed
	// item must not be repaired, or a health run on one broken file would
	// re-attach PDFs across the library.
	if empty, err := queryRepairPDFItemsForKeys(context.Background(), q, 0, "", nil); err != nil || len(empty) != 0 {
		t.Fatalf("unkeyed repair queue = %+v (err %v), want empty", empty, err)
	}
}

// The live check reports a broken PDF under ANY parent type, and the finding
// offers the repair for any DOI-bearing parent. A repair queue narrowed to the
// missing-pdf report allowlist would accept the piped key and return nothing.
func TestRepairPDFQueueAcceptsEveryParentTypeTheCheckReports(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	items := []json.RawMessage{
		json.RawMessage(`{"key":"PMAG","version":1,"data":{"key":"PMAG","itemType":"magazineArticle","title":"Mag","DOI":"10.1/m","dateAdded":"2026-01-01T00:00:00Z"}}`),
		json.RawMessage(`{"key":"PWEB","version":1,"data":{"key":"PWEB","itemType":"webpage","title":"Web","DOI":"10.1/w","dateAdded":"2026-01-02T00:00:00Z"}}`),
		// A child key must still be refused: the repair writes to a parent.
		json.RawMessage(`{"key":"ATT9","version":1,"data":{"key":"ATT9","itemType":"attachment","parentItem":"PMAG","contentType":"application/pdf","linkMode":"imported_file"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	rows, err := queryRepairPDFItemsForKeys(context.Background(), localQueryStore{db}, 0, "", []string{"PMAG", "PWEB", "ATT9"})
	if err != nil {
		t.Fatalf("queryRepairPDFItemsForKeys: %v", err)
	}
	got := map[string]bool{}
	for _, r := range rows {
		got[sqlStringValue(r["key"])] = true
	}
	if !got["PMAG"] || !got["PWEB"] {
		t.Errorf("repair queue = %v, want both non-journal parents the check can report", got)
	}
	if got["ATT9"] {
		t.Errorf("repair queue = %v, must not accept an attachment key", got)
	}
}

// Zotero names a case's, statute's, email's and patent's title and date after
// the type, and a legal source has no author.
func TestCitationCheckReadsTypeSpecificFields(t *testing.T) {
	db := seedStoreWithItems(t, []json.RawMessage{
		json.RawMessage(`{"key":"STAT","data":{"itemType":"statute","nameOfAct":"Clean Air Act","dateEnacted":"1970"}}`),
		json.RawMessage(`{"key":"CASE","data":{"itemType":"case","caseName":"Roe v. Wade","dateDecided":"1973"}}`),
		json.RawMessage(`{"key":"BILL","data":{"itemType":"bill","title":"A Bill","date":"2001"}}`),
		json.RawMessage(`{"key":"HEAR","data":{"itemType":"hearing","title":"A Hearing","date":"2002"}}`),
		json.RawMessage(`{"key":"MAIL","data":{"itemType":"email","subject":"Re: draft","date":"2020","creators":[{"lastName":"A"}]}}`),
		json.RawMessage(`{"key":"PAT","data":{"itemType":"patent","title":"Widget","issueDate":"1999","creators":[{"lastName":"B"}]}}`),
		json.RawMessage(`{"key":"NONAME","data":{"itemType":"statute","nameOfAct":"  ","dateEnacted":"1970"}}`),
		json.RawMessage(`{"key":"NODATE","data":{"itemType":"case","caseName":"Doe v. Roe"}}`),
		json.RawMessage(`{"key":"WEB","data":{"itemType":"webpage","title":"Page","date":"2020"}}`),
		json.RawMessage(`{"key":"POD","data":{"itemType":"podcast","title":"Episode","creators":[{"lastName":"C"}]}}`),
	})
	rows, err := queryCitationIncompleteItems(context.Background(), db, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range rows {
		got[sqlStringValue(r["key"])] = sqlStringValue(r["title"]) + "|" + sqlStringValue(r["missing"])
	}
	want := map[string]string{"NONAME": "|title", "NODATE": "Doe v. Roe|date", "WEB": "Page|creators"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("citation rows = %v, want %v", got, want)
	}
	summary, err := queryItemsAuditSummary(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if summary.MissingCitation != len(want) {
		t.Errorf("summary.MissingCitation = %d, want %d", summary.MissingCitation, len(want))
	}
}

// The book's title is a chapter's venue.
func TestCitationCheckRequiresBookTitleForChapters(t *testing.T) {
	db := seedStoreWithItems(t, []json.RawMessage{
		json.RawMessage(`{"key":"BARE","data":{"itemType":"bookSection","title":"Ch","date":"2020","creators":[{"lastName":"A"}]}}`),
		json.RawMessage(`{"key":"FULL","data":{"itemType":"bookSection","title":"Ch","date":"2020","bookTitle":"Book","creators":[{"lastName":"A"}]}}`),
	})
	rows, err := queryCitationIncompleteItems(context.Background(), db, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || sqlStringValue(rows[0]["key"]) != "BARE" || sqlStringValue(rows[0]["missing"]) != "bookTitle" {
		t.Errorf("citation rows = %v, want BARE missing bookTitle", rows)
	}
}

// zotio's trash write-through keeps the live row beside the items-trash row
// until the next sync; no library judgment may count it.
func TestAuditsSkipJustTrashedItems(t *testing.T) {
	auditIsolateEnv(t, "")
	gone := []json.RawMessage{
		json.RawMessage(`{"key":"GONE","data":{"itemType":"journalArticle","collections":["COLL2222"],"tags":[{"tag":"AI"}],"creators":[{"lastName":"Ghost","creatorType":"author"}]}}`),
		json.RawMessage(`{"key":"BAREGONE","data":{"itemType":"book"}}`),
		json.RawMessage(`{"key":"PDFGONE","data":{"itemType":"attachment","parentItem":"KEPT","contentType":"application/pdf","linkMode":"imported_file","md5":"aa"}}`),
	}
	auditSeedDB(t, append([]json.RawMessage{
		json.RawMessage(`{"key":"KEPT","data":{"itemType":"journalArticle","title":"T","collections":["COLL2222"],"tags":[{"tag":"ai"}],"creators":[{"lastName":"Kept","creatorType":"author"}]}}`),
		json.RawMessage(`{"key":"PDFKEPT","data":{"itemType":"attachment","parentItem":"KEPT","contentType":"application/pdf","linkMode":"linked_file","md5":"aa"}}`),
		json.RawMessage(`{"key":"PDFKID","data":{"itemType":"attachment","parentItem":"GONE","contentType":"application/pdf","linkMode":"linked_file","md5":"aa"}}`),
		json.RawMessage(`{"key":"PDFCOPY","data":{"itemType":"attachment","parentItem":"KEPT","contentType":"application/pdf","linkMode":"imported_file","md5":"bb"}}`),
	}, gone...))
	db := auditOpenDB(t)
	if _, _, err := db.UpsertBatch("items-trash", gone); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	keys := func(rows []map[string]any, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, r := range rows {
			out = append(out, sqlStringValue(r["key"]))
		}
		slices.Sort(out)
		return out
	}
	check := func(name string, got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	check("missing abstract", keys(queryMissingAbstractItems(ctx, db, 0, "")), "KEPT")
	check("missing DOI", keys(queryMissingDOIItems(ctx, db, 0, "")), "KEPT")
	check("missing tags", keys(queryMissingTagsItems(ctx, db, 0)))
	check("missing tags by key", keys(queryMissingTagsItemsForKeys(ctx, db, 0, "", []string{"BAREGONE"})))
	check("missing citation", keys(queryCitationIncompleteItems(ctx, db, 0, "")), "KEPT")
	check("pdf attachments", keys(queryPDFAttachments(ctx, db, 0)), "PDFCOPY", "PDFKEPT")
	check("md5 attachments", keys(queryStoredAttachmentsWithMD5(ctx, db)), "PDFCOPY")
	check("nonportable", keys(queryNonportablePDFAttachments(ctx, db)), "PDFKEPT")

	for _, sel := range []scopeSelection{{}, {Keys: map[string]bool{"KEPT": true, "GONE": true}}} {
		summary, err := itemsAuditSummaryForScope(ctx, db, sel)
		if err != nil {
			t.Fatal(err)
		}
		if summary.TopLevelItems != 1 || summary.MissingPDF != 0 || summary.MissingAbstract != 1 || summary.MissingDOI != 1 || summary.MissingCitation != 1 {
			t.Errorf("summary(restricted=%v) = %+v, want only KEPT", sel.restricted(), summary)
		}
	}

	authors, err := queryItemAuthorsScoped(ctx, db, "", "", scopeSelection{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(authors) != 1 || sqlText(authors[0]["last_name"]) != "Kept" {
		t.Errorf("authors = %v, want only Kept", authors)
	}

	auditCmd := &cobra.Command{}
	auditCmd.SetContext(ctx)
	res, err := readTagAudit(auditCmd, &rootFlags{}, tagAuditPreferFrequency)
	if err != nil {
		t.Fatal(err)
	}
	if res.TotalTags != 1 || len(res.Plans) != 0 {
		t.Errorf("tag audit = %d tags, plans %+v, want only KEPT's tag", res.TotalTags, res.Plans)
	}
	ops, err := buildTagAuditFixOps(db, []tagAuditPlan{{Canonical: "ai", Aliases: []string{"AI"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 0 {
		t.Errorf("tag fix planned %d write(s) on a trashed item", len(ops))
	}

	cmd := newTagsInventoryCmd(&rootFlags{asJSON: true})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var env struct {
		Results []tagInventoryItem `json:"results"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Results) != 1 || env.Results[0].Tag != "ai" || env.Results[0].LibraryCount != 1 {
		t.Errorf("inventory = %+v, want only ai", env.Results)
	}
}
