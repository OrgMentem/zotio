// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"zotio/internal/mutation"
)

const snapshotTestLibrary = "users/61"

func snapshotTestBooks(n int) []map[string]any {
	items := make([]map[string]any, n)
	for i := range items {
		items[i] = snapshotTestData(snapshotTestKey(i+1), "book", fmt.Sprintf("Book %d", i+1))
	}
	return items
}

func TestImportSnapshotReconcilesLibraryInDependencyOrder(t *testing.T) {
	fake := newSnapshotTestServer(t)
	collections := []map[string]any{
		{"key": "CLLN3333", "version": 4, "name": "Child", "parentCollection": "CLLN2222"},
		{"key": "CLLN2222", "version": 4, "name": "Parent", "parentCollection": "CLLN9999"},
		{"key": "CLLN9999", "version": 4, "name": "Root", "parentCollection": false},
	}
	searches := []map[string]any{{"key": "SEAR2222", "version": 4, "name": "My books", "conditions": []any{map[string]any{"condition": "collection", "operator": "is", "value": "CLLN3333"}}}}
	items := snapshotTestBooks(120)
	items[0]["collections"] = []string{"CLLN3333"}
	items[119]["deleted"] = 1
	for i := range 5 {
		note := snapshotTestData(snapshotTestKey(i+121), "note", "Note")
		note["parentItem"], note["note"] = items[i]["key"], "<p>Note</p>"
		items = append(items, note)
	}
	modes := []string{"imported_file", "imported_url", "linked_file", "linked_url"}
	for i := range 60 {
		att := snapshotTestData(snapshotTestKey(i+126), "attachment", "PDF")
		att["parentItem"], att["linkMode"] = items[i]["key"], modes[i%len(modes)]
		att["md5"], att["mtime"], att["filename"] = strings.Repeat("a", 32), 1744444444444, "paper.pdf"
		items = append(items, att)
	}
	for i := range 70 {
		ann := snapshotTestData(snapshotTestKey(i+186), "annotation", "")
		ann["parentItem"], ann["annotationType"] = items[125+i%60]["key"], "highlight"
		ann["annotationText"] = "Text"
		items = append(items, ann)
	}
	path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, items, collections, searches)
	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
	if err != nil || out.Result == nil || out.Result.Summary.Applied != 259 || out.Snapshot.Mode != "restore" || out.Snapshot.Target != snapshotTestLibrary {
		t.Fatalf("apply: %v; envelope summary=%+v snapshot=%+v", err, out.Plan.Summary, out.Snapshot)
	}
	if out.Snapshot.Resources["items"].Create != 255 || out.Snapshot.Resources["collections"].Create != 3 || out.Snapshot.Resources["searches"].Create != 1 {
		t.Fatalf("resource counts: %+v", out.Snapshot.Resources)
	}
	for kind, count := range map[string]int{"book": 120, "note": 5, "attachment": 60, "annotation": 70} {
		if out.Snapshot.ItemTypes[kind].Create != count {
			t.Errorf("%s count: %+v", kind, out.Snapshot.ItemTypes[kind])
		}
	}
	warnings := strings.Join(out.Snapshot.Warnings, "\n")
	if !strings.Contains(warnings, "60 attachment(s)") || !strings.Contains(warnings, "zotio sync") {
		t.Errorf("attachment and mirror warnings: %s", warnings)
	}
	posts := fake.posts()
	if got := []any{posts[0].body[0]["key"], posts[1].body[0]["key"], posts[2].body[0]["key"]}; !reflect.DeepEqual(got, []any{"CLLN9999", "CLLN2222", "CLLN3333"}) || posts[len(posts)-1].resource != "searches" {
		t.Errorf("unexpected collection or search order: %v", got)
	}
	seen := make(map[string]int)
	for i, post := range posts {
		if len(post.body) > 50 || post.library != snapshotTestLibrary {
			t.Fatalf("invalid request scope or size: %+v", post)
		}
		for _, obj := range post.body {
			key := obj["key"].(string)
			if !validSnapshotKey(key) || obj["version"] != float64(0) {
				t.Fatalf("unguarded create: %v", obj)
			}
			for _, field := range []string{"parentCollection", "parentItem"} {
				if parent := stringFromMap(obj, field); parent != "" && (seen[parent] == 0 || seen[parent] >= i+1) {
					t.Fatalf("%s sent before parent %s", key, parent)
				}
			}
			if post.resource == "items" && (obj["dateAdded"] != snapshotTestDate || obj["dateModified"] != snapshotTestDate) {
				t.Errorf("%s lost source dates: %v", key, obj)
			}
			if key == items[119]["key"] && obj["deleted"] != float64(1) {
				t.Errorf("trashed archive item was sent as active: %v", obj)
			}
			if obj["itemType"] == "attachment" && (obj["md5"] != nil || obj["mtime"] != nil || obj["filename"] != "paper.pdf") {
				t.Errorf("attachment sent with file bookkeeping or lost metadata: %v", obj)
			}
			seen[key] = i + 1
		}
	}
	for _, item := range items {
		if seen[item["key"].(string)] == 0 {
			t.Fatalf("archive key %v missing", item["key"])
		}
	}
	// Put the archived keys after the first page of these two listings.
	for i := 1; i <= 20; i++ {
		record := map[string]any{"key": "A" + snapshotTestKey(i)[1:], "version": 4, "name": "Target only"}
		fake.seed(snapshotTestLibrary, "collections", record)
		fake.seed(snapshotTestLibrary, "searches", record)
	}
	fake.clearLog()
	out, err = runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
	if err != nil || out.Plan.Summary.Planned != 0 || out.Snapshot.Resources["items"].Unchanged != 255 || len(fake.posts()) != 0 {
		t.Fatalf("repeat: %v; plan=%+v snapshot=%+v posts=%d", err, out.Plan.Summary, out.Snapshot, len(fake.posts()))
	}
}

func TestImportSnapshotPlansGuardedFieldUpdates(t *testing.T) {
	fake := newSnapshotTestServer(t)
	items := snapshotTestBooks(3)
	path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, items, nil, nil)
	first, second := maps.Clone(items[0]), maps.Clone(items[1])
	first["title"], first["version"] = "Edited title", 91
	second["deleted"], second["version"] = 1, 92
	targetOnly := snapshotTestData("TARGET99", "book", "Target only")
	fake.seed(snapshotTestLibrary, "items", first, second, targetOnly)
	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
	if ExitCode(err) != 1 || out.Error == nil || out.Error.Code != "destructive_opt_in_required" || len(fake.posts()) != 0 {
		t.Fatalf("ungated plan: err=%v plan=%+v posts=%v", err, out.Plan, fake.posts())
	}
	out, err = runSnapshotTestCLI(t, "import", "snapshot", path, "--yes", "--dry-run", "--allow-destructive")
	if err != nil || out.Result != nil || out.Plan.Summary.Planned != 3 || out.Plan.Summary.Destructive != 2 || len(fake.posts()) != 0 {
		t.Fatalf("preview: %v %+v", err, out.Plan.Summary)
	}
	for _, op := range out.Plan.Operations {
		if len(op.Changes) != 1 {
			t.Fatalf("not a minimal plan: %+v", op)
		}
		change := op.Changes[0]
		switch op.Key {
		case first["key"]:
			if op.ExpectedVersion != 91 || change.Field != "title" || change.Remove != first["title"] || change.Add != items[0]["title"] {
				t.Errorf("title update: %+v", op)
			}
		case second["key"]:
			if op.ExpectedVersion != 92 || change.Field != "deleted" || change.Remove != float64(1) || change.Add != float64(0) {
				t.Errorf("trash state: %+v", op)
			}
		case items[2]["key"]:
			if op.ExpectedVersion != 0 || op.Destructive || strings.Contains(fmt.Sprint(change.Add), "dateAdded") {
				t.Errorf("create exposed the source record: %+v", op)
			}
		default:
			t.Errorf("unexpected op: %+v", op)
		}
	}
	out, err = runSnapshotTestCLI(t, "import", "snapshot", path, "--yes", "--allow-destructive")
	if err != nil || out.Result.Summary.Applied != 3 {
		t.Fatalf("guarded apply: %+v %v", out.Result, err)
	}
	for _, patch := range fake.posts()[0].body {
		if patch["version"] != float64(0) && len(patch) != 3 {
			t.Errorf("update sent unrelated fields: %v", patch)
		}
	}
	if got := fake.records(snapshotTestLibrary, "items")["TARGET99"]; !reflect.DeepEqual(got, targetOnly) {
		t.Errorf("target-only record changed: %v", got)
	}
}

func TestImportSnapshotProjectsGroupCopy(t *testing.T) {
	fake := newSnapshotTestServer(t)
	book := snapshotTestData("BUNK2222", "book", "Copy me")
	book["collections"], book["inPublications"] = []string{"ABSENT22"}, true
	book["relations"] = map[string]any{
		"dc:relation": []string{"http://zotero.org/users/61/items/BUNK2222", "https://zotero.org/users/61/items/MISSING2", "https://zotero.org/users/62/items/BUNK2222", "http://zotero.org/users/61/items/BUNK2222%20", "http://zotero.org/users/061/items/BUNK2222", "http://zotero.org/users/61/items/BUNK2222/", "https://zotero.org/users/61/collections/BUNK2222", "http://zotero.org/users/61/items/ATTACH22", "http://zotero.org/users/61/items/ATTACH33"},
		"dc:replaces": []string{"https://zotero.org/users/61/items/MISSING2", "http://zotero.org/users/61/items/BUNK2222"},
		"owl:sameAs":  "http://zotero.org/users/61/items/BUNK2222",
		"ex:relation": "http://zotero.org/users/61/items/ATTACH22",
	}
	att := snapshotTestData("ATTACH22", "attachment", "Linked file")
	att["linkMode"], att["path"], att["parentItem"] = "linked_file", "/never/read.pdf", book["key"]
	orphan := snapshotTestData("ATTACH33", "attachment", "Missing parent")
	orphan["linkMode"], orphan["parentItem"] = "linked_url", "MISS3333"
	ann := snapshotTestData("ANN22222", "annotation", "")
	ann["parentItem"] = att["key"]
	path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, []map[string]any{ann, att, orphan, book}, nil, nil)
	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--group", "12", "--yes")
	if err != nil || out.Snapshot.Mode != "copy" || out.Snapshot.Source != snapshotTestLibrary || out.Snapshot.Target != "groups/12" {
		t.Fatalf("copy: %+v %v", out.Snapshot, err)
	}
	if len(out.Snapshot.Skips) != 3 || out.Snapshot.Skips[0].Key != att["key"] ||
		out.Snapshot.Skips[0].Reason != "linked_file_target_unsupported" || out.Snapshot.Skips[1].Reason != "dependency_failed" ||
		out.Snapshot.Skips[2].Reason != "parent_excluded" {
		t.Fatalf("copy skips: %+v", out.Snapshot.Skips)
	}
	posts := fake.posts()
	if len(posts) != 1 || len(posts[0].body) != 1 || posts[0].library != "groups/12" {
		t.Fatalf("wrong scope or writes: %+v", posts)
	}
	wire := posts[0].body[0]
	want := map[string]any{
		"dc:relation": []any{"http://zotero.org/groups/12/items/BUNK2222", "https://zotero.org/users/62/items/BUNK2222", "http://zotero.org/users/61/items/BUNK2222%20", "http://zotero.org/users/061/items/BUNK2222", "http://zotero.org/users/61/items/BUNK2222/", "https://zotero.org/users/61/collections/BUNK2222"},
		"dc:replaces": []any{"https://zotero.org/users/61/items/MISSING2", "http://zotero.org/users/61/items/BUNK2222"},
		"owl:sameAs":  "http://zotero.org/users/61/items/BUNK2222",
		"ex:relation": "http://zotero.org/users/61/items/ATTACH22",
	}
	if !reflect.DeepEqual(wire["relations"], want) || !reflect.DeepEqual(wire["collections"], []any{}) || wire["inPublications"] != nil {
		t.Fatalf("wrong copy projection: %v", wire)
	}
	warnings := strings.Join(out.Snapshot.Warnings, "\n")
	if !strings.Contains(warnings, "BUNK2222: dropped collection ABSENT22") || !strings.Contains(warnings, "BUNK2222: dropped dc:relation relation to MISSING2") {
		t.Fatalf("missing keyed warnings: %s", warnings)
	}
	if !strings.Contains(warnings, "BUNK2222: dropped dc:relation relation to ATTACH22; the item is excluded (linked_file_target_unsupported)") {
		t.Fatalf("missing excluded-relation warning: %s", warnings)
	}
	if !strings.Contains(warnings, "BUNK2222: dropped dc:relation relation to ATTACH33; the item is excluded (dependency_failed)") {
		t.Fatalf("missing warning for a relation to an item with a missing parent: %s", warnings)
	}
	for _, predicate := range []string{"dc:replaces", "owl:sameAs", "ex:relation"} {
		if strings.Contains(warnings, "dropped "+predicate) {
			t.Errorf("copy warned about a preserved predicate %s: %s", predicate, warnings)
		}
	}
	fake.clearLog()
	out, err = runSnapshotTestCLI(t, "import", "snapshot", path, "--group", "12", "--attachments", "skip")
	if err != nil || out.Plan.Summary.Planned != 0 || len(out.Snapshot.Skips) != 3 ||
		out.Snapshot.Skips[0].Reason != "attachment_policy" || out.Snapshot.Skips[2].Reason != "parent_excluded" || len(fake.posts()) != 0 {
		t.Fatalf("skip policy: %+v %v", out.Snapshot, err)
	}
	if !strings.Contains(strings.Join(out.Snapshot.Warnings, "\n"), "BUNK2222: dropped dc:relation relation to ATTACH22; the item is excluded (attachment_policy)") {
		t.Fatalf("copy with --attachments skip kept an excluded relation: %+v", out.Snapshot)
	}
}

func TestImportSnapshotDoesNotSendDependentsOfRejectedObjects(t *testing.T) {
	fake := newSnapshotTestServer(t)
	items := snapshotTestBooks(2)
	parent, sibling := items[0]["key"].(string), items[1]["key"].(string)
	for i, key := range []string{parent, sibling} {
		child := snapshotTestData(snapshotTestKey(i+10), "note", "Child")
		child["parentItem"] = key
		items = append(items, child)
	}
	collection := map[string]any{"key": "CLLN2222", "version": 4, "name": "Rejected"}
	items[1]["collections"] = []string{"CLLN2222"}
	path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, items, []map[string]any{collection}, nil)
	fake.setFailure(0, false, map[string]int{parent: http.StatusBadRequest, "CLLN2222": http.StatusBadRequest})
	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
	if ExitCode(err) != 13 || out.Result.Summary.Applied != 2 || out.Result.Summary.Failed != 2 || out.Result.Summary.Skipped != 1 {
		t.Fatalf("apply result: %+v %v", out.Result, err)
	}
	skippedKey := items[2]["key"].(string)
	if len(out.Snapshot.Skips) != 1 || out.Snapshot.Skips[0].Key != skippedKey || out.Snapshot.Skips[0].Reason != "dependency_failed" || out.Snapshot.Skips[0].ParentKey != parent || out.Snapshot.Skips[0].ParentStatus != "failed" {
		t.Fatalf("dependency skip: %+v", out.Snapshot.Skips)
	}
	var wireSibling map[string]any
	for _, post := range fake.posts() {
		for _, obj := range post.body {
			switch obj["key"] {
			case skippedKey:
				t.Fatalf("posted the rejected parent's child: %v", obj)
			case sibling:
				wireSibling = obj
			}
		}
	}
	if !reflect.DeepEqual(wireSibling["collections"], []any{}) || !strings.Contains(strings.Join(out.Snapshot.Warnings, "\n"), sibling+": dropped collection CLLN2222") {
		t.Fatalf("missing collection fallback: wire=%v, warnings=%v", wireSibling, out.Snapshot.Warnings)
	}
}

func TestImportSnapshotAmbiguousBatchRereadsOnlyWhatLanded(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed=%v", committed), func(t *testing.T) {
			fake := newSnapshotTestServer(t)
			path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, snapshotTestBooks(120), nil, nil)
			fake.setFailure(2, committed, nil)
			out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
			posts := fake.posts()
			if ExitCode(err) != 1 || out.Result.Summary.Applied != 70 || out.Result.Summary.Conflicts != 50 || len(posts) != 3 {
				t.Fatalf("wrong ambiguous chunk attribution: summary=%+v posts=%d error=%v", out.Result.Summary, len(posts), err)
			}
			unknown := make(map[string]bool)
			for _, result := range out.Result.Items {
				if result.Status != "conflict" {
					continue
				}
				reason, _ := result.Reason.(map[string]any)
				if reason["committed"] != true || reason["outcome"] != "unknown" || result.Key == "" || !strings.Contains(fmt.Sprint(reason["message"]), result.Key) {
					t.Fatalf("missing unknown outcome evidence: %+v", result)
				}
				unknown[result.Key] = true
			}
			for _, sent := range posts[1].body {
				if !unknown[sent["key"].(string)] {
					t.Fatalf("second chunk key %s was not marked unknown", sent["key"])
				}
			}
			fake.clearLog()
			out, err = runSnapshotTestCLI(t, "import", "snapshot", path)
			if err != nil || len(fake.posts()) > 0 || committed && out.Plan.Summary.Planned != 0 || !committed && out.Plan.Summary.Planned != 50 {
				t.Fatalf("re-run preview: %+v %v", out.Plan.Summary, err)
			}
			for _, op := range out.Plan.Operations {
				if !unknown[op.Key] {
					t.Fatalf("re-run planned a record outside the ambiguous batch: %+v", op)
				}
			}
		})
	}
}

func TestImportSnapshotRefusesMissingKeyFanoutAndSmallCap(t *testing.T) {
	fake := newSnapshotTestServer(t)
	path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, snapshotTestBooks(2), nil, nil)
	t.Run("missing credential in preview", func(t *testing.T) {
		t.Setenv("ZOTERO_API_KEY", "")
		_, err := runSnapshotTestCLI(t, "import", "snapshot", path)
		if ExitCode(err) != 9 || !strings.Contains(err.Error(), "Zotero Web API key") || len(fake.requests()) != 0 {
			t.Fatalf("missing key: %v requests=%v", err, fake.requests())
		}
	})
	_, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--group", "all")
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "--group all") || len(fake.requests()) != 0 {
		t.Fatalf("fanout: %v requests=%v", err, fake.requests())
	}
	for _, approval := range [][]string{nil, {"--yes"}} {
		args := append([]string{"import", "snapshot", path, "--max-changes", "1"}, approval...)
		out, err := runSnapshotTestCLI(t, args...)
		if ExitCode(err) != 1 || out.Error == nil || !strings.Contains(out.Error.Message, "planned 2 change(s)") || len(fake.posts()) != 0 {
			t.Fatalf("cap: error=%v envelope error=%+v POSTs=%v", err, out.Error, fake.posts())
		}
	}
}

func TestImportSnapshotUndoTrashesItemsAndRefusesCollections(t *testing.T) {
	fake := newSnapshotTestServer(t)
	previousJournal, previousOutcome := mutationJournalRecorder, mutationOutcomeRecorder
	mutationJournalRecorder, mutationOutcomeRecorder = recordMutationJournal, recordMutationOutcome
	t.Cleanup(func() { mutationJournalRecorder, mutationOutcomeRecorder = previousJournal, previousOutcome })
	items := snapshotTestBooks(2)
	collection := map[string]any{"key": "CLLN2222", "version": 4, "name": "Keep this collection"}
	path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, items, []map[string]any{collection}, nil)
	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
	if err != nil {
		t.Fatal(err)
	}
	journal, _ := out.Journal.(map[string]any)
	run, _ := journal["run_id"].(string)
	if run == "" {
		t.Fatalf("missing journal ID: %v", out.Journal)
	}
	out, err = runSnapshotTestCLI(t, "journal", "undo", run, "--yes")
	if err != nil || out.Result == nil || out.Result.Summary.Applied != 2 {
		t.Fatalf("undo: %+v %v", out.Result, err)
	}
	journal, _ = out.Journal.(map[string]any)
	refused, _ := journal["refused"].([]any)
	if len(refused) != 1 || refused[0].(map[string]any)["key"] != "CLLN2222" || fake.records(snapshotTestLibrary, "collections")["CLLN2222"] == nil {
		t.Fatalf("undo did not preserve and report the refused collection: %v", out.Journal)
	}
	for key, item := range fake.records(snapshotTestLibrary, "items") {
		if item["deleted"] != float64(1) {
			t.Errorf("undo did not trash %s: %v", key, item)
		}
	}
}

func TestImportSnapshotNamesDefiniteVersionConflict(t *testing.T) {
	fake := newSnapshotTestServer(t)
	items := snapshotTestBooks(2)
	racingKey := items[0]["key"].(string)
	path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, items, nil, nil)
	fake.setFailure(0, false, map[string]int{racingKey: http.StatusPreconditionFailed})
	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
	if ExitCode(err) != 1 || out.Result == nil || out.Result.Summary.Applied != 1 || out.Result.Summary.Conflicts != 1 {
		t.Fatalf("version conflict: %+v %v", out.Result, err)
	}
	for _, result := range out.Result.Items {
		if result.Status == "conflict" {
			detail, _ := result.Reason.(map[string]any)
			if result.Key != racingKey || detail["committed"] != nil || !strings.Contains(fmt.Sprint(detail["message"]), racingKey) {
				t.Fatalf("definite rejection lost identity or claimed a commit: %+v", result)
			}
		}
	}
}

func TestImportSnapshotPreservesApprovedMembershipEdits(t *testing.T) {
	fake := newSnapshotTestServer(t)
	existing := map[string]any{"key": "CLLN2222", "name": "Archived name", "version": 4}
	absent := map[string]any{"key": "CLLN3333", "name": "Absent", "version": 4}
	currentCollection := maps.Clone(existing)
	currentCollection["name"], currentCollection["version"] = "Target name", 80
	fake.seed(snapshotTestLibrary, "collections", currentCollection)
	items := snapshotTestBooks(4)
	items[0]["collections"] = []string{"CLLN2222"}
	for _, item := range items[1:] {
		item["collections"] = []string{"CLLN3333"}
	}
	titleOnly, move, staleMembership, membershipOnly := maps.Clone(items[0]), maps.Clone(items[1]), maps.Clone(items[2]), maps.Clone(items[3])
	titleOnly["title"], titleOnly["version"] = "Previous title", 81
	move["title"], move["collections"], move["version"] = "Previous title", []string{"CLLN2222"}, 82
	staleMembership["title"], staleMembership["version"] = "Previous title", 83
	membershipOnly["collections"], membershipOnly["version"] = []string{"CLLN2222"}, 84
	fake.seed(snapshotTestLibrary, "items", titleOnly, move, staleMembership, membershipOnly)
	path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, items, []map[string]any{existing, absent}, nil)
	fake.setFailure(0, false, map[string]int{"CLLN2222": http.StatusBadRequest, "CLLN3333": http.StatusBadRequest})

	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes", "--allow-destructive")
	if ExitCode(err) != 13 || out.Result == nil || out.Result.Summary.Applied != 3 || out.Result.Summary.Skipped != 1 {
		t.Fatalf("apply: result=%+v error=%v", out.Result, err)
	}
	for _, post := range fake.posts() {
		if post.resource != "items" {
			continue
		}
		for _, patch := range post.body {
			if _, sent := patch["collections"]; sent || patch["key"] == membershipOnly["key"] {
				t.Errorf("sent a membership change after the new destination failed: %v", patch)
			}
		}
	}
	stored := fake.records(snapshotTestLibrary, "items")
	for i, coll := range []string{"CLLN2222", "CLLN2222", "CLLN3333", "CLLN2222"} {
		item := items[i]
		if got := stored[item["key"].(string)]; got["title"] != item["title"] || !reflect.DeepEqual(got["collections"], []string{coll}) {
			t.Fatalf("failed destination changed the existing membership or suppressed an unrelated edit: %v", got)
		}
	}
	for _, result := range out.Result.Items {
		if result.Key != move["key"] && result.Key != membershipOnly["key"] {
			continue
		}
		detail, _ := result.Reason.(map[string]any)
		if detail["reason"] != "collection_dependency_failed" ||
			!reflect.DeepEqual(detail["collections"], []any{"CLLN3333"}) ||
			detail["partial"] != (result.Key == move["key"]) {
			t.Errorf("missing partial or skipped outcome for %s: %+v", result.Key, result)
		}
	}
}

func TestImportSnapshotDoesNotOpenOrChangeMirror(t *testing.T) {
	fake := newSnapshotTestServer(t)
	item := snapshotTestData("AAAA2222", "book", "Archived title")
	target := snapshotTestData("AAAA2222", "book", "Web title")
	fake.seed(snapshotTestLibrary, "items", target)
	path, _ := snapshotTestArchive(t, 3, "users/71", []map[string]any{item}, nil, nil)
	mirrored := snapshotTestData("AAAA2222", "book", "Different account")
	seedWriteThroughItem(t, "AAAA2222", string(snapshotMarshal(t, snapshotTestWire("users/72", mirrored))))
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	readMirror := func() []byte {
		db, err := openStorePathForRead(t.Context(), dbPath)
		if err != nil || db == nil {
			t.Fatalf("open test mirror: %v", err)
		}
		defer db.Close()
		raw, err := db.GetContext(t.Context(), "items", "AAAA2222")
		if err != nil || len(raw) == 0 {
			t.Fatalf("read test mirror row: %s; %v", raw, err)
		}
		return raw
	}
	before := readMirror()
	previousMirror, previousJournal := mirrorWriteThrough, mutationJournalRecorder
	calls := 0
	mirrorWriteThrough = func(env *mutation.Envelope) {
		calls++
		applyMirrorWriteThrough(env)
	}
	mutationJournalRecorder = recordMutationJournal
	t.Cleanup(func() { mirrorWriteThrough, mutationJournalRecorder = previousMirror, previousJournal })

	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes", "--allow-destructive")
	if err != nil || out.Result == nil || out.Result.Summary.Applied != 1 {
		t.Fatalf("apply: result=%+v error=%v", out.Result, err)
	}
	if after := readMirror(); calls != 0 || !bytes.Equal(before, after) {
		t.Fatalf("apply touched the mirror (write-through calls: %d); before=%s after=%s", calls, before, after)
	}
	journal, _ := out.Journal.(map[string]any)
	if journal["run_id"] == nil || !strings.Contains(strings.Join(out.Snapshot.Warnings, "\n"), "zotio sync") {
		t.Fatalf("missing journal or sync hint: journal=%v warnings=%v", out.Journal, out.Snapshot.Warnings)
	}
}

func TestImportSnapshotSkipsAttachmentModeMismatch(t *testing.T) {
	fake := newSnapshotTestServer(t)
	item := snapshotTestData("ATTACH22", "attachment", "Archived title")
	item["linkMode"] = "linked_file"
	current := snapshotTestData("ATTACH22", "attachment", "Target title")
	current["linkMode"] = "imported_file"
	fake.seed(snapshotTestLibrary, "items", current)
	path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, []map[string]any{item}, nil, nil)
	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
	if err != nil || len(fake.posts()) != 0 || out.Snapshot.ItemTypes["attachment"].Skipped != 1 || len(out.Snapshot.Skips) != 1 {
		t.Fatalf("attachment was not excluded: skips=%+v error=%v posts=%v", out.Snapshot.Skips, err, fake.posts())
	}
	skip := out.Snapshot.Skips[0]
	if skip.Reason != "attachment_mode_mismatch" || skip.Key != "ATTACH22" || skip.SourceLinkMode != "linked_file" || skip.TargetLinkMode != "imported_file" {
		t.Fatalf("wrong mismatch report: %+v", skip)
	}
}

func TestImportSnapshotRequiresVerifiedTargetListings(t *testing.T) {
	for _, fault := range []string{"short itemKey batch", "items", "collections", "searches"} {
		t.Run(fault, func(t *testing.T) {
			fake := newSnapshotTestServer(t)
			items := snapshotTestBooks(2)
			collections := []map[string]any{{"key": "CLLN2222", "name": "Collection", "version": 4}}
			searches := []map[string]any{{"key": "SEAR2222", "name": "Search", "version": 4}}
			path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, items, collections, searches)
			fake.seed(snapshotTestLibrary, "items", items...)
			fake.mu.Lock()
			fake.shortItemPage = fault == "short itemKey batch"
			fake.missingTotal = fault
			fake.mu.Unlock()
			out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
			if ExitCode(err) != 5 || !strings.Contains(err.Error(), "Total-Results") || out.Result != nil || len(fake.posts()) != 0 {
				t.Fatalf("unverified listing became a plan: plan=%+v error=%v posts=%v", out.Plan, err, fake.posts())
			}
		})
	}
}

func TestImportSnapshotGroupTargetsOmitAttachmentLastRead(t *testing.T) {
	for _, source := range []string{snapshotTestLibrary, "groups/12"} {
		t.Run(source, func(t *testing.T) { testSnapshotGroupLastRead(t, source) })
	}
}

func testSnapshotGroupLastRead(t *testing.T, source string) {
	t.Helper()
	fake := newSnapshotTestServer(t)
	newItem := snapshotTestData("ATTACH22", "attachment", "Linked URL")
	oldItem := snapshotTestData("ATTACH33", "attachment", "Archived title")
	for _, item := range []map[string]any{newItem, oldItem} {
		item["linkMode"], item["url"], item["lastRead"] = "linked_url", "https://example.invalid", "2025-02-03T04:05:06Z"
	}
	current := maps.Clone(oldItem)
	delete(current, "lastRead")
	current["title"] = "Target title"
	fake.seed("groups/12", "items", current)
	path, _ := snapshotTestArchive(t, 3, source, []map[string]any{newItem, oldItem}, nil, nil)
	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--group", "12", "--yes", "--allow-destructive")
	if err != nil || out.Result == nil || out.Result.Summary.Applied != 2 {
		t.Fatalf("apply group copy: result=%+v error=%v", out.Result, err)
	}
	for _, post := range fake.posts() {
		for _, obj := range post.body {
			if _, sent := obj["lastRead"]; sent {
				t.Errorf("group copy sent lastRead: %v", obj)
			}
		}
	}
}

func TestImportSnapshotRequiresOneTargetGeneration(t *testing.T) {
	for _, fault := range []string{"second item batch", "searches", "missing", "recovers"} {
		t.Run(fault, func(t *testing.T) {
			fake := newSnapshotTestServer(t)
			items := snapshotTestBooks(51)
			collections := []map[string]any{{"key": "CLLN2222", "name": "Collection", "version": 4}}
			searches := []map[string]any{{"key": "SEAR2222", "name": "Search", "version": 4}}
			path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, items, collections, searches)
			searchReads := 0
			fake.mu.Lock()
			fake.listVersion = func(resource string, req *http.Request) string {
				if resource == "searches" {
					searchReads++
				}
				switch fault {
				case "second item batch":
					if resource == "items" && req.URL.Query().Get("limit") == "1" {
						return "101"
					}
				case "searches":
					if resource == "searches" {
						return "101"
					}
				case "missing":
					if resource == "items" {
						return ""
					}
				case "recovers":
					if resource == "searches" && searchReads == 1 {
						return "101"
					}
				}
				return "100"
			}
			fake.mu.Unlock()
			out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
			restarts := 0
			for _, req := range fake.requests() {
				if req.method == http.MethodGet && req.resource == "collections" {
					restarts++
				}
			}
			if fault == "recovers" {
				if err != nil || out.Result == nil || out.Result.Summary.Applied != 53 || restarts != 2 {
					t.Fatalf("target did not restart and settle: result=%+v error=%v scans=%d", out.Result, err, restarts)
				}
			} else if ExitCode(err) != 9 || !strings.Contains(err.Error(), "re-run the preview") || out.Result != nil || len(fake.posts()) != 0 || restarts != 3 {
				t.Fatalf("incoherent target became a plan: plan=%+v error=%v posts=%v scans=%d", out.Plan, err, fake.posts(), restarts)
			}
		})
	}
}

func TestImportSnapshotSkipsAnnotationWithTargetOnlyParent(t *testing.T) {
	fake := newSnapshotTestServer(t)
	attachment := snapshotTestData("ATTACH22", "attachment", "Target only")
	annotation := snapshotTestData("ANN22222", "annotation", "")
	annotation["parentItem"], attachment["linkMode"] = attachment["key"], "linked_url"
	fake.seed(snapshotTestLibrary, "items", attachment)
	path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, []map[string]any{annotation}, nil, nil)
	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--attachments", "skip", "--yes")
	if err != nil || len(out.Snapshot.Skips) != 1 || out.Snapshot.Skips[0].Key != annotation["key"] ||
		out.Snapshot.Skips[0].Reason != "attachment_policy" || out.Plan.Summary.Planned != 0 || len(fake.posts()) != 0 {
		t.Fatalf("annotation bypassed the attachment policy: snapshot=%+v error=%v posts=%v", out.Snapshot, err, fake.posts())
	}
}

func TestImportSnapshotRewritesOnlyProvenDesktopAliases(t *testing.T) {
	for _, plane := range []string{snapshotPlaneDesktop, snapshotPlaneMirror, snapshotPlaneWeb} {
		t.Run(plane, func(t *testing.T) {
			fake := newSnapshotTestServer(t)
			item := snapshotTestData("BUNK2222", "book", "Related item")
			aliases := []any{
				"http://zotero.org/users/local/abcd1234/items/BUNK2222",
				"https://zotero.org/users/0/items/BUNK2222",
				"http://zotero.org/users/local/abcd1234/items/MISSING2",
				"https://zotero.org/users/0/items/MISSING3",
				"https://zotero.org/users/local/bad!key/items/BUNK2222",
			}
			item["relations"] = map[string]any{"dc:relation": aliases}
			path, lf := snapshotTestArchive(t, 3, snapshotTestLibrary, []map[string]any{item}, nil, nil)
			lf.Source.Plane = plane
			snapshotTestWrite(t, path+".manifest.json", snapshotMarshal(t, lf))
			out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--group", "12", "--yes")
			posts := fake.posts()
			if err != nil || len(posts) != 1 || len(posts[0].body) != 1 {
				t.Fatalf("apply: error=%v posts=%v", err, posts)
			}
			want := aliases
			if plane != snapshotPlaneWeb {
				want = []any{"http://zotero.org/groups/12/items/BUNK2222", "https://zotero.org/groups/12/items/BUNK2222", aliases[4]}
			}
			got, _ := posts[0].body[0]["relations"].(map[string]any)
			warnings := strings.Join(out.Snapshot.Warnings, "\n")
			for _, key := range []string{"MISSING2", "MISSING3"} {
				if strings.Contains(warnings, key) != (plane != snapshotPlaneWeb) {
					t.Errorf("incorrect alias warning for %s: %s", key, warnings)
				}
			}
			if !reflect.DeepEqual(got["dc:relation"], want) {
				t.Fatalf("wrong alias projection: got %v want %v", got["dc:relation"], want)
			}
		})
	}
}

func TestImportSnapshotReconcilesConcurrentCreates(t *testing.T) {
	for _, equal := range []bool{true, false} {
		t.Run(fmt.Sprintf("matches=%t", equal), func(t *testing.T) {
			fake := newSnapshotTestServer(t)
			previousJournal := mutationJournalRecorder
			mutationJournalRecorder = recordMutationJournal
			t.Cleanup(func() { mutationJournalRecorder = previousJournal })
			parent := snapshotTestData("PARENT22", "book", "Parent")
			child := snapshotTestData("CHILD222", "note", "")
			child["parentItem"], child["note"] = parent["key"], "<p>Note</p>"
			concurrent := maps.Clone(parent)
			concurrent["version"] = 88
			if !equal {
				concurrent["publisher"] = "Concurrent publisher"
			}
			fake.mu.Lock()
			fake.racingItems = map[string]map[string]any{"PARENT22": concurrent}
			fake.mu.Unlock()
			path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, []map[string]any{child, parent}, nil, nil)
			out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
			posts := fake.posts()
			if !equal {
				if ExitCode(err) != 1 || out.Result == nil || out.Result.Summary.Conflicts != 1 || out.Result.Summary.Skipped != 1 ||
					len(posts) != 1 || out.Snapshot.Skips[0].ParentStatus != "conflict" {
					t.Fatalf("concurrent edit did not block child: result=%+v skips=%+v posts=%v error=%v", out.Result, out.Snapshot.Skips, posts, err)
				}
				return
			}
			if err != nil || out.Result == nil || out.Result.Summary.NoOp != 1 || out.Result.Summary.Applied != 1 ||
				out.Snapshot.Resources["items"].Unchanged != 1 || len(posts) != 2 || posts[1].body[0]["key"] != child["key"] {
				t.Fatalf("matching concurrent create did not release child: result=%+v posts=%v error=%v", out.Result, posts, err)
			}
			journal, _ := out.Journal.(map[string]any)
			run, _ := journal["run_id"].(string)
			entry, _, err := readJournalEntryForUndo(run)
			if err != nil {
				t.Fatalf("read journal: %v", err)
			}
			inverse, refused := mutation.InverseOps(entry)
			if len(inverse) != 1 || inverse[0].Key != child["key"] || len(refused) != 0 {
				t.Fatalf("undo would trash the concurrent parent's key: inverse=%+v refused=%+v", inverse, refused)
			}
		})
	}
}

func TestImportSnapshotTreatsHTTP501AsDefiniteRejection(t *testing.T) {
	fake := newSnapshotTestServer(t)
	path, _ := snapshotTestArchive(t, 3, snapshotTestLibrary, snapshotTestBooks(2), nil, nil)
	fake.setFailure(1, false, nil)
	fake.mu.Lock()
	fake.failureStatus = http.StatusNotImplemented
	fake.mu.Unlock()
	out, err := runSnapshotTestCLI(t, "import", "snapshot", path, "--yes")
	if ExitCode(err) != 5 || out.Result == nil || out.Result.Summary.Failed != 2 ||
		out.Result.Summary.Conflicts != 0 || resultHasCommittedWrite(out.Result) {
		t.Fatalf("501 was not a definite API rejection: result=%+v error=%v", out.Result, err)
	}
}

func TestImportSnapshotHelpExplainsAuthoritativeUpdates(t *testing.T) {
	root := RootCmd()
	root.SetArgs([]string{"import", "snapshot", "--help"})
	var stdout bytes.Buffer
	root.SetOut(&stdout)
	if err := ExecuteRootInProcess(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	help := stdout.String()
	if !strings.Contains(help, "approved update removes fields, tags, and memberships absent") ||
		!strings.Contains(help, "--allow-destructive") || !strings.Contains(help, "never writes objects found only in the target") {
		t.Fatalf("snapshot help does not explain the scope of an update:\n%s", help)
	}
}
