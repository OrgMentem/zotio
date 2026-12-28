// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"zotio/internal/mutation"
)

func TestDuplicateMergeSkipsTrashedBooleanChild(t *testing.T) {
	var children []duplicateResolveChild
	if err := json.Unmarshal([]byte(`[
		{"key":"CHNTE222","data":{"parentItem":"MASTER22","itemType":"note","deleted":true}},
		{"key":"CHNTE223","data":{"parentItem":"MASTER22","itemType":"note","deleted":false}}
	]`), &children); err != nil {
		t.Fatal(err)
	}
	item := duplicateResolveItem{Key: resolveKept}
	err := item.readChildren(func(string, bool) ([]duplicateResolveChild, error) {
		return children, nil
	}, duplicateResolveMirrorChildren)
	if err != nil || len(item.Children) != 1 || item.Children[0].Key != resolveSecondNote || item.ReadingCount != 1 {
		t.Fatalf("merge children = %+v, error = %v", item, err)
	}
}

const (
	resolveKept       = "MASTER22"
	resolveSource     = "SURCE223"
	resolveSecond     = "SURCE224"
	resolveNote       = "CHNTE222"
	resolveSecondNote = "CHNTE223"
	resolveMarked     = "PDFMARK2"
	resolvePlain      = "PDFPLAIN"
	resolveKeptPDF    = "PDFKEPT2"
	resolveAnn1       = "ANNAAAA2"
	resolveAnn2       = "ANNAAAA3"
	resolveUserURI    = "http://zotero.org/users/42/items/"
)

func dupMergeRecords() map[string]map[string]any {
	return map[string]map[string]any{
		resolveKept: {
			"itemType": "journalArticle", "title": "Same article", "DOI": "10.1234/merge",
			"publicationTitle": "Keep this journal", "volume": "3", "issue": "2", "pages": "1-20",
			"date": "2024", "ISSN": "1234-5678", "shortTitle": "Same", "rights": "CC BY",
			"collections": []string{"COLLAAAA"}, "tags": []map[string]any{{"tag": "keep"}},
			"relations": map[string]any{
				"dc:replaces": resolveUserURI + "EARLIER2", "dc:relation": resolveUserURI + "RELATED2",
				"owl:sameAs": "https://example.invalid/original",
			},
		},
		resolveSource: {
			"itemType": "journalArticle", "title": "Same article", "DOI": "10.1234/merge",
			"publicationTitle": "Do not replace the journal", "abstractNote": "Only abstract",
			"dateAdded": "2025-01-01T00:00:00Z", "dateModified": "2025-01-01T00:00:00Z",
			"collections": []string{"COLLBBBB"}, "tags": []map[string]any{{"tag": "source", "type": 1}},
		},
	}
}

func dupMergePDF(parent, md5 string) map[string]any {
	return map[string]any{
		"itemType": "attachment", "parentItem": parent, "contentType": "application/pdf",
		"linkMode": "imported_file", "filename": "article.pdf", "md5": md5,
	}
}

func dupMergeNote(parent string) map[string]any {
	return map[string]any{"itemType": "note", "parentItem": parent, "note": "<p>Keep this note</p>"}
}

func dupMergeAddChildren(items map[string]map[string]any) {
	const checksum = "8a2616088a82793527d3d324cf591da9"
	items[resolveNote] = dupMergeNote(resolveSource)
	items[resolveKeptPDF] = dupMergePDF(resolveKept, checksum)
	items[resolveMarked] = dupMergePDF(resolveSource, checksum)
	items[resolvePlain] = dupMergePDF(resolveSource, checksum)
	items[resolveAnn1] = map[string]any{"itemType": "annotation", "parentItem": resolveMarked, "annotationText": "First highlight"}
	items[resolveAnn2] = map[string]any{"itemType": "annotation", "parentItem": resolveMarked, "annotationText": "Second highlight"}
}

func dupMergeState(t *testing.T, items map[string]map[string]any) (*duplicateResolveTestServer, []json.RawMessage) {
	t.Helper()
	keys := slices.Sorted(maps.Keys(items))
	versions := make(map[string]int, len(keys))
	rows := make([]json.RawMessage, 0, len(keys))
	for index, key := range keys {
		// The write plane has newer versions than the mirror.
		versions[key] = 100 + index
		row, err := json.Marshal(map[string]any{"key": key, "version": 1 + index, "data": items[key]})
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	return newDuplicateResolveTestServer(t, versions, items), rows
}

func dupMergeFixture(t *testing.T, items map[string]map[string]any) *duplicateResolveTestServer {
	t.Helper()
	srv, rows := dupMergeState(t, items)
	seedDuplicateResolveStore(t, rows)
	return srv
}

func dupMergeRun(t *testing.T, srv *duplicateResolveTestServer, apply bool) (mutation.Envelope, error) {
	t.Helper()
	env, _, err := dupExecResolve(t, srv, &rootFlags{
		asJSON: true, yes: apply, maxChanges: -1, allowDestructive: true,
	}, "resolve", "--doi")
	return env, err
}

func dupMergeChange(changes []mutation.Change, field string) mutation.Change {
	for _, change := range changes {
		if change.Field == field {
			return change
		}
	}
	return mutation.Change{}
}

func dupMergeDecode[T any](t *testing.T, value any) T {
	t.Helper()
	payload, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out T
	if err := json.Unmarshal(payload, &out); err != nil {
		t.Fatalf("decode evidence %s: %v", payload, err)
	}
	return out
}

func TestDuplicateResolveMergePreservesChildrenFieldsAndRelations(t *testing.T) {
	items := dupMergeRecords()
	items[resolveKept]["language"] = "en"
	dupMergeAddChildren(items)
	d := items[resolveSource]
	d["extra"] = "Citation Key:source-legacy\nKeep this extra field"
	d["citationKey"] = "source-key"
	d["creators"] = []any{map[string]any{"creatorType": "author", "name": "Source Author"}}
	d["inPublications"] = true
	d["relations"] = map[string]any{
		"dc:replaces": []string{resolveUserURI + "EARLIER2", resolveUserURI + "EARLIER3"},
		"dc:relation": []string{
			resolveUserURI + resolveKept, "https://zotero.org/users/42/items/" + resolveSource,
			"https://ZOTERO.ORG/users/42/publications/items/" + resolveKept,
			resolveUserURI + "RELATED2", "http://zotero.org/groups/91/items/" + resolveKept,
		},
		"owl:sameAs": "https://example.invalid/do-not-copy",
	}
	srv := dupMergeFixture(t, items)
	originalVersions := maps.Clone(srv.versions)
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })

	preview, err := dupMergeRun(t, srv, false)
	if err != nil || len(preview.Plan.Operations) != 1 || len(srv.patchOrder) != 0 {
		t.Fatalf("preview = %+v, err = %v, PATCH order = %v", preview, err, srv.patchOrder)
	}
	changes := preview.Plan.Operations[0].Changes
	if fill := dupMergeChange(changes, "abstractNote"); fill.Add != "Only abstract" || fill.Remove != "" {
		t.Errorf("abstract change = %+v; want empty before and the duplicate's abstract after", fill)
	}
	if change := dupMergeChange(changes, "inPublications"); change.Field != "" {
		t.Errorf("preview would publish the kept item: %+v", change)
	}
	if fill := dupMergeChange(changes, "extra"); fill.Add != "Keep this extra field" || !strings.Contains(fmt.Sprint(dupMergeChange(changes, "notes").Add), "citation key") {
		t.Errorf("preview did not separate Extra from the citation key: %+v", changes)
	}
	wantMoved := []duplicateResolveChildChange{
		{Key: resolveNote, ItemType: "note", Reason: "note", OldParent: resolveSource},
		{Key: resolveMarked, ItemType: "attachment", Reason: "annotated_attachment", OldParent: resolveSource,
			Detail: "The mirror shows notes or annotations. Keep them even if the Web API does not show them."},
	}
	if moved := dupMergeDecode[[]duplicateResolveChildChange](t, dupMergeChange(changes, "children_moved").Add); !slices.Equal(moved, wantMoved) {
		t.Errorf("children_moved = %+v, want %+v", moved, wantMoved)
	}
	wantLeft := []duplicateResolveChildChange{{Key: resolvePlain, ItemType: "attachment", Reason: "left_with_duplicate", MatchingKey: resolveKeptPDF}}
	if left := dupMergeDecode[[]duplicateResolveChildChange](t, dupMergeChange(changes, "children_left_with_duplicate").Add); !slices.Equal(left, wantLeft) {
		t.Errorf("children left = %+v, want %+v", left, wantLeft)
	}
	added := dupMergeDecode[map[string][]string](t, dupMergeChange(changes, "relations").Add)
	if !slices.Equal(added["dc:replaces"], []string{resolveUserURI + resolveSource, resolveUserURI + "EARLIER3"}) ||
		!slices.Equal(added["dc:relation"], []string{"http://zotero.org/groups/91/items/" + resolveKept}) || dupMergeChange(changes, "deleted").Add != float64(1) {
		t.Errorf("preview relations or trash did not match the write: %+v", changes)
	}

	applied, err := dupMergeRun(t, srv, true)
	if err != nil || applied.Result == nil || applied.Result.Summary.Applied != 1 {
		t.Fatalf("apply = %+v, err = %v", applied, err)
	}
	if len(applied.Warnings) != 1 || !strings.Contains(applied.Warnings[0], "1 merged duplicate(s)") ||
		!strings.Contains(applied.Warnings[0], "zotio sync") || strings.Contains(applied.Warnings[0], resolveSource) {
		t.Errorf("local mirror warning = %v, want the count and sync guidance without item keys", applied.Warnings)
	}
	wantOrder := []string{resolveNote, resolveMarked, resolveKept, resolveSource}
	if !slices.Equal(srv.patchOrder, wantOrder) {
		t.Fatalf("PATCH order = %v, want %v", srv.patchOrder, wantOrder)
	}
	for _, key := range wantOrder[:3] {
		if got := srv.objectVersions[key]; got != originalVersions[key] {
			t.Errorf("write for %s used item version %d, want %d", key, got, originalVersions[key])
		}
	}
	if want := []duplicateResolveTrashRequest{{objectVersion: originalVersions[resolveSource], libraryVersion: 203}}; !slices.Equal(srv.trashRequests, want) {
		t.Errorf("trash preconditions = %+v, want %+v", srv.trashRequests, want)
	}
	if items[resolveNote]["parentItem"] != resolveKept || items[resolveMarked]["parentItem"] != resolveKept || items[resolvePlain]["parentItem"] != resolveSource ||
		items[resolveAnn1]["parentItem"] != resolveMarked || items[resolveAnn2]["parentItem"] != resolveMarked || !duplicateResolveTruthy(d["deleted"]) {
		t.Errorf("unexpected child or trash state: %+v", items)
	}
	kept := items[resolveKept]
	if kept["abstractNote"] != "Only abstract" || kept["publicationTitle"] != "Keep this journal" || kept["citationKey"] != nil ||
		kept["extra"] != "Keep this extra field" || !reflect.DeepEqual(kept["creators"], d["creators"]) {
		t.Errorf("kept fields = %+v", kept)
	}
	if _, wrote := srv.patchBodies[resolveKept]["dateAdded"]; wrote {
		t.Errorf("kept PATCH included dateAdded: %+v", srv.patchBodies[resolveKept])
	}
	if _, wrote := kept["inPublications"]; wrote {
		t.Errorf("merge published the kept item: %+v", kept)
	}
	know := dupMergeDecode[map[string]json.RawMessage](t, kept["relations"])
	if got := dupMergeDecode[[]string](t, know["dc:replaces"]); !slices.Equal(got, []string{resolveUserURI + "EARLIER2", resolveUserURI + resolveSource, resolveUserURI + "EARLIER3"}) {
		t.Errorf("kept replacements = %v", got)
	}
	if got := dupMergeDecode[[]string](t, know["dc:relation"]); !slices.Equal(got, []string{resolveUserURI + "RELATED2", "http://zotero.org/groups/91/items/" + resolveKept}) {
		t.Errorf("kept related items = %v", got)
	}
	if got := dupMergeDecode[string](t, know["owl:sameAs"]); got != "https://example.invalid/original" {
		t.Errorf("unrelated predicate = %s", got)
	}
	entries, err := mutation.ListEntries(helpersTestJournalDir(t))
	if err != nil || len(entries) != 1 || len(entries[0].Ops) != 1 {
		t.Fatalf("journal entries = %+v, err = %v", entries, err)
	}
	op := entries[0].Ops[0]
	if op.Key != resolveSource || dupMergeDecode[map[string]any](t, op.Reason)["merge_target"] != resolveKept ||
		!slices.Equal(dupMergeDecode[[]duplicateResolveChildChange](t, dupMergeChange(op.Changes, "children_moved").Add), wantMoved) ||
		dupMergeChange(op.Changes, "abstractNote").Add != "Only abstract" || !reflect.DeepEqual(dupMergeChange(op.Changes, "relations").Add, dupMergeChange(changes, "relations").Add) {
		t.Errorf("journal lacks manual reversal evidence: %+v", op)
	}
	repeated, err := dupMergeRun(t, srv, true)
	if err != nil || repeated.Result == nil || repeated.Result.Summary.NoOp != 1 || !slices.Equal(srv.patchOrder, wantOrder) {
		t.Fatalf("second apply = %+v, err = %v, PATCH order = %v", repeated, err, srv.patchOrder)
	}
}

func TestDuplicateResolveMergeDifferentTypesStillMovesNotes(t *testing.T) {
	items := dupMergeRecords()
	items[resolveSource]["itemType"] = "report"
	items[resolveNote] = dupMergeNote(resolveSource)
	srv := dupMergeFixture(t, items)
	preview, err := dupMergeRun(t, srv, false)
	if err != nil || len(preview.Plan.Operations) != 1 {
		t.Fatalf("preview = %+v, err = %v", preview, err)
	}
	changes := preview.Plan.Operations[0].Changes
	if dupMergeChange(changes, "abstractNote").Field != "" || !strings.Contains(fmt.Sprint(dupMergeChange(changes, "notes").Add), "item types differ (journalArticle and report)") {
		t.Errorf("different item types lack preview explanation: %+v", changes)
	}
	if _, err := dupMergeRun(t, srv, true); err != nil {
		t.Fatal(err)
	}
	if items[resolveKept]["abstractNote"] != nil || items[resolveNote]["parentItem"] != resolveKept {
		t.Errorf("different item types copied a field or left the note: %+v", items)
	}
}

func TestDuplicateResolveMergeRechecksChildrenAndFieldsBeforeWriting(t *testing.T) {
	items := dupMergeRecords()
	items[resolveKeptPDF] = dupMergePDF(resolveKept, "")
	items[resolvePlain] = dupMergePDF(resolveSource, "")
	srv := dupMergeFixture(t, items)
	preview, err := dupMergeRun(t, srv, false)
	if err != nil || len(preview.Plan.Operations) != 1 {
		t.Fatalf("preview = %+v, err = %v", preview, err)
	}
	moved := dupMergeDecode[[]duplicateResolveChildChange](t, dupMergeChange(preview.Plan.Operations[0].Changes, "children_moved").Add)
	if len(moved) != 1 || moved[0].Key != resolvePlain || moved[0].Reason != "attachment_not_on_kept_item" {
		t.Fatalf("two stored PDFs with missing MD5 must not match on their filename: %+v", moved)
	}

	// The mirror is now stale: editing K preserves the new abstract, and the
	// new note under D's attachment changes the move decision on the Web API.
	items[resolveKept]["abstractNote"] = "Edited on the Web API"
	items[resolveNote] = dupMergeNote(resolvePlain)
	srv.versions[resolveKept]++
	srv.versions[resolveNote] = 121
	srv.versions[resolvePlain]++
	if _, err := dupMergeRun(t, srv, true); err != nil {
		t.Fatal(err)
	}
	if items[resolveKept]["abstractNote"] != "Edited on the Web API" ||
		items[resolvePlain]["parentItem"] != resolveKept || items[resolveNote]["parentItem"] != resolvePlain ||
		!slices.Equal(srv.patchOrder, []string{resolvePlain, resolveKept, resolveSource}) {
		t.Errorf("apply used stale mirror data: PATCH order = %v, items = %+v", srv.patchOrder, items)
	}
}

func TestDuplicateResolveMergeChildConflictAndRetry(t *testing.T) {
	items := dupMergeRecords()
	items[resolveNote] = dupMergeNote(resolveSource)
	items[resolveSecondNote] = dupMergeNote(resolveSource)
	srv := dupMergeFixture(t, items)
	srv.patchErrors[resolveSecondNote] = http.StatusPreconditionFailed

	partial, err := dupMergeRun(t, srv, true)
	if err == nil || ExitCode(err) != 1 || partial.Result == nil || partial.Result.Summary.Conflicts != 1 {
		t.Fatalf("conflicting apply = %+v, err = %v", partial, err)
	}
	if !slices.Equal(srv.patchOrder, []string{resolveNote, resolveSecondNote, resolveSecondNote, resolveSecondNote}) || duplicateResolveTruthy(items[resolveSource]["deleted"]) {
		t.Fatalf("conflict did not stop the merge: PATCH order = %v, source = %+v", srv.patchOrder, items[resolveSource])
	}
	reason := dupMergeDecode[map[string]any](t, partial.Result.Items[0].Reason)
	moved := dupMergeDecode[[]duplicateResolveChildChange](t, reason["children_moved"])
	if reason["committed"] != true || reason["failed_step"] != "move child "+resolveSecondNote ||
		len(moved) != 1 || moved[0].Key != resolveNote || moved[0].OldParent != resolveSource ||
		partial.Plan.Operations[0].Kind != duplicateResolveMergePartialKind {
		t.Errorf("missing child conflict evidence: %+v", reason)
	}
	delete(srv.patchErrors, resolveSecondNote)
	srv.versions[resolveSecondNote]++
	retried, err := dupMergeRun(t, srv, true)
	wantOrder := []string{resolveNote, resolveSecondNote, resolveSecondNote, resolveSecondNote, resolveSecondNote, resolveKept, resolveSource}
	if err != nil || retried.Result == nil || retried.Result.Summary.Applied != 1 || !slices.Equal(srv.patchOrder, wantOrder) ||
		items[resolveSecondNote]["parentItem"] != resolveKept || !duplicateResolveTruthy(items[resolveSource]["deleted"]) {
		t.Fatalf("retry = %+v, err = %v, PATCH order = %v, items = %+v", retried, err, srv.patchOrder, items)
	}
}

func TestDuplicateResolveMergeTrashFailureNamesLandedChildren(t *testing.T) {
	items := dupMergeRecords()
	items[resolveNote] = dupMergeNote(resolveSource)
	srv := dupMergeFixture(t, items)
	srv.patchErrors[resolveSource] = http.StatusBadRequest
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mutationJournalRecorder = nil })
	partial, err := dupMergeRun(t, srv, true)
	if err == nil || ExitCode(err) != 13 || partial.Result == nil || partial.Result.Summary.Failed != 1 ||
		len(partial.Warnings) != 1 || !strings.Contains(partial.Warnings[0], resolveNote) {
		t.Fatalf("trash failure = %+v, err = %v", partial, err)
	}
	entries, err := mutation.ListEntries(helpersTestJournalDir(t))
	if err != nil || len(entries) != 1 || len(entries[0].Ops) != 1 {
		t.Fatalf("journal entries = %+v, err = %v", entries, err)
	}
	op := entries[0].Ops[0]
	reason := dupMergeDecode[map[string]any](t, op.Reason)
	landed := dupMergeDecode[[]mutation.Change](t, reason["changes_applied"])
	moved := dupMergeDecode[[]duplicateResolveChildChange](t, reason["children_moved"])
	if op.Kind != duplicateResolveMergePartialKind || reason["committed"] != true || dupMergeChange(landed, "deleted").Field != "" ||
		dupMergeChange(landed, "abstractNote").Add != "Only abstract" || len(moved) != 1 || moved[0].Key != resolveNote {
		t.Errorf("trash failure journal did not distinguish confirmed writes: %+v", op)
	}
	delete(srv.patchErrors, resolveSource)
	if _, err := dupMergeRun(t, srv, true); err != nil {
		t.Fatal(err)
	}
	if want := []string{resolveNote, resolveKept, resolveSource, resolveSource}; !slices.Equal(srv.patchOrder, want) {
		t.Errorf("retry PATCH order = %v, want %v; only trash needs to run again", srv.patchOrder, want)
	}
}

func TestDuplicateResolveMergeGroupLibraryURI(t *testing.T) {
	items := dupMergeRecords()
	srv, rows := dupMergeState(t, items)
	setMutationCLIEndpoint(t, srv.server.URL+"/users/42")
	srv.libraryPath = "/groups/123"
	path, err := defaultDBPathFor("123", "zotio")
	if err != nil {
		t.Fatal(err)
	}
	seedDuplicateResolveStoreAt(t, path, rows)
	env, err := runMutationCLI(t, "", "--json", "--group", "123", "--yes", "--allow-destructive", "items", "duplicates", "resolve")
	if err != nil || env.Result == nil || env.Result.Summary.Applied != 1 {
		t.Fatalf("group apply = %+v, err = %v", env, err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	got := dupMergeDecode[map[string]json.RawMessage](t, items[resolveKept]["relations"])
	if replaces := dupMergeDecode[[]string](t, got["dc:replaces"]); !slices.Contains(replaces, "http://zotero.org/groups/123/items/"+resolveSource) {
		t.Errorf("group dc:replaces = %v", replaces)
	}
}

func TestDuplicateResolveMergeAccumulatesAcrossThreeItems(t *testing.T) {
	items := dupMergeRecords()
	items[resolveSecond] = maps.Clone(items[resolveSource])
	items[resolveSecond]["abstractNote"] = "Second abstract"
	items[resolveNote] = dupMergeNote(resolveSource)
	items[resolveSecondNote] = dupMergeNote(resolveSecond)
	items[resolveMarked] = dupMergePDF(resolveSource, "66b4dff9f7c3ef5d19246ad6e3ee1966")
	items[resolvePlain] = dupMergePDF(resolveSecond, "66b4dff9f7c3ef5d19246ad6e3ee1966")
	srv := dupMergeFixture(t, items)
	preview, err := dupMergeRun(t, srv, false)
	if err != nil || len(preview.Plan.Operations) != 2 {
		t.Fatalf("preview = %+v, err = %v", preview, err)
	}
	second := preview.Plan.Operations[1].Changes
	left := dupMergeDecode[[]duplicateResolveChildChange](t, dupMergeChange(second, "children_left_with_duplicate").Add)
	if dupMergeChange(second, "abstractNote").Field != "" || len(left) != 1 || left[0].MatchingKey != resolveMarked {
		t.Errorf("preview did not project the first merge onto the second: %+v", second)
	}
	applied, err := dupMergeRun(t, srv, true)
	if err != nil || applied.Result == nil || applied.Result.Summary.Applied != 2 {
		t.Fatalf("apply = %+v, err = %v", applied, err)
	}
	if items[resolveNote]["parentItem"] != resolveKept || items[resolveSecondNote]["parentItem"] != resolveKept ||
		items[resolveMarked]["parentItem"] != resolveKept || items[resolvePlain]["parentItem"] != resolveSecond || items[resolveKept]["abstractNote"] != "Only abstract" {
		t.Errorf("three-way merge lost data or overwrote the first abstract: %+v", items)
	}
	relations := dupMergeDecode[map[string]json.RawMessage](t, items[resolveKept]["relations"])
	if got := dupMergeDecode[[]string](t, relations["dc:replaces"]); !slices.Equal(got, []string{resolveUserURI + "EARLIER2", resolveUserURI + resolveSource, resolveUserURI + resolveSecond}) {
		t.Errorf("three-way dc:replaces = %v", got)
	}
}

func TestDuplicateResolveMergePrefersAnnotatedCandidateOnTie(t *testing.T) {
	items := dupMergeRecords()
	items[resolveSource] = maps.Clone(items[resolveKept])
	items[resolveKeptPDF] = dupMergePDF(resolveKept, "")
	items[resolveMarked] = dupMergePDF(resolveSource, "")
	items[resolveAnn1] = map[string]any{"itemType": "annotation", "parentItem": resolveMarked}
	srv := dupMergeFixture(t, items)
	preview, err := dupMergeRun(t, srv, false)
	if err != nil || len(preview.Plan.Operations) != 1 || preview.Plan.Operations[0].Key != resolveKept {
		t.Fatalf("preview = %+v, err = %v; want the later key with annotations to win the tie", preview, err)
	}
}

func TestDuplicateResolveMergeRefusesUnresolvedIdentity(t *testing.T) {
	srv := dupMergeFixture(t, dupMergeRecords())
	srv.libraryPath = "/users/0"
	for _, apply := range []bool{false, true} {
		_, err := dupMergeRun(t, srv, apply)
		if err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "library ID") || len(srv.patchOrder) != 0 {
			t.Errorf("apply=%t: error = %v, PATCH order = %v; want a library ID precondition", apply, err, srv.patchOrder)
		}
	}
}

// A merge drops the kept item's links to merge members and skips the
// duplicate's, but only inside this library: the same key in another library
// is another item, and its URI stays byte-identical in both directions.
func TestDuplicateResolveRelationsKeepSameKeyLinksIntoOtherLibraries(t *testing.T) {
	const foreignDup = "http://zotero.org/groups/91/items/" + resolveSource
	const foreignKept = "https://zotero.org/users/43/items/" + resolveKept
	kept := duplicateResolveItem{Key: resolveKept, Data: map[string]any{"relations": map[string]any{
		"dc:relation": []any{resolveUserURI + resolveSource, foreignDup},
	}}}
	dup := duplicateResolveItem{Key: resolveSource, Data: map[string]any{"relations": map[string]any{
		"dc:relation": []any{resolveUserURI + resolveKept, foreignKept},
		"dc:replaces": foreignDup,
	}}}
	next, added, removed, omitted := duplicateResolveRelations(kept, dup, resolveUserURI, map[string]struct{}{resolveKept: {}, resolveSource: {}})
	if !slices.Equal(removed["dc:relation"], []string{resolveUserURI + resolveSource}) {
		t.Fatalf("removed = %v, want only the link to %s in this library", removed, resolveSource)
	}
	if !slices.Equal(omitted, []string{resolveUserURI + resolveKept}) {
		t.Fatalf("omitted = %v, want only the duplicate's link to %s in this library", omitted, resolveKept)
	}
	if got := next["dc:relation"]; !reflect.DeepEqual(got, []string{foreignDup, foreignKept}) {
		t.Fatalf("dc:relation = %#v, want the foreign same-key URIs verbatim", got)
	}
	if !slices.Equal(added["dc:relation"], []string{foreignKept}) {
		t.Fatalf("added dc:relation = %v, want the duplicate's foreign link", added["dc:relation"])
	}
	if got := next["dc:replaces"]; !reflect.DeepEqual(got, []string{resolveUserURI + resolveSource, foreignDup}) {
		t.Fatalf("dc:replaces = %#v, want this merge plus the foreign same-key URI verbatim", got)
	}
}
