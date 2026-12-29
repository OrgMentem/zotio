// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"testing"

	"zotio/internal/mutation"
)

// Restoring a live item must not journal an applied restore: `journal undo`
// inverts it and trashes the item.
func TestItemsRestoreOfLiveItemIsNoOp(t *testing.T) {
	p := newMultiPlane(t, map[string]*multiPlaneItem{"ITEMKEY2": {version: 11}, "DEADAAA2": {version: 12, deleted: true}})
	withJournal(t)
	env, err := runKeyed(t, newItemsRestoreCmd(&rootFlags{asJSON: true, yes: true, maxChanges: -1}), "", "ITEMKEY2", "DEADAAA2")
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if env.Result == nil || len(env.Result.Items) != 2 {
		t.Fatalf("result = %+v, want two items", env.Result)
	}
	live := env.Result.Items[0]
	reason, _ := live.Reason.(map[string]any)
	if live.Status != "no_op" || reason["code"] != "not_trashed" {
		t.Fatalf("live item = %+v, want no_op not_trashed", live)
	}
	if env.Result.Items[1].Status != "applied" || p.writeCount() != 1 || p.writes[0].key != "DEADAAA2" {
		t.Fatalf("result = %+v, writes = %+v; want only the trashed item restored", env.Result, p.writes)
	}
	entries, err := mutation.ListEntries(helpersTestJournalDir(t))
	if err != nil || len(entries) != 1 {
		t.Fatalf("journal = %d entries, err %v", len(entries), err)
	}
	inverse, _ := mutation.InverseOps(entries[0])
	for _, op := range inverse {
		if op.Key == "ITEMKEY2" {
			t.Fatalf("undo would act on the live item: %+v", op)
		}
	}
}

func TestItemTrashStateShapes(t *testing.T) {
	for body, want := range map[string]struct{ trashed, readable bool }{
		`{"data":{"deleted":1}}`:       {true, true},
		`{"data":{"deleted":true}}`:    {true, true},
		`{"data":{"deleted":"1"}}`:     {true, true},
		`{"data":{"deleted":"2"}}`:     {true, true},
		`{"data":{"deleted":"tRuE"}}`:  {true, true},
		`{"data":{"deleted":"0"}}`:     {false, true},
		`{"data":{"deleted":"false"}}`: {false, true},
		`{"data":{"deleted":""}}`:      {false, true},
		`{"data":{"deleted":"maybe"}}`: {false, false},
		`{"data":{"deleted":0}}`:       {false, true},
		`{"data":{"deleted":false}}`:   {false, true},
		`{"data":{}}`:                  {false, true},
		`{"data":{"deleted":{}}}`:      {false, false},
		`{}`:                           {false, false},
		`not json`:                     {false, false},
	} {
		trashed, readable := itemTrashState([]byte(body))
		if trashed != want.trashed || readable != want.readable {
			t.Errorf("%s = %v/%v, want %v/%v", body, trashed, readable, want.trashed, want.readable)
		}
	}
}
