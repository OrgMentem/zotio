// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Reconcile locally-applied writes against the read plane during sync.
//
// zotio reads from the Zotero local desktop API and routes writes to
// api.zotero.org. Write-through (write_through.go) replays an applied write onto
// the mirror so the next local read is correct, but `sync` pulls from the read
// plane — which only learns about the write when Zotero itself syncs down. Left
// alone, sync re-applied the pre-write copy over the mirror and silently rolled
// the write back for every later read.
//
// A pending-write marker records what was applied. On each sync the recorded
// changes are re-applied on top of the incoming row, so the read plane's own
// edits land AND the local write survives. When re-applying is a no-op the read
// plane has caught up, and the marker is dropped.
//
// A permanent delete is the same lag window with no field to replay: the key is
// gone on the write plane while the read plane still lists it. Its marker
// carries deleted=1 and the reconciliation DROPS the listed row instead of
// merging into it, so a sync inside the window cannot resurrect a purged item
// (ADR-0007). Confirmation is the mirror image of the field case: the read
// plane no longer listing the key is what proves the delete landed, and only a
// complete pass can establish that, so store.SweepMissing retires the marker.
// Confirmation is also ALL that retires it. A field marker holds a local guess
// and yields to the read plane after pendingWriteTTL; a deletion marker holds a
// fact the write plane already confirmed, so no clock may retire it — past the
// TTL zotio warns that the delete has not propagated and keeps suppressing.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"time"

	"zotio/internal/store"
)

// pendingWriteTTL bounds how long a FIELD-CHANGE marker can hold the mirror
// against the read plane. The gap it covers is normally seconds to minutes —
// however long Zotero takes to sync the write down. A field marker still
// outstanding after this long means the write never propagated (Zotero sync
// disabled, say) or that replaying it can never converge; either way upstream
// truth must win rather than the row staying pinned to a local copy
// indefinitely.
//
// For a DELETION marker the same clock is a diagnostic only, never a deadline.
// See checkPendingWriteAges.
const pendingWriteTTL = 7 * 24 * time.Hour

// checkPendingWriteAges does the two age-driven things a sync owes, for one
// resource, before it fetches anything: it retires field-change markers that
// have outlived pendingWriteTTL, storing the read plane's copy of each, and it
// reports deletion markers that have outlived it without retiring them.
//
// The asymmetry is the point. A field marker holds a local guess: replaying a
// recorded change is not guaranteed to converge, so past the TTL the read
// plane's copy is the better answer and the marker goes. A deletion marker
// holds a confirmed fact: it is written only after the write plane reported the
// delete applied, so the object IS gone. Retiring that on a clock would let
// elapsed time overrule the write plane and put a purged item back into offline
// reads and search — and it would do it in the exact situation the marker
// exists for, a desktop that has not synced. A warning does not undo a ghost.
// So a deletion marker retires on confirmation alone (store.SweepMissing), and
// past the TTL all that changes is that zotio starts saying the delete has not
// propagated.
//
// Neither half can live in reconcilePendingWrites, which only ever inspects
// keys a fetched page contains. The row a marker guards is precisely the row
// the read plane is not reporting yet, and a sync with nothing to report
// returns an empty page that breaks out of the paging loop before the
// reconciliation runs at all — the common case on a quiet installation.
//
// This retires; it never confirms. Absence from a pass is not evidence that the
// write landed, so store.SweepMissing keeps sole ownership of confirmation
// behind its complete-pass precondition.
func checkPendingWriteAges(ctx context.Context, c syncHTTPClient, db *store.Store, resource string) {
	cutoff := time.Now().Add(-pendingWriteTTL)
	itemResource := itemLifecycleSibling(resource) != ""
	if done, _ := ctx.Value(itemExpiryDoneKey{}).(bool); !done || !itemResource {
		retireExpiredWrites(ctx, c, db, resource)
	}
	if ctx.Err() != nil {
		return
	}
	stale, err := db.UnconfirmedDeletions(ctx, resource, cutoff)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not check unconfirmed deletions for %s: %s\n", resource, sanitizeErrorForTerminal(err.Error()))
		return
	}
	for _, id := range stale {
		fmt.Fprintf(os.Stderr,
			"warning: %s/%s was permanently deleted more than %s ago and zotero.org confirmed it, but the read plane still lists it; the mirror keeps suppressing the row. Check that the Zotero desktop is running and syncing.\n",
			resource, id, pendingWriteTTL)
	}
}

// itemExpiryDoneKey marks a run that retired the item markers before it started
// its workers. Expiry replaces both item states from one read, so it must not
// run beside a pass of the other state, which may hold a newer one.
type itemExpiryDoneKey struct{}

// retireExpiredWrites expires one resource's field markers and reports them.
func retireExpiredWrites(ctx context.Context, c syncHTTPClient, db *store.Store, resource string) {
	expired, err := expirePendingWrites(ctx, c, db, resource, time.Now().Add(-pendingWriteTTL))
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not retire expired pending writes for %s: %s; kept them for the next sync\n", resource, sanitizeErrorForTerminal(err.Error()))
	}
	for _, id := range expired {
		fmt.Fprintf(os.Stderr,
			"warning: %s/%s still unconfirmed after %s; accepting the read plane's copy. Check that Zotero sync is enabled.\n",
			resource, id, pendingWriteTTL)
	}
}

// expirePendingWrites retires one resource's expired field markers together
// with a keyed read of their objects, since an unchanged object is in no
// incremental page. A failed read keeps every marker. An object the plane does
// not have only loses its marker: this is not evidence enough to reap it.
func expirePendingWrites(ctx context.Context, c syncHTTPClient, db *store.Store, resource string, cutoff time.Time) ([]string, error) {
	ids, err := db.ExpiredPendingWrites(ctx, resource, cutoff)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	var path, keyParam string
	var extra map[string]string
	switch resource {
	case "items", "items-trash":
		path, keyParam, extra = "/items", "itemKey", map[string]string{"includeTrashed": "1"}
	case "collections":
		path, keyParam = "/collections", "collectionKey"
	case "searches":
		path, keyParam = "/searches", "searchKey"
	}
	var copies []store.MirrorRow
	if path != "" {
		found, err := readByKey(ctx, c, path, keyParam, extra, ids, 0)
		if err != nil {
			return nil, err
		}
		for id, raw := range found {
			row := store.MirrorRow{ResourceType: resource, ID: id, Data: raw}
			if extra != nil {
				row.ResourceType = "items"
				if planeItemTrashed(raw) {
					row.ResourceType = "items-trash"
				}
			}
			copies = append(copies, row)
		}
	}
	var expired []string
	err = trackSyncRowChanges(ctx, db, func() []syncRowRef {
		refs := make([]syncRowRef, 0, len(copies))
		for _, row := range copies {
			refs = append(refs, syncRowRef{resource: row.ResourceType, id: row.ID})
		}
		return refs
	}, func(ctx context.Context) error {
		var err error
		expired, err = db.ExpirePendingWrites(ctx, resource, cutoff, ids, copies)
		return err
	})
	return expired, err
}

// reconcilePendingWrites merges unconfirmed local writes into a page of rows
// pulled from the read plane, returning the rows to store and how many markers
// are still outstanding after this page. A row whose key carries a deletion
// marker is dropped from the returned page, so it is never stored.
//
// A pending-marker lookup failure is fatal to the page (finding
// zotio-331e9da9181eaed3). The markers are what stop a sync inside the
// read-plane lag window from re-inserting a purged item or rolling back a
// confirmed field write; accepting the raw read-plane page without checking
// suppression stores a ghost the next passes never remove. Callers propagate
// the error so the checkpoint stays retryable.
func reconcilePendingWrites(ctx context.Context, db *store.Store, resource string, items []json.RawMessage) ([]json.RawMessage, int, error) {
	pending, err := db.PendingWritesContext(ctx, resource)
	if err != nil {
		return nil, 0, fmt.Errorf("reading pending writes for %s: %w", resource, err)
	}
	if len(pending) == 0 {
		return items, 0, nil
	}

	stillPending := 0
	dropped := 0
	// merged aliases items until a row actually changes, so an unaffected page
	// is stored without reallocation.
	merged := items
	copied := false
	ensureCopy := func() {
		if copied {
			return
		}
		merged = make([]json.RawMessage, len(items))
		copy(merged, items)
		copied = true
	}
	for i, raw := range items {
		id := pendingWriteID(resource, raw)
		if id == "" {
			continue
		}
		mark, ok := pending[id]
		if !ok {
			continue
		}
		if mark.Deleted {
			if from := store.CascadedFrom(mark.Changes); from != "" && movedFrom(raw, from) {
				// Only the cascade said this key was gone, through a link
				// the plane shows it no longer has.
				if err := db.ReviveMovedItem(ctx, id); err != nil {
					return nil, 0, fmt.Errorf("reviving moved %s/%s: %w", resource, id, err)
				}
				continue
			}
			// The object is gone on the write plane and the read plane has not
			// caught up. Storing this row would resurrect it. nil marks the
			// slot for compaction below; a decoded JSON array element is never
			// nil, so the sentinel cannot collide with a row.
			//
			// No TTL check here, and none anywhere for a deletion marker: it
			// records a delete the write plane already confirmed, so age is
			// never a reason to store the row. The marker goes when a
			// total-observation pass stops listing the key, and only then.
			ensureCopy()
			merged[i] = nil
			dropped++
			stillPending++
			continue
		}
		replayed, changed, ok := replayPendingChanges(raw, mark.Changes)
		if !ok || !changed {
			// The plane confirms the change, or there is nothing safe to
			// replay. Do not pin the row to a local copy in either case.
			if err := db.ClearPendingWrite(ctx, resource, id); err != nil {
				if ctx.Err() != nil {
					return nil, 0, err
				}
				fmt.Fprintf(os.Stderr, "warning: could not clear pending write for %s: %v\n", id, err)
			}
			continue
		}
		ensureCopy()
		merged[i] = replayed
		stillPending++
	}
	if dropped > 0 {
		kept := make([]json.RawMessage, 0, len(merged)-dropped)
		for _, raw := range merged {
			if raw != nil {
				kept = append(kept, raw)
			}
		}
		merged = kept
	}
	return merged, stillPending, nil
}

// movedFrom reports whether a plane row places its item somewhere other than
// under parent, the top level included. A lagging plane still shows the old
// parent and does not count.
func movedFrom(raw json.RawMessage, parent string) bool {
	var item struct {
		Data map[string]any `json:"data"`
	}
	if json.Unmarshal(raw, &item) != nil || item.Data == nil {
		return false
	}
	return stringFromMap(item.Data, "parentItem") != parent
}

// replayPendingChanges re-applies recorded changes to a row from the read plane.
// changed reports whether the row lacked the write; ok=false means the changes
// could not be replayed and the caller should not merge.
func replayPendingChanges(raw json.RawMessage, encoded []byte) (json.RawMessage, bool, bool) {
	var changes []pendingChange
	if err := json.Unmarshal(encoded, &changes); err != nil || len(changes) == 0 {
		return nil, false, false
	}
	var item map[string]any
	if err := json.Unmarshal(raw, &item); err != nil {
		return nil, false, false
	}
	data, ok := item["data"].(map[string]any)
	if !ok {
		return nil, false, false
	}
	before, err := json.Marshal(data)
	if err != nil {
		return nil, false, false
	}
	for _, change := range changes {
		if pendingScalarMovedOn(data, change) || pendingListSettled(data, change) {
			continue
		}
		if !applyChangeToItemData(data, change.Change) {
			return nil, false, false
		}
	}
	after, err := json.Marshal(data)
	if err != nil {
		return nil, false, false
	}
	if bytes.Equal(before, after) {
		return raw, false, true
	}
	item["data"] = data
	replayed, err := json.Marshal(item)
	if err != nil {
		return nil, false, false
	}
	return replayed, true, true
}

// pendingScalarMovedOn reports a recorded scalar write the read plane has been
// overtaken on: the field shows neither the value written nor any value the
// plane could show while it lags (change.Was). Someone else changed the field
// after this write, so replaying it would overrule that newer edit in the
// mirror, and, because the plane keeps reporting the newer value, would pin the
// marker open until the TTL. An entry with no Was list predates the annotation
// and always replays.
func pendingScalarMovedOn(data map[string]any, change pendingChange) bool {
	written, ok := isMirrorScalarChange(change.Change)
	if !ok || len(change.Was) == 0 {
		return false
	}
	live := stringFromMap(data, change.Field)
	return live != written && !slices.Contains(change.Was, live)
}

// pendingListSettled is the same rule for a replaced tag or collection list, and
// also reports a list that already equals the written one in another order. An
// entry with no Was list replays over any other state.
func pendingListSettled(data map[string]any, change pendingChange) bool {
	list := pendingListOf(change.Field)
	if list == "" {
		return false
	}
	written, okWritten := pendingListState(change.Field, change.Add)
	live, okLive := pendingListState(change.Field, data[list])
	if !okWritten || !okLive {
		return false
	}
	return live == written || len(change.Was) > 0 && !slices.Contains(change.Was, live)
}

// pendingWriteID resolves the row key the same way the store does, so a marker
// recorded under one key is always matched against the same row.
func pendingWriteID(resource string, raw json.RawMessage) string {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	return extractID(resource, obj)
}
