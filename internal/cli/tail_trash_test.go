// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
)

// tailTrashLibrary is a synthetic library that applies the Web API listing
// rules: /items leaves trashed items out unless includeTrashed=1 is sent, and
// /deleted names only permanently deleted items.
type tailTrashLibrary struct {
	version int
	items   map[string]tailTrashItem
	erased  map[string]int
}

type tailTrashItem struct {
	version int
	trashed bool
}

func (l *tailTrashLibrary) set(key string, trashed bool) {
	l.version++
	l.items[key] = tailTrashItem{version: l.version, trashed: trashed}
}

func (l *tailTrashLibrary) erase(key string) {
	l.version++
	delete(l.items, key)
	l.erased[key] = l.version
}

func newTailTrashLibrary(t *testing.T) (*tailTrashLibrary, string) {
	t.Helper()
	lib := &tailTrashLibrary{items: map[string]tailTrashItem{}, erased: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		since, _ := strconv.Atoi(r.URL.Query().Get("since"))
		w.Header().Set("Last-Modified-Version", strconv.Itoa(lib.version))
		if r.URL.Path == "/deleted" {
			keys := []string{}
			for key, version := range lib.erased {
				if version > since {
					keys = append(keys, key)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": keys, "collections": []string{}})
			return
		}
		withTrash := r.URL.Query().Get("includeTrashed") == "1"
		if withTrash && (r.URL.Path != "/items" || since == 0) {
			t.Errorf("includeTrashed sent on %s; want it on incremental item windows only", r.URL.RequestURI())
		}
		rows := []map[string]any{}
		for key, item := range lib.items {
			if item.version <= since || (item.trashed && !withTrash) {
				continue
			}
			data := map[string]any{"key": key}
			if item.trashed {
				data["deleted"] = 1
			}
			rows = append(rows, map[string]any{"key": key, "version": item.version, "data": data})
		}
		_ = json.NewEncoder(w).Encode(rows)
	}))
	t.Cleanup(srv.Close)
	return lib, srv.URL
}

func TestTailReportsTrashRestoreAndErase(t *testing.T) {
	lib, url := newTailTrashLibrary(t)
	c := tailTestClient(url)
	db := tailTestStore(t)
	poll := func() []map[string]any {
		t.Helper()
		var out bytes.Buffer
		if _, err := emitChangesWithHook(context.Background(), c, db, "items", "/items", DeliverSink{Scheme: "stdout"}, &out, nil); err != nil {
			t.Fatalf("poll: %v", err)
		}
		return ndjsonEvents(t, out.String())
	}
	expect := func(step, event, key string) map[string]any {
		t.Helper()
		events := poll()
		if len(events) != 1 || events[0]["event"] != event || events[0]["key"] != key {
			t.Fatalf("%s: events = %v, want one %s of %s", step, events, event, key)
		}
		return events[0]
	}

	lib.set("OLDTRASH", true)
	lib.set("LIVEITEM", false)
	expect("baseline", "upsert", "LIVEITEM")

	lib.set("LIVEITEM", true)
	got := expect("trash", "trash", "LIVEITEM")
	if got["resource"] != "items" || got["version"] != float64(lib.version) || got["timestamp"] == nil {
		t.Errorf("trash event = %v, want the fields of an upsert", got)
	}
	if data, _ := got["data"].(map[string]any); data["key"] != "LIVEITEM" {
		t.Errorf("trash event data = %v, want the item object", got["data"])
	}
	if events := poll(); len(events) != 0 {
		t.Fatalf("poll without changes emitted %v", events)
	}

	lib.set("LIVEITEM", false)
	expect("restore", "upsert", "LIVEITEM")

	lib.erase("LIVEITEM")
	lib.set("LIVEITEM", false)
	expect("erase and recreate before the poll", "upsert", "LIVEITEM")

	lib.set("LIVEITEM", true)
	expect("second trash", "trash", "LIVEITEM")
	lib.erase("LIVEITEM")
	expect("erase", "delete", "LIVEITEM")

	// A library version that went back starts a new baseline: live items only.
	lib.version = 0
	lib.items, lib.erased = map[string]tailTrashItem{}, map[string]int{}
	lib.set("OLDTRASH", true)
	lib.set("NEWLIVE1", false)
	expect("version went back", "upsert", "NEWLIVE1")
}

func TestTailDeletionFeedAheadOfListing(t *testing.T) {
	// Both keys exist at 11. A was erased at 10 and restored at 11.
	// B is erased at 12, between the listing and the first /deleted.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		since := r.URL.Query().Get("since")
		w.Header().Set("Last-Modified-Version", "12")
		switch {
		case r.URL.Path == "/deleted" && since == "9":
			_, _ = w.Write([]byte(`{"items":["A","B"]}`))
		case r.URL.Path == "/deleted" && since == "11":
			_, _ = w.Write([]byte(`{"items":["B"]}`))
		case since == "9":
			w.Header().Set("Last-Modified-Version", "11")
			_, _ = w.Write([]byte(`[{"key":"A","version":11},{"key":"B","version":11}]`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()
	db := tailTestStore(t)
	if err := db.SaveLibraryVersion("tail:items", srv.URL, 9); err != nil {
		t.Fatal(err)
	}
	c := tailTestClient(srv.URL)
	var out bytes.Buffer
	for range 2 {
		if _, err := emitChangesWithHook(t.Context(), c, db, "items", "/items", DeliverSink{Scheme: "stdout"}, &out, nil); err != nil {
			t.Fatal(err)
		}
	}
	var events []string
	for _, event := range ndjsonEvents(t, out.String()) {
		events = append(events, event["event"].(string)+" "+event["key"].(string))
	}
	if !reflect.DeepEqual(events, []string{"upsert A", "upsert B", "delete B"}) {
		t.Fatalf("events = %v; want A kept and B deleted once", events)
	}
}

// Only item windows ask for the trash; the stub rejects it anywhere else.
func TestTailCollectionsDoNotAskForTrash(t *testing.T) {
	lib, url := newTailTrashLibrary(t)
	lib.set("COLL0001", false)
	db := tailTestStore(t)
	if err := db.SaveLibraryVersion("tail:collections", url, 1); err != nil {
		t.Fatal(err)
	}
	lib.set("COLL0001", false)
	var out bytes.Buffer
	if _, err := emitChangesWithHook(context.Background(), tailTestClient(url), db, "collections", "/collections", DeliverSink{Scheme: "stdout"}, &out, nil); err != nil {
		t.Fatal(err)
	}
	if events := ndjsonEvents(t, out.String()); len(events) != 1 || events[0]["event"] != "upsert" {
		t.Fatalf("events = %v, want one upsert", events)
	}
}

// An upsert still owed to a failed workflow must not outlive the trash action:
// the retried batch names the item as trashed only.
func TestTailWorkflowReceivesTrashedKeys(t *testing.T) {
	lib, url := newTailTrashLibrary(t)
	lib.version = 6
	db := tailTestStore(t)
	if err := db.SaveLibraryVersion("tail:items", url, 6); err != nil {
		t.Fatal(err)
	}
	var got []tailChangeBatch
	hook := tailTestHook(t, func(batch tailChangeBatch) error {
		got = append(got, batch)
		if len(got) == 1 {
			return errors.New("workflow failed")
		}
		return nil
	})
	poll := func() error {
		_, err := emitChangesWithHook(context.Background(), tailTestClient(url), db, "items", "/items", DeliverSink{Scheme: "stdout"}, &bytes.Buffer{}, hook)
		return err
	}
	lib.set("ITEM0001", false)
	if err := poll(); err == nil {
		t.Fatal("want the workflow failure")
	}
	lib.set("ITEM0001", true)
	if err := poll(); err != nil {
		t.Fatalf("second poll: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("workflow ran %d times, want 2", len(got))
	}
	trigger, skip := tailWorkflowTrigger("items", got[1])
	if skip != "" || !reflect.DeepEqual(trigger.TrashKeys, []string{"ITEM0001"}) || len(trigger.UpsertKeys) != 0 || len(trigger.DeleteKeys) != 0 {
		t.Fatalf("trigger = %+v, skip %q; want ITEM0001 in trash_keys only", trigger, skip)
	}
}

// The item can be erased between the reads of /items and /deleted.
func TestWorkflowTriggerDeleteWinsOverTrash(t *testing.T) {
	trigger, err := newWorkflowRunTrigger("tail", "items", []workflowRunTriggerEvent{
		{Event: "trash", Resource: "items", Key: "GONE0001"},
		{Event: "trash", Resource: "items", Key: "TRASH001"},
		{Event: "delete", Resource: "items", Key: "GONE0001"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(trigger.TrashKeys, []string{"TRASH001"}) || !reflect.DeepEqual(trigger.DeleteKeys, []string{"GONE0001"}) {
		t.Fatalf("trigger = %+v, want TRASH001 trashed and GONE0001 deleted", trigger)
	}
}
