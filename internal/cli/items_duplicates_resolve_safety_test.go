// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

func TestDuplicateResolveMergeLibraryGuardCatchesLateNote(t *testing.T) {
	items := dupMergeRecords()
	srv := dupMergeFixture(t, items)
	duplicateVersion := srv.versions[resolveSource]
	srv.beforeTrash = func() {
		// Another client adds a note after the final read, without changing D.
		srv.libraryVersion++
		items[resolveNote] = dupMergeNote(resolveSource)
		srv.versions[resolveNote] = srv.libraryVersion
		srv.beforeTrash = nil
	}
	env, err := dupMergeRun(t, srv, true)
	if err == nil || ExitCode(err) != 1 || env.Result == nil || env.Result.Summary.Conflicts != 1 ||
		len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], resolveNote) {
		t.Fatalf("late note: result=%+v, err=%v", env, err)
	}
	if !slices.Equal(srv.trashRequests, []duplicateResolveTrashRequest{{objectVersion: duplicateVersion, libraryVersion: 201}}) ||
		srv.versions[resolveSource] != duplicateVersion || duplicateResolveTruthy(items[resolveSource]["deleted"]) {
		t.Fatalf("the library guard did not stop trash: trash=%+v, duplicate=%+v", srv.trashRequests, items[resolveSource])
	}
	if _, err := dupMergeRun(t, srv, true); err != nil {
		t.Fatal(err)
	}
	if items[resolveNote]["parentItem"] != resolveKept || !duplicateResolveTruthy(items[resolveSource]["deleted"]) {
		t.Errorf("retry failed to move the late note before trashing the source: %+v", items)
	}
}

// The mirror still shows both items live. The Web API says one is trashed, or
// answers a flag nobody can read; neither may lead to a write.
func TestDuplicateResolveMergeReadsParentTrashFlags(t *testing.T) {
	for _, tc := range []struct {
		key  string
		flag any
		want string
	}{
		{resolveKept, "2", "is in the trash"},
		{resolveSource, "2", "is in the trash"},
		{resolveKept, "maybe", "unreadable deleted flag"},
		{resolveSource, map[string]any{}, "unreadable deleted flag"},
	} {
		t.Run(fmt.Sprintf("%s %v", tc.key, tc.flag), func(t *testing.T) {
			items := dupMergeRecords()
			srv := dupMergeFixture(t, items)
			items[tc.key]["deleted"] = tc.flag
			env, err := dupMergeRun(t, srv, true)
			if err == nil || len(srv.writeRequests) != 0 {
				t.Fatalf("error = %v, writes = %+v; want a refusal without writes", err, srv.writeRequests)
			}
			if raw, _ := json.Marshal(env); !strings.Contains(string(raw), tc.want) {
				t.Fatalf("envelope = %s, want %q", raw, tc.want)
			}
		})
	}
}

func TestDuplicateResolveMergeRetriesLibraryConflictWithinLimit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		changeEvery bool
		wantTries   int
	}{
		{name: "one concurrent write", wantTries: 2},
		{name: "ongoing concurrent writes", changeEvery: true, wantTries: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := dupMergeRecords()
			srv := dupMergeFixture(t, items)
			srv.beforeTrash = func() {
				srv.libraryVersion++
				if !tc.changeEvery {
					srv.beforeTrash = nil
				}
			}
			result, err := dupMergeRun(t, srv, true)
			if len(srv.trashRequests) != tc.wantTries {
				t.Fatalf("trash attempts=%+v, want %d", srv.trashRequests, tc.wantTries)
			}
			for i, req := range srv.trashRequests {
				if req.libraryVersion != 201+i {
					t.Fatalf("retry did not use new library version: %+v", srv.trashRequests)
				}
			}
			if tc.changeEvery {
				if err == nil || ExitCode(err) != 1 || result.Result == nil || result.Result.Summary.Conflicts != 1 || duplicateResolveTruthy(items[resolveSource]["deleted"]) {
					t.Errorf("bounded retries = %+v, err=%v, duplicate=%+v", result, err, items[resolveSource])
				}
			} else if err != nil || !duplicateResolveTruthy(items[resolveSource]["deleted"]) || srv.patchCounts[resolveKept] != 1 {
				t.Errorf("safe retry = %+v, err=%v, writes=%v", result, err, srv.patchOrder)
			}
		})
	}
}

func TestDuplicateResolveMergeRequiresNotePermission(t *testing.T) {
	items := dupMergeRecords()
	items[resolveNote] = dupMergeNote(resolveSource)
	srv := dupMergeFixture(t, items)
	srv.noteAccess = false
	_, err := dupMergeRun(t, srv, true)
	if err == nil || ExitCode(err) != 9 || !strings.Contains(err.Error(), "cannot read notes") || len(srv.patchOrder) != 0 || srv.keyRequests != 1 {
		t.Fatalf("missing note permission: err=%v, writes=%v, key requests=%d", err, srv.patchOrder, srv.keyRequests)
	}
}

func TestDuplicateResolveMergeRefusesMirrorOnlyChild(t *testing.T) {
	for _, trashed := range []bool{false, true} {
		name := "missing on write plane"
		if trashed {
			name = "confirmed child trash"
		}
		t.Run(name, func(t *testing.T) {
			items := dupMergeRecords()
			items[resolveNote] = dupMergeNote(resolveSource)
			srv := dupMergeFixture(t, items)
			if trashed {
				items[resolveNote]["deleted"] = 1
			} else {
				delete(items, resolveNote)
			}
			result, err := dupMergeRun(t, srv, true)
			if trashed {
				if err != nil || !duplicateResolveTruthy(items[resolveSource]["deleted"]) || srv.patchCounts[resolveNote] != 0 {
					t.Fatalf("explicitly trashed child should not block merge: result=%+v, err=%v, writes=%v", result, err, srv.patchOrder)
				}
				return
			}
			if err == nil || ExitCode(err) != 1 || result.Result == nil || result.Result.Summary.Conflicts != 1 ||
				!strings.Contains(result.Result.Items[0].Reason.(string), resolveNote) || len(srv.patchOrder) != 0 || duplicateResolveTruthy(items[resolveSource]["deleted"]) {
				t.Fatalf("mirror-only child: result=%+v, err=%v, writes=%v", result, err, srv.patchOrder)
			}
		})
	}
}

func TestDuplicateResolveMergeRechecksMatcher(t *testing.T) {
	for _, tc := range []struct{ flag, field, value, reason string }{
		{"--doi", "DOI", "10.1234/other", "doi group"},
		{"--title", "title", "Different title", "title group"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			items := dupMergeRecords()
			items[resolveNote] = dupMergeNote(resolveSource)
			srv := dupMergeFixture(t, items)
			items[resolveSource][tc.field] = tc.value
			srv.versions[resolveSource]++
			result, _, err := dupExecResolve(t, srv, &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}, "resolve", tc.flag)
			if err == nil || ExitCode(err) != 1 || result.Result == nil || result.Result.Summary.Conflicts != 1 ||
				!strings.Contains(result.Result.Items[0].Reason.(string), tc.reason) || len(srv.patchOrder) != 0 {
				t.Fatalf("stale match: result=%+v, err=%v, writes=%v", result, err, srv.patchOrder)
			}
		})
	}
}

func TestDuplicateResolveMergeSkipsUnsupportedChildEndpoints(t *testing.T) {
	items := dupMergeRecords()
	const linkedKey, keptLinkKey, docxKey = "LINKAAAA", "LINKKEPT", "DXCXAAAA"
	items[linkedKey] = map[string]any{
		"itemType": "attachment", "parentItem": resolveSource, "linkMode": "linked_url", "filename": "article.html",
		"url": "https://example.invalid/paper", "note": "<p>Embedded reading note</p>",
	}
	items[keptLinkKey] = map[string]any{
		"itemType": "attachment", "parentItem": resolveKept, "linkMode": "linked_url", "filename": "article.html", "url": "https://example.invalid/paper",
	}
	items[docxKey] = map[string]any{
		"itemType": "attachment", "parentItem": resolveSource, "linkMode": "imported_file", "filename": "draft.docx",
		"contentType": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	}
	srv := dupMergeFixture(t, items)
	result, err := dupMergeRun(t, srv, true)
	if err != nil || items[linkedKey]["parentItem"] != resolveKept || items[docxKey]["parentItem"] != resolveKept ||
		!duplicateResolveTruthy(items[resolveSource]["deleted"]) {
		t.Fatalf("linked and DOCX attachments: result=%+v, err=%v, items=%+v", result, err, items)
	}
}

func TestDuplicateResolveMergeProjectsKeptChoiceAcrossMatchers(t *testing.T) {
	items := map[string]map[string]any{
		resolveKept:   {"itemType": "journalArticle", "title": "Same article", "DOI": "10.1234/merge", "volume": "1"},
		resolveSource: {"itemType": "journalArticle", "title": "Same article", "DOI": "10.1234/merge", "pages": "1-2"},
		resolveSecond: {"itemType": "journalArticle", "title": "Same article", "DOI": "10.1234/other", "date": "2024", "extra": "source"},
		resolveNote:   dupMergeNote(resolveSecond),
	}
	srv := dupMergeFixture(t, items)
	srv.patchErrors[resolveSecond] = http.StatusBadRequest
	flags := &rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true}
	result, _, err := dupExecResolve(t, srv, flags, "resolve", "--doi", "--title")
	if err == nil || ExitCode(err) != 13 || result.Result == nil || result.Result.Summary.Applied != 1 ||
		len(result.Plan.Operations) != 2 || result.Plan.Operations[1].Key != resolveSecond ||
		items[resolveNote]["parentItem"] != resolveKept || duplicateResolveTruthy(items[resolveKept]["deleted"]) {
		t.Fatalf("title pass reversed the DOI merge: result=%+v, err=%v, items=%+v", result, err, items)
	}
	// Sync the actual partial state into the mirror before retrying both passes.
	rows := make([]json.RawMessage, 0, len(items))
	for key, data := range items {
		payload, err := json.Marshal(map[string]any{"key": key, "version": srv.versions[key], "data": data})
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, payload)
	}
	seedDuplicateResolveStoreAt(t, helpersTestDefaultDBPath(t, "zotio"), rows)
	delete(srv.patchErrors, resolveSecond)
	result, _, err = dupExecResolve(t, srv, flags, "resolve", "--doi", "--title")
	if err != nil || result.Result == nil || result.Result.Summary.Applied != 1 || len(result.Plan.Operations) != 1 ||
		result.Plan.Operations[0].Key != resolveSecond || !duplicateResolveTruthy(items[resolveSecond]["deleted"]) ||
		duplicateResolveTruthy(items[resolveKept]["deleted"]) || srv.patchCounts[resolveNote] != 1 {
		t.Fatalf("retry changed the kept item or repeated a move: result=%+v, err=%v, writes=%v", result, err, srv.patchOrder)
	}
}

func TestDuplicateResolveMergeTerminalPreviewNamesChanges(t *testing.T) {
	items := dupMergeRecords()
	dupMergeAddChildren(items)
	srv := dupMergeFixture(t, items)
	t.Setenv("ZOTERO_BASE_URL", srv.server.URL+srv.libraryPath)
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	out := &terminalCapture{tty: tty}
	cmd := newItemsDuplicatesCmd(&rootFlags{maxChanges: -1, allowDestructive: true})
	cmd.SetOut(out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"resolve"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`Keep ` + resolveKept + ` "Same article"; merge and trash ` + resolveSource,
		`Fill abstractNote: "" -> "Only abstract"`, `Add collections: ["COLLBBBB"]`, `Add tags: ["source"]`,
		`Add relations: {"dc:replaces":["` + resolveUserURI + resolveSource + `"]}`,
		`Move note ` + resolveNote + `: note`, `Move attachment ` + resolveMarked + `: annotated_attachment`,
		`Leave attachment ` + resolvePlain + ` with duplicate; matches kept attachment ` + resolveKeptPDF,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("terminal preview misses %q:\n%s", want, out.String())
		}
	}
}

func TestDuplicateResolveMergePreservesBothCopiesWithHighlights(t *testing.T) {
	for _, tc := range []struct {
		name       string
		hide       bool
		linkMode   string
		nestedType string
	}{
		{"both PDF copies have highlights", false, "imported_file", "annotation"},
		{"mirror-only highlight", true, "imported_file", "annotation"},
		{"mirror-only child note", true, "imported_file", "note"},
		{"linked-file highlight", false, "linked_file", "annotation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := dupMergeRecords()
			const md5 = "8a2616088a82793527d3d324cf591da9"
			items[resolveKeptPDF] = dupMergePDF(resolveKept, md5)
			items[resolveMarked] = dupMergePDF(resolveSource, md5)
			for _, key := range []string{resolveKeptPDF, resolveMarked} {
				items[key]["linkMode"] = tc.linkMode
				items[key]["path"] = "attachments:article.pdf"
			}
			items[resolveAnn1] = map[string]any{"itemType": "annotation", "parentItem": resolveKeptPDF, "annotationText": "kept highlight"}
			items[resolveAnn2] = map[string]any{"itemType": tc.nestedType, "parentItem": resolveMarked}
			srv := dupMergeFixture(t, items)
			srv.hideChildren[resolveAnn2] = tc.hide
			plan, err := dupMergeRun(t, srv, false)
			if err != nil || len(plan.Plan.Operations) != 1 {
				t.Fatalf("preview=%+v, err=%v", plan, err)
			}
			moved := dupMergeDecode[[]duplicateResolveChildChange](t, dupMergeChange(plan.Plan.Operations[0].Changes, "children_moved").Add)
			if len(moved) != 1 || moved[0].Key != resolveMarked || !strings.Contains(moved[0].Detail, "mirror shows notes or annotations") {
				t.Fatalf("preview omitted the attachment or its protective reason: %+v", moved)
			}
			result, err := dupMergeRun(t, srv, true)
			if err != nil || !duplicateResolveTruthy(items[resolveSource]["deleted"]) ||
				items[resolveMarked]["parentItem"] != resolveKept || items[resolveKeptPDF]["parentItem"] != resolveKept ||
				items[resolveAnn1]["parentItem"] != resolveKeptPDF || items[resolveAnn2]["parentItem"] != resolveMarked ||
				srv.patchCounts[resolveAnn1] != 0 || srv.patchCounts[resolveAnn2] != 0 {
				t.Fatalf("merge did not preserve both annotated copies: result=%+v, err=%v, items=%+v", result, err, items)
			}
		})
	}
}

func TestDuplicateResolveMergeMovesAttachmentWhenItCannotCheckNotes(t *testing.T) {
	items := dupMergeRecords()
	for key, parent := range map[string]string{resolveKeptPDF: resolveKept, resolvePlain: resolveSource} {
		items[key] = map[string]any{"itemType": "attachment", "parentItem": parent, "linkMode": "imported_file", "md5": "8a2616088a82793527d3d324cf591da9",
			"contentType": "application/vnd.openxmlformats-officedocument.wordprocessingml.document"}
	}
	srv := dupMergeFixture(t, items)
	env, err := dupMergeRun(t, srv, true)
	if err != nil || env.Result == nil || env.Result.Summary.Applied != 1 || items[resolvePlain]["parentItem"] != resolveKept {
		t.Fatalf("uncertain attachment was not moved: result=%+v, err=%v, items=%+v", env, err, items)
	}
	moved := dupMergeDecode[[]duplicateResolveChildChange](t, dupMergeChange(env.Plan.Operations[0].Changes, "children_moved").Add)
	if len(moved) != 1 || moved[0].Reason != "attachment_children_unverified" {
		t.Errorf("preview did not describe the unverified attachment: %+v", moved)
	}
}

func TestDuplicateResolveMergeChecksChildrenThatPreviewLeaves(t *testing.T) {
	for _, movedElsewhere := range []bool{false, true} {
		t.Run(fmt.Sprintf("keyed parent known=%t", movedElsewhere), func(t *testing.T) {
			items := dupMergeRecords()
			const md5 = "8a2616088a82793527d3d324cf591da9"
			items[resolveKeptPDF] = dupMergePDF(resolveKept, md5)
			items[resolvePlain] = dupMergePDF(resolveSource, md5)
			srv := dupMergeFixture(t, items)
			if movedElsewhere {
				items[resolvePlain]["parentItem"] = "ELSEKEY2"
			} else {
				delete(items, resolvePlain)
			}
			env, err := dupMergeRun(t, srv, true)
			if movedElsewhere {
				if err != nil || !duplicateResolveTruthy(items[resolveSource]["deleted"]) || srv.patchCounts[resolvePlain] != 0 {
					t.Fatalf("a child proven to be elsewhere blocked the merge: result=%+v, err=%v", env, err)
				}
				return
			}
			if err == nil || ExitCode(err) != 1 || env.Result == nil || env.Result.Summary.Conflicts != 1 ||
				!strings.Contains(fmt.Sprint(env.Result.Items[0].Reason), resolvePlain) || len(srv.patchOrder) != 0 {
				t.Fatalf("planned-to-stay child disappeared: result=%+v, err=%v, writes=%v", env, err, srv.patchOrder)
			}
		})
	}
}

func TestDuplicateResolveMergeProvesChildListCompleteness(t *testing.T) {
	for _, truncated := range []bool{false, true} {
		t.Run(fmt.Sprintf("truncated=%t", truncated), func(t *testing.T) {
			items := dupMergeRecords()
			for i := range 100 {
				key := fmt.Sprintf("BCHILD%c%c", zoteroKeyAlphabet[i/len(zoteroKeyAlphabet)], zoteroKeyAlphabet[i%len(zoteroKeyAlphabet)])
				items[key] = dupMergeNote(resolveSource)
				items[key]["deleted"] = 1
			}
			items[resolveNote] = dupMergeNote(resolveSource)
			srv := dupMergeFixture(t, items)
			if truncated {
				srv.shortPageLimit = 99
			}
			result, err := dupMergeRun(t, srv, true)
			if truncated {
				if err == nil || result.Result == nil || !strings.Contains(fmt.Sprint(result.Result.Items[0].Reason), "Total-Results") || len(srv.patchOrder) != 0 {
					t.Fatalf("short first page hid children: result=%+v, err=%v, writes=%v", result, err, srv.patchOrder)
				}
				return
			}
			if err != nil || items[resolveNote]["parentItem"] != resolveKept || !duplicateResolveTruthy(items[resolveSource]["deleted"]) ||
				!slices.Equal(srv.patchOrder, []string{resolveNote, resolveKept, resolveSource}) {
				t.Fatalf("101st child did not survive: result=%+v, err=%v, writes=%v", result, err, srv.patchOrder)
			}
		})
	}
}

func TestDuplicateResolveMergeFencesTheFirstChildAndChainsWrites(t *testing.T) {
	t.Run("kept item's DOI changes after scan", func(t *testing.T) {
		items := dupMergeRecords()
		items[resolveNote] = dupMergeNote(resolveSource)
		srv := dupMergeFixture(t, items)
		srv.beforeWrite = func(key string) {
			if key == resolveNote {
				items[resolveKept]["DOI"] = "10.1234/different"
				srv.libraryVersion++
				srv.versions[resolveKept]++
			}
		}
		result, err := dupMergeRun(t, srv, true)
		if err == nil || ExitCode(err) != 1 || result.Result == nil || result.Result.Summary.Conflicts != 1 ||
			!strings.Contains(fmt.Sprint(result.Result.Items[0].Reason), "no longer match") ||
			items[resolveNote]["parentItem"] != resolveSource || !slices.Equal(srv.patchOrder, []string{resolveNote}) {
			t.Fatalf("stale parent received a child: result=%+v, err=%v, writes=%v", result, err, srv.patchOrder)
		}
	})
	t.Run("successive requests use returned versions", func(t *testing.T) {
		items := dupMergeRecords()
		items[resolveNote], items[resolveSecondNote] = dupMergeNote(resolveSource), dupMergeNote(resolveSource)
		srv := dupMergeFixture(t, items)
		srv.versionStep = 3
		result, err := dupMergeRun(t, srv, true)
		if err != nil || len(srv.writeRequests) != 4 {
			t.Fatalf("apply=%+v, err=%v, writes=%+v", result, err, srv.writeRequests)
		}
		for index, req := range srv.writeRequests {
			if req.libraryVersion != 200+index*3 {
				t.Errorf("write %d did not chain the response version: %+v", index, srv.writeRequests)
			}
		}
	})
}

func TestDuplicateResolveMergeRecordsMovedChildrenWhenKeptUpdateFails(t *testing.T) {
	items := dupMergeRecords()
	items[resolveNote] = dupMergeNote(resolveSource)
	srv := dupMergeFixture(t, items)
	srv.httpErrors[resolveKept] = http.StatusBadRequest
	result, err := dupMergeRun(t, srv, true)
	if err == nil || ExitCode(err) != 13 || result.Result == nil || result.Result.Summary.Failed != 1 ||
		items[resolveNote]["parentItem"] != resolveKept || duplicateResolveTruthy(items[resolveSource]["deleted"]) || len(srv.trashRequests) != 0 {
		t.Fatalf("kept-item rejection lost track of the partial merge: result=%+v, err=%v, items=%+v", result, err, items)
	}
	reason := dupMergeDecode[map[string]any](t, result.Result.Items[0].Reason)
	if reason["committed"] != true || reason["failed_step"] != "update kept item" || !strings.Contains(fmt.Sprint(reason["children_moved"]), resolveNote) {
		t.Errorf("partial result lacks the confirmed move: %+v", reason)
	}
}

func TestDuplicateResolveMergeReconcilesLostResponsesWithoutRewriting(t *testing.T) {
	for _, lost := range []string{resolveNote, resolveKept, resolveSource} {
		t.Run(lost, func(t *testing.T) {
			items := dupMergeRecords()
			items[resolveNote] = dupMergeNote(resolveSource)
			if lost == resolveKept {
				delete(items[resolveKept]["relations"].(map[string]any), "dc:replaces")
			}
			srv := dupMergeFixture(t, items)
			srv.dropResponses[lost] = true
			if lost == resolveKept {
				srv.afterWrite = func(key string) {
					if key == resolveKept {
						// Zotero can return a single relation as a string.
						relations := items[key]["relations"].(map[string]any)
						relations["dc:replaces"] = relations["dc:replaces"].([]any)[0]
					}
				}
			}
			result, err := dupMergeRun(t, srv, true)
			if err != nil || result.Result == nil || result.Result.Summary.Applied != 1 ||
				items[resolveNote]["parentItem"] != resolveKept || !duplicateResolveTruthy(items[resolveSource]["deleted"]) ||
				!slices.Equal(srv.patchOrder, []string{resolveNote, resolveKept, resolveSource}) {
				t.Fatalf("lost response after %s: result=%+v, err=%v, writes=%v", lost, result, err, srv.patchOrder)
			}
		})
	}
}

func TestDuplicateResolveMergeCheckpointsBeforeEachNextWrite(t *testing.T) {
	items := dupMergeRecords()
	items[resolveNote] = dupMergeNote(resolveSource)
	srv := dupMergeFixture(t, items)
	dir := helpersTestJournalDir(t)
	old := mutationOutcomeRecorder
	mutationOutcomeRecorder = recordMutationOutcome
	t.Cleanup(func() { mutationOutcomeRecorder = old })
	srv.beforeWrite = func(key string) {
		want := map[string][]string{
			resolveKept:   {resolveNote},
			resolveSource: {resolveNote, resolveKept},
		}[key]
		if len(want) == 0 {
			return
		}
		entries, err := mutation.ListEntries(dir)
		if err != nil || len(entries) != 1 || !entries[0].Partial || entries[0].LibraryIdentity != "users/42" {
			t.Errorf("before %s, durable entries=%+v, err=%v", key, entries, err)
			return
		}
		var keys []string
		for _, op := range entries[0].Ops {
			keys = append(keys, op.Key)
		}
		if !slices.Equal(keys, want) {
			t.Errorf("before %s, journal has %v; want %v", key, keys, want)
		}
	}
	if _, err := dupMergeRun(t, srv, true); err != nil {
		t.Fatal(err)
	}
	entries, err := mutation.ListEntries(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("journal entries=%+v, err=%v", entries, err)
	}
	var steps []string
	for _, op := range entries[0].Ops {
		if reason, ok := op.Reason.(map[string]any); ok {
			if step, ok := reason["step"].(string); ok {
				steps = append(steps, step)
			}
		}
	}
	if !slices.Equal(steps, []string{"move child", "update kept item", "trash duplicate"}) {
		t.Errorf("journal did not checkpoint all confirmed writes: %+v", entries[0].Ops)
	}
}

func TestDuplicateResolveMergeStopsAtCheckpointFailure(t *testing.T) {
	items := dupMergeRecords()
	items[resolveNote] = dupMergeNote(resolveSource)
	items[resolveSecond] = maps.Clone(items[resolveSource])
	srv := dupMergeFixture(t, items)
	old := mutationOutcomeRecorder
	mutationOutcomeRecorder = func(_ string, _ string, _ string, op mutation.Op, _ mutation.ResultItem) error {
		if op.Key == resolveNote {
			return errors.New("journal write failed")
		}
		return nil
	}
	t.Cleanup(func() { mutationOutcomeRecorder = old })
	flags := &rootFlags{asJSON: true, yes: true, continueOnError: true, maxChanges: -1, allowDestructive: true}
	env, _, err := dupExecResolve(t, srv, flags, "resolve", "--doi")
	if err == nil || ExitCode(err) != 9 || !isJournalBarrier(err) || env.Result == nil || env.Result.Summary.NotAttempted != 1 ||
		items[resolveNote]["parentItem"] != resolveKept || !slices.Equal(srv.patchOrder, []string{resolveNote}) {
		t.Fatalf("checkpoint failure did not stop further writes: result=%+v, err=%v, writes=%v", env, err, srv.patchOrder)
	}
}

func TestDuplicateResolveMergeCancellationAfterCheckpointIsPartial(t *testing.T) {
	items := dupMergeRecords()
	items[resolveNote] = dupMergeNote(resolveSource)
	items[resolveSecond] = maps.Clone(items[resolveSource])
	srv := dupMergeFixture(t, items)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	old := mutationOutcomeRecorder
	mutationOutcomeRecorder = func(_ string, _ string, _ string, op mutation.Op, _ mutation.ResultItem) error {
		if op.Key == resolveNote {
			cancel()
		}
		return nil
	}
	t.Cleanup(func() { mutationOutcomeRecorder = old })
	t.Setenv("ZOTERO_BASE_URL", srv.server.URL+srv.libraryPath)
	t.Setenv("ZOTERO_API_KEY", "duplicate-resolve-test-key")
	cmd := newItemsDuplicatesCmd(&rootFlags{asJSON: true, yes: true, continueOnError: true, maxChanges: -1, allowDestructive: true})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"resolve", "--doi"})
	err := cmd.ExecuteContext(ctx)
	if err == nil || ExitCode(err) != 13 || !strings.Contains(out.String(), resolveNote) ||
		!slices.Equal(srv.patchOrder, []string{resolveNote}) || duplicateResolveTruthy(items[resolveSource]["deleted"]) {
		t.Fatalf("canceled after a confirmed move: error=%v, output=%s, writes=%v", err, &out, srv.patchOrder)
	}
}

func TestDuplicateResolveMergeRetainsInitialRateLimitError(t *testing.T) {
	t.Cleanup(client.SetRetryBackoffBaseForTest(time.Millisecond))
	items := dupMergeRecords()
	items[resolveNote] = dupMergeNote(resolveSource)
	srv := dupMergeFixture(t, items)
	srv.httpErrors[resolveNote] = http.StatusTooManyRequests
	env, err := dupMergeRun(t, srv, true)
	if err == nil || ExitCode(err) != 7 || env.Result == nil || env.Result.Summary.Failed != 1 ||
		srv.patchCounts[resolveNote] < 2 || srv.patchCounts[resolveSource]+srv.patchCounts[resolveKept] != 0 ||
		items[resolveNote]["parentItem"] != resolveSource {
		t.Fatalf("rate limit lost its exit code or wrote: result=%+v, err=%v, writes=%v", env, err, srv.patchOrder)
	}
}

func TestDuplicateResolveMergeReportsMissingDuplicateDuringFinalCheck(t *testing.T) {
	items := dupMergeRecords()
	srv := dupMergeFixture(t, items)
	srv.afterWrite = func(key string) {
		if key == resolveKept {
			delete(items, resolveSource)
			srv.libraryVersion++
		}
	}
	result, err := dupMergeRun(t, srv, true)
	if err == nil || ExitCode(err) != 13 || result.Result == nil || len(srv.trashRequests) != 0 {
		t.Fatalf("missing duplicate: result=%+v, err=%v, trash=%+v", result, err, srv.trashRequests)
	}
	message := fmt.Sprint(result.Result.Items[0].Reason)
	if !strings.Contains(message, "could not confirm the duplicate's state") || strings.Contains(message, "still live") {
		t.Errorf("missing duplicate yielded misleading evidence: %s", message)
	}
}

func TestDuplicateResolveMergeDropsLinksWithinTheGroup(t *testing.T) {
	items := dupMergeRecords()
	items[resolveSecond] = maps.Clone(items[resolveSource])
	target := resolveUserURI + resolveSecond
	outside := resolveUserURI + "RELATED3"
	items[resolveSource]["relations"] = map[string]any{"dc:relation": []string{target, outside}}
	items[resolveKept]["relations"].(map[string]any)["dc:relation"] = []string{target, resolveUserURI + "RELATED2"}
	srv := dupMergeFixture(t, items)
	preview, err := dupMergeRun(t, srv, false)
	if err != nil || len(preview.Plan.Operations) != 2 {
		t.Fatalf("preview=%+v, err=%v", preview, err)
	}
	changes := preview.Plan.Operations[0].Changes
	removed := dupMergeDecode[map[string][]string](t, dupMergeChange(changes, "relations").Remove)
	if !slices.Equal(removed["dc:relation"], []string{target}) ||
		!strings.Contains(fmt.Sprint(dupMergeChange(changes, "notes").Add), target) {
		t.Fatalf("preview did not show removed and skipped links: %+v", changes)
	}
	if _, err := dupMergeRun(t, srv, true); err != nil {
		t.Fatal(err)
	}
	relations := dupMergeDecode[map[string]json.RawMessage](t, items[resolveKept]["relations"])
	related := dupMergeDecode[[]string](t, relations["dc:relation"])
	if !slices.Equal(related, []string{resolveUserURI + "RELATED2", outside}) ||
		!duplicateResolveTruthy(items[resolveSecond]["deleted"]) {
		t.Errorf("kept relations link to a trashed member or lost unrelated links: %+v", relations)
	}
}
