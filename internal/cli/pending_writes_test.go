// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// A marker must hold the mirror against the read plane for exactly as long as
// the plane is known to be stale, and not one sync longer.

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

func pendingWritesTestItem(key string) json.RawMessage {
	return json.RawMessage(`{"key":"` + key + `","version":1,"data":{"key":"` + key + `","itemType":"book","title":"` + key + `"}}`)
}

func pendingWritesTestKeys(t *testing.T, page []json.RawMessage) []string {
	t.Helper()
	keys := make([]string, 0, len(page))
	for _, raw := range page {
		if raw == nil {
			t.Fatal("reconcilePendingWrites returned a nil row; the drop sentinel leaked into the stored page")
		}
		keys = append(keys, pendingWriteID("items", raw))
	}
	return keys
}

// pendingWritesTestPlane answers every request with body.
func pendingWritesTestPlane(t *testing.T, body string) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var rows []json.RawMessage
		if json.Unmarshal([]byte(body), &rows) == nil {
			w.Header().Set("Total-Results", fmt.Sprint(len(rows)))
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return syncTestClient(srv.URL)
}

// A deletion marker removes the key from the page instead of merging into it.
// Merging is meaningless for a delete — there is no field to replay — and
// storing the row is the resurrection itself. Suppression is per key: the rest
// of the page is what the read plane genuinely reports and must still land, in
// the order it arrived.
func TestReconcilePendingWritesDropsRowsMarkedDeleted(t *testing.T) {
	db := syncTestOpenStore(t)
	defer db.Close()

	for _, key := range []string{"GONE1", "GONE2"} {
		if _, err := db.UpsertKeyed("items", []string{key}, []json.RawMessage{pendingWritesTestItem(key)}); err != nil {
			t.Fatalf("seed %s: %v", key, err)
		}
		if err := db.ReapMirroredItem(key); err != nil {
			t.Fatalf("ReapMirroredItem %s: %v", key, err)
		}
	}

	page := []json.RawMessage{
		pendingWritesTestItem("GONE1"),
		pendingWritesTestItem("KEEP1"),
		pendingWritesTestItem("GONE2"),
		pendingWritesTestItem("KEEP2"),
	}
	stderr := captureStderr(t, func() {
		merged, stillPending, rerr := reconcilePendingWrites(t.Context(), db, "items", page)
		if rerr != nil {
			t.Fatalf("reconcile: %v", rerr)
		}
		got := pendingWritesTestKeys(t, merged)
		if strings.Join(got, ",") != "KEEP1,KEEP2" {
			t.Errorf("stored page = %v, want [KEEP1 KEEP2]: a purged key was re-inserted, or an unrelated row was dropped", got)
		}
		if stillPending != 2 {
			t.Errorf("stillPending = %d, want 2: both deletions are unconfirmed until the read plane stops listing them", stillPending)
		}
	})
	if stderr != "" {
		t.Errorf("stderr = %q, want silence: an in-window delete is the normal case, not a warning", stderr)
	}

	pending, err := db.PendingWrites("items")
	if err != nil {
		t.Fatalf("PendingWrites: %v", err)
	}
	for _, key := range []string{"GONE1", "GONE2"} {
		if !pending[key].Deleted {
			t.Errorf("deletion marker for %s was cleared while the read plane still lists the key; the next page resurrects it", key)
		}
	}
}

// Documented TTL behaviour for a DELETION marker: the clock reports, it does
// not retire. The marker is written only after the write plane reported the
// delete applied, so a read plane still listing the key after the whole TTL
// means the desktop never synced — not that the object is back. Retiring on
// age would let elapsed time overrule a confirmed delete and put the item into
// offline reads and search in exactly the situation the marker exists for, and
// a warning does not undo a ghost. So the marker stays, the row stays
// suppressed, and zotio says the delete has not propagated.
func TestPendingWriteAgeCheckKeepsAConfirmedDeletionMarkerPastItsTTL(t *testing.T) {
	db := syncTestOpenStore(t)
	defer db.Close()

	if _, err := db.UpsertKeyed("items", []string{"STUCK"}, []json.RawMessage{pendingWritesTestItem("STUCK")}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.ReapMirroredItem("STUCK"); err != nil {
		t.Fatalf("ReapMirroredItem: %v", err)
	}
	if _, err := db.DB().Exec(`UPDATE pending_writes SET written_at = ? WHERE id = 'STUCK'`,
		time.Now().Add(-2*pendingWriteTTL)); err != nil {
		t.Fatalf("age deletion marker: %v", err)
	}

	// No field marker expires, so the check reads nothing.
	stderr := captureStderr(t, func() {
		checkPendingWriteAges(t.Context(), nil, db, "items")
	})
	if !strings.Contains(stderr, "STUCK") || !strings.Contains(stderr, "permanently deleted") {
		t.Errorf("stderr = %q, want a warning naming the key and the unpropagated delete: an indefinite suppression the user is never told about is its own bug", stderr)
	}
	pending, err := db.PendingWrites("items")
	if err != nil {
		t.Fatalf("PendingWrites: %v", err)
	}
	if !pending["STUCK"].Deleted {
		t.Fatal("the age check retired a confirmed deletion marker; the next stale listing would resurrect a purged item")
	}

	// And the row stays suppressed, which is the whole reason not to retire it.
	merged, stillPending, rerr := reconcilePendingWrites(t.Context(), db, "items", []json.RawMessage{pendingWritesTestItem("STUCK")})
	if rerr != nil {
		t.Fatalf("reconcile: %v", rerr)
	}
	if got := pendingWritesTestKeys(t, merged); len(got) != 0 {
		t.Fatalf("stored page = %v, want empty: a purged item must not be stored because a week passed", got)
	}
	if stillPending != 1 {
		t.Errorf("stillPending = %d, want 1: the deletion is still unconfirmed", stillPending)
	}
}

// The field-change half of the same pass keeps the old rule: a local guess that
// may never converge yields to the read plane once the TTL is up. Retiring it
// does not contradict any confirmed fact — the write plane confirmed a field
// value, not the absence of the object.
func TestPendingWriteAgeCheckRetiresAnExpiredFieldMarker(t *testing.T) {
	db := syncTestOpenStore(t)
	defer db.Close()

	if err := db.RecordPendingWrite("items", "DRIFTED", []byte(`[{"field":"collections","add":"TARGET"}]`)); err != nil {
		t.Fatalf("record pending write: %v", err)
	}
	if _, err := db.DB().Exec(`UPDATE pending_writes SET written_at = ? WHERE id = 'DRIFTED'`,
		time.Now().Add(-2*pendingWriteTTL)); err != nil {
		t.Fatalf("age field marker: %v", err)
	}

	// The plane does not have the object, so only the marker goes.
	stderr := captureStderr(t, func() {
		checkPendingWriteAges(t.Context(), pendingWritesTestPlane(t, "[]"), db, "items")
	})
	if !strings.Contains(stderr, "DRIFTED") {
		t.Errorf("stderr = %q, want a warning naming the abandoned write", stderr)
	}
	pending, err := db.PendingWrites("items")
	if err != nil {
		t.Fatalf("PendingWrites: %v", err)
	}
	if _, ok := pending["DRIFTED"]; ok {
		t.Fatal("an expired field marker survived; it would pin the row to a local copy indefinitely")
	}
}

// A marker whose written_at is NULL cannot be aged, so the pass must leave it
// alone rather than treat an unrecorded clock as infinitely old and retire a
// marker that has held for no time at all.
func TestPendingWriteAgeCheckKeepsAFieldMarkerWithNoRecordedClock(t *testing.T) {
	db := syncTestOpenStore(t)
	defer db.Close()

	if err := db.RecordPendingWrite("items", "NOCLOCK", []byte(`[{"field":"collections","add":"TARGET"}]`)); err != nil {
		t.Fatalf("record pending write: %v", err)
	}
	if _, err := db.DB().Exec(`UPDATE pending_writes SET written_at = NULL WHERE id = 'NOCLOCK'`); err != nil {
		t.Fatalf("clear written_at: %v", err)
	}

	checkPendingWriteAges(t.Context(), nil, db, "items")

	pending, err := db.PendingWrites("items")
	if err != nil {
		t.Fatalf("PendingWrites: %v", err)
	}
	if _, ok := pending["NOCLOCK"]; !ok {
		t.Fatal("the pass retired a marker with no recorded written_at; an unknown clock is not an expired one")
	}
}

// Markers are scoped per resource type. The reap writes one for items and one
// for items-trash because both planes keep listing a purged key, but a marker
// for one resource must never suppress a same-keyed row of another — Zotero
// keys are unique per library, not per resource, and a collection can share a
// key shape with an item.
func TestReconcilePendingWritesScopesDeletionMarkersToTheirResource(t *testing.T) {
	db := syncTestOpenStore(t)
	defer db.Close()

	if _, err := db.UpsertKeyed("items", []string{"SHARED"}, []json.RawMessage{pendingWritesTestItem("SHARED")}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.ReapMirroredItem("SHARED"); err != nil {
		t.Fatalf("ReapMirroredItem: %v", err)
	}

	page := []json.RawMessage{json.RawMessage(`{"key":"SHARED","version":1,"data":{"key":"SHARED","name":"A collection"}}`)}
	merged, stillPending, rerr := reconcilePendingWrites(t.Context(), db, "collections", page)
	if rerr != nil {
		t.Fatalf("reconcile: %v", rerr)
	}
	if len(merged) != 1 {
		t.Fatalf("stored collections page = %d rows, want 1: an items deletion marker suppressed a collection", len(merged))
	}
	if stillPending != 0 {
		t.Errorf("stillPending = %d, want 0", stillPending)
	}
}

// Two writes to one item inside the plane-lag window must BOTH survive a sync
// that still reads the pre-write row. The marker used to hold only the newest
// write, so the sync replayed the second change and rolled the first back in
// the mirror; the marker must also outlive a read plane that carries only one
// of the two, and clear once it carries both (finding zotio-1cae2be097ce0be3).
func TestReconcilePendingWritesReplaysEveryUnconfirmedWriteToOneItem(t *testing.T) {
	db := syncTestOpenStore(t)
	defer db.Close()

	const key = "TWOWRITE"
	row := func(collections []string, tags []string, title string) json.RawMessage {
		cols, _ := json.Marshal(collections)
		tagObjs := make([]map[string]string, 0, len(tags))
		for _, tag := range tags {
			tagObjs = append(tagObjs, map[string]string{"tag": tag})
		}
		tagJSON, _ := json.Marshal(tagObjs)
		return json.RawMessage(`{"key":"` + key + `","version":1,"data":{"key":"` + key + `","itemType":"book","title":"` + title + `","collections":` + string(cols) + `,"tags":` + string(tagJSON) + `}}`)
	}
	if _, err := db.UpsertKeyed("items", []string{key}, []json.RawMessage{row(nil, nil, "T")}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// Write-through of `items add-to-collection`, `items tags add`, then two
	// retitles: each op replays onto the mirror row and records its own changes.
	writes := []struct {
		row     json.RawMessage
		changes []mutation.Change
	}{
		{row([]string{"COLL1"}, nil, "T"), []mutation.Change{{Field: "collections", Add: "COLL1"}}},
		{row([]string{"COLL1"}, []string{"later"}, "T"), []mutation.Change{{Field: "tags", Add: "later"}}},
		{row([]string{"COLL1"}, []string{"later"}, "First"), []mutation.Change{{Field: "title", Add: "First"}}},
		{row([]string{"COLL1"}, []string{"later"}, "Second"), []mutation.Change{{Field: "title", Add: "Second"}}},
	}
	for i, w := range writes {
		if err := recordMirroredWrite(db, key, w.row, w.changes, false); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	shape := func(t *testing.T, raw json.RawMessage) (collections []string, tags []string, title string) {
		t.Helper()
		var item struct {
			Data struct {
				Title       string   `json:"title"`
				Collections []string `json:"collections"`
				Tags        []struct {
					Tag string `json:"tag"`
				} `json:"tags"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			t.Fatalf("decode merged row: %v", err)
		}
		for _, tag := range item.Data.Tags {
			tags = append(tags, tag.Tag)
		}
		return item.Data.Collections, tags, item.Data.Title
	}
	reconcile := func(page json.RawMessage) (json.RawMessage, int) {
		t.Helper()
		merged, stillPending, err := reconcilePendingWrites(t.Context(), db, "items", []json.RawMessage{page})
		if err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if len(merged) != 1 {
			t.Fatalf("reconcile returned %d rows, want 1", len(merged))
		}
		return merged[0], stillPending
	}

	// The same-field retitles collapse to the newest one.
	pending, err := db.PendingWrites("items")
	if err != nil {
		t.Fatalf("PendingWrites: %v", err)
	}
	var recorded []mutation.Change
	if err := json.Unmarshal(pending[key].Changes, &recorded); err != nil {
		t.Fatalf("decode marker: %v", err)
	}
	if len(recorded) != 3 || recorded[2].Field != "title" || recorded[2].Add != "Second" {
		t.Fatalf("marker = %+v, want the collection, the tag and only the newest title", recorded)
	}

	// The read plane has seen none of the writes yet.
	merged, stillPending := reconcile(row(nil, nil, "T"))
	collections, tags, title := shape(t, merged)
	if strings.Join(collections, ",") != "COLL1" || strings.Join(tags, ",") != "later" || title != "Second" {
		t.Fatalf("replayed row = collections %v tags %v title %q, want every unconfirmed write", collections, tags, title)
	}
	if stillPending != 1 {
		t.Fatalf("stillPending = %d, want the marker held while the plane lags", stillPending)
	}

	// The read plane has caught up on the collection only: the tag and title
	// are still owed, so the marker must survive and keep replaying them.
	merged, stillPending = reconcile(row([]string{"COLL1"}, nil, "T"))
	if _, tags, title := shape(t, merged); strings.Join(tags, ",") != "later" || title != "Second" {
		t.Fatalf("replayed tags = %v title %q, want the still-unconfirmed writes replayed", tags, title)
	}
	if stillPending != 1 {
		t.Fatalf("stillPending = %d, want the marker held until the plane carries every write", stillPending)
	}

	// Every write landed: replay is a no-op and the marker retires.
	if _, stillPending = reconcile(row([]string{"COLL1"}, []string{"later"}, "Second")); stillPending != 0 {
		t.Fatalf("stillPending = %d, want the marker cleared once the plane carries every write", stillPending)
	}
	pending, err = db.PendingWrites("items")
	if err != nil {
		t.Fatalf("PendingWrites: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("pending markers = %v, want none after confirmation", pending)
	}
}

// An accumulated marker must not replay an earlier write over a field someone
// else has changed since. Sequence, with no sync in between: a CLI write sets
// the title to A and Zotero receives it; the user then retitles to B; a second
// CLI write changes only the DOI. The marker holds both writes, so the sync that
// finally reports title B and the new DOI used to replay A over B and, because
// the plane keeps reporting B, never clear the marker.
func TestReconcilePendingWritesDoesNotReplayAFieldTheReadPlaneMovedOn(t *testing.T) {
	db := syncTestOpenStore(t)
	defer db.Close()

	const key = "MOVEDON"
	row := func(title, doi string) json.RawMessage {
		return json.RawMessage(`{"key":"` + key + `","version":1,"data":{"key":"` + key + `","itemType":"book","title":"` + title + `","DOI":"` + doi + `"}}`)
	}
	if _, err := db.UpsertKeyed("items", []string{key}, []json.RawMessage{row("Original", "")}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for i, w := range []struct {
		row     json.RawMessage
		changes []mutation.Change
	}{
		{row("A", ""), []mutation.Change{{Field: "title", Add: "A"}}},
		{row("A", "10.1/new"), []mutation.Change{{Field: "DOI", Add: "10.1/new"}}},
	} {
		if err := recordMirroredWrite(db, key, w.row, w.changes, false); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	reconcile := func(page json.RawMessage) (data map[string]any, stillPending int) {
		t.Helper()
		merged, stillPending, err := reconcilePendingWrites(t.Context(), db, "items", []json.RawMessage{page})
		if err != nil || len(merged) != 1 {
			t.Fatalf("reconcile: rows=%d err=%v", len(merged), err)
		}
		var item struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(merged[0], &item); err != nil {
			t.Fatalf("decode merged row: %v", err)
		}
		return item.Data, stillPending
	}

	// A plane that still shows the pre-write row lags: both writes replay.
	if data, stillPending := reconcile(row("Original", "")); data["title"] != "A" || data["DOI"] != "10.1/new" || stillPending != 1 {
		t.Fatalf("lagging plane: title %v DOI %v pending %d, want both writes replayed and the marker held", data["title"], data["DOI"], stillPending)
	}
	// The user retitled to B; the plane carries B and the DOI write.
	data, stillPending := reconcile(row("B", "10.1/new"))
	if data["title"] != "B" {
		t.Fatalf("title = %v, want the user's later edit B kept, not the recorded A replayed over it", data["title"])
	}
	if stillPending != 0 {
		t.Fatalf("stillPending = %d, want the marker cleared: the plane carries the DOI write and moved past the title write", stillPending)
	}
}

// A journal undo can invert two ops on one item. The first replaces whatever
// marker the item held; the second must add to it, or the next sync from the
// lagging read plane rolls the first reversal back.
func TestApplyMirrorWriteThroughKeepsEveryReconcilingOpOnOneItem(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stale := `{"key":"P1","version":1,"data":{"key":"P1","itemType":"book","title":"T","tags":[{"tag":"a"},{"tag":"b"}]}}`
	seedWriteThroughItem(t, "P1", stale)
	db, err := openExistingStoreForWrite(t.Context(), "zotio")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// An earlier unconfirmed write the undo was computed without.
	if err := recordMirroredWrite(db, "P1", json.RawMessage(stale), []mutation.Change{{Field: "title", Add: "Overruled"}}, false); err != nil {
		t.Fatal(err)
	}

	rename := func(id, from, to string) mutation.Op {
		return mutation.Op{ID: id, Key: "P1", Kind: "undo.tag_rename", Reconciles: true, Changes: []mutation.Change{{Field: "tags", Remove: from}, {Field: "tags", Add: to}}}
	}
	applyMirrorWriteThrough(&mutation.Envelope{
		Plan: mutation.Plan{Operations: []mutation.Op{rename("one", "a", "A"), rename("two", "b", "B")}},
		Result: &mutation.Result{Items: []mutation.ResultItem{
			{OpID: "one", Key: "P1", Status: "applied"},
			{OpID: "two", Key: "P1", Status: "applied"},
		}},
	})

	merged, stillPending, err := reconcilePendingWrites(t.Context(), db, "items", []json.RawMessage{json.RawMessage(stale)})
	if err != nil || len(merged) != 1 || stillPending != 1 {
		t.Fatalf("reconcile = %d rows, %d pending, %v", len(merged), stillPending, err)
	}
	row := string(merged[0])
	if !strings.Contains(row, `"tag":"A"`) || !strings.Contains(row, `"tag":"B"`) || !strings.Contains(row, `"title":"T"`) {
		t.Fatalf("replayed row = %s, want both renames and not the replaced title write", row)
	}
}

// The read plane can learn of a creator rename before it learns of a later
// write. The rename is then already in place and must not discard the marker.
func TestReconcilePendingWritesKeepsLaterWriteAfterCreatorRenameLanded(t *testing.T) {
	db := syncTestOpenStore(t)
	defer db.Close()
	row := func(name, title string) json.RawMessage {
		return json.RawMessage(`{"key":"P1","version":1,"data":{"key":"P1","itemType":"book","title":"` + title + `","creators":[{"creatorType":"author","name":"` + name + `"}]}}`)
	}
	if _, err := db.UpsertKeyed("items", []string{"P1"}, []json.RawMessage{row("Old", "T")}); err != nil {
		t.Fatal(err)
	}
	for _, write := range []struct {
		title  string
		change mutation.Change
	}{
		{"T", mutation.Change{Field: "creators", Remove: "Old", Add: "Between"}},
		{"T", mutation.Change{Field: "creators", Remove: "Between", Add: "New"}},
		{"Later", mutation.Change{Field: "title", Add: "Later"}},
	} {
		if err := recordMirroredWrite(db, "P1", row("New", write.title), []mutation.Change{write.change}, false); err != nil {
			t.Fatal(err)
		}
	}

	merged, stillPending, err := reconcilePendingWrites(t.Context(), db, "items", []json.RawMessage{row("New", "T")})
	if err != nil || len(merged) != 1 || stillPending != 1 {
		t.Fatalf("reconcile = %d rows, %d pending, %v; want the marker kept", len(merged), stillPending, err)
	}
	if !strings.Contains(string(merged[0]), `"title":"Later"`) {
		t.Fatalf("replayed row = %s, want the later title", merged[0])
	}
	pending, err := db.PendingWrites("items")
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %v, %v; want the marker kept", pending, err)
	}
}

// items update --tags replaces the whole list. Once the plane shows a list that
// is neither the one written nor an earlier one, someone edited it since.
func TestReconcilePendingWritesDoesNotReplayAListTheReadPlaneMovedOn(t *testing.T) {
	const key = "LSTS2345"
	row := func(tags ...string) json.RawMessage {
		list := make([]map[string]any, 0, len(tags))
		for _, tag := range tags {
			list = append(list, map[string]any{"tag": tag})
		}
		raw, err := json.Marshal(map[string]any{"key": key, "data": map[string]any{"key": key, "itemType": "book", "tags": list}})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	set := func(tags ...any) mutation.Change {
		list := make([]any, 0, len(tags))
		for _, tag := range tags {
			list = append(list, map[string]any{"tag": tag})
		}
		return mutation.Change{Field: "tags_set", Add: list}
	}
	first := set("first")
	first.Remove = set("old", "live").Add
	for _, tc := range []struct {
		name    string
		page    json.RawMessage
		want    string
		pending int
	}{
		{"before both writes", row("old"), "x y", 1},
		{"between the writes", row("first"), "x y", 1},
		{"written, other order", row("y", "x"), "y x", 0},
		{"the live list a stale mirror lacked", row("old", "live"), "x y", 1},
		{"edited since", row("x", "y", "z"), "x y z", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := syncTestOpenStore(t)
			defer db.Close()
			if _, err := db.UpsertKeyed("items", []string{key}, []json.RawMessage{row("old")}); err != nil {
				t.Fatal(err)
			}
			if err := recordMirroredWrite(db, key, row("first"), []mutation.Change{first}, false); err != nil {
				t.Fatal(err)
			}
			if err := recordMirroredWrite(db, key, row("x", "y"), []mutation.Change{set("x", "y")}, false); err != nil {
				t.Fatal(err)
			}
			merged, pending, err := reconcilePendingWrites(t.Context(), db, "items", []json.RawMessage{tc.page})
			if err != nil || len(merged) != 1 {
				t.Fatalf("rows = %d, %v", len(merged), err)
			}
			var item struct {
				Data struct {
					Tags []struct {
						Tag string `json:"tag"`
					} `json:"tags"`
				} `json:"data"`
			}
			if err := json.Unmarshal(merged[0], &item); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, tag := range item.Data.Tags {
				got = append(got, tag.Tag)
			}
			if strings.Join(got, " ") != tc.want || pending != tc.pending {
				t.Errorf("tags = %v, pending %d; want %s, %d", got, pending, tc.want, tc.pending)
			}
		})
	}
}

// A journal undo replaces the marker and with it the earlier states of a list.
// The read plane can still show one of them after the next replacement.
func TestReconcilePendingWritesReplaysAListSetAfterAnUndo(t *testing.T) {
	const key = "UNDO2345"
	row := func(tag string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"key":%q,"data":{"key":%q,"itemType":"book","title":"T","tags":[{"tag":%q}]}}`, key, key, tag))
	}
	set := func(tag string) mutation.Change {
		return mutation.Change{Field: "tags_set", Add: []any{map[string]any{"tag": tag}}}
	}
	db := syncTestOpenStore(t)
	defer db.Close()
	if _, err := db.UpsertKeyed("items", []string{key}, []json.RawMessage{row("old")}); err != nil {
		t.Fatal(err)
	}
	title := mutation.Change{Field: "title", Add: "T"}
	for _, write := range []struct {
		tag    string
		change mutation.Change
		undo   bool
	}{
		{"x", set("x"), false},
		{"x", title, true},
		{"x", title, false}, // overrules the undo's own entry
		{"q", set("q"), false},
		{"r", set("r"), false},
	} {
		if err := recordMirroredWrite(db, key, row(write.tag), []mutation.Change{write.change}, write.undo); err != nil {
			t.Fatal(err)
		}
	}
	merged, pending, err := reconcilePendingWrites(t.Context(), db, "items", []json.RawMessage{row("old")})
	if err != nil || len(merged) != 1 {
		t.Fatalf("rows = %d, %v", len(merged), err)
	}
	if got := string(merged[0]); pending != 1 || !strings.Contains(got, `"tag":"r"`) || strings.Contains(got, `"tag":"old"`) {
		t.Errorf("item = %s, pending %d; want tag r and the marker kept", got, pending)
	}
}

// An undo suspends the check only for the fields whose entries it dropped, and
// a dropped scalar has the same gap as a dropped list.
func TestReconcilePendingWritesAfterAnUndoChecksTheOtherFields(t *testing.T) {
	const key = "UNDO3456"
	row := func(title, tag string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"key":%q,"data":{"key":%q,"itemType":"book","title":%q,"tags":[{"tag":%q}]}}`, key, key, title, tag))
	}
	title := func(v string) mutation.Change { return mutation.Change{Field: "title", Add: v} }
	db := syncTestOpenStore(t)
	defer db.Close()
	if _, err := db.UpsertKeyed("items", []string{key}, []json.RawMessage{row("Orig", "old")}); err != nil {
		t.Fatal(err)
	}
	for _, write := range []struct {
		row    json.RawMessage
		change mutation.Change
		undo   bool
	}{
		{row("A1", "old"), title("A1"), false},
		{row("A1", "old"), mutation.Change{Field: "DOI", Add: "10.1/x"}, true},
		{row("A2", "old"), title("A2"), false},
		{row("A2", "q"), mutation.Change{Field: "tags_set", Add: []any{map[string]any{"tag": "q"}}}, false},
	} {
		if err := recordMirroredWrite(db, key, write.row, []mutation.Change{write.change}, write.undo); err != nil {
			t.Fatal(err)
		}
	}
	merged, _, err := reconcilePendingWrites(t.Context(), db, "items", []json.RawMessage{row("Orig", "edited")})
	if err != nil || len(merged) != 1 {
		t.Fatalf("rows = %d, %v", len(merged), err)
	}
	if got := string(merged[0]); !strings.Contains(got, `"title":"A2"`) || !strings.Contains(got, `"tag":"edited"`) {
		t.Errorf("item = %s; want the title replayed and the later tag edit accepted", got)
	}
}
