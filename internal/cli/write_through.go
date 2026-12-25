// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// After a write succeeds on the write plane -- api.zotero.org for a Web write,
// the desktop connector for a connector create -- write-through replays the
// just-applied changes onto the local SQLite mirror so `--data-source local`
// reads-your-own-writes WITHOUT a `sync`, and surfaces the resulting item state
// in the mutation envelope so agents need no follow-up read. Best-effort: changes
// it can't confidently replay (merges, bulk adds) are left for the next `sync`
// to reconcile authoritatively.

package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"zotio/internal/mutation"
	"zotio/internal/store"
)

// mirrorWriteThrough, when non-nil, updates the local mirror from applied writes.
// Set only on the real Execute() path so unit tests driving runMutation directly
// don't touch the filesystem (mirrors the journal-recorder pattern).
var mirrorWriteThrough func(env *mutation.Envelope)

// queryRawForRestore is a test seam to inject query failures for the restore
// path. When nil, restore uses qs.QueryRaw directly. Tests may set it to
// return an error for the live-row existence check to exercise Defect C's
// error path without breaking the preceding trash-row read.
var queryRawForRestore func(qs localQueryStore, query string, args ...any) ([]map[string]any, error)

func queryRaw(qs localQueryStore, query string, args ...any) ([]map[string]any, error) {
	if queryRawForRestore != nil {
		return queryRawForRestore(qs, query, args...)
	}
	return qs.QueryRaw(query, args...)
}

// applyMirrorWriteThrough replays each applied operation's changes onto the
// cached mirror item and records the post-write state on the result item. The
// replayed item intentionally omits version fields because Zotero's advanced
// Last-Modified-Version is not threaded through mutation.ResultItem.
func applyMirrorWriteThrough(env *mutation.Envelope) {
	if env == nil || env.Result == nil {
		return
	}
	changesByOp := make(map[string][]mutation.Change, len(env.Plan.Operations))
	effectiveByOp := make(map[string]func() []mutation.Change)
	reconcilesByOp := make(map[string]bool)
	for _, op := range env.Plan.Operations {
		changesByOp[op.ID] = op.Changes
		reconcilesByOp[op.ID] = op.Reconciles
		if op.Effective != nil {
			effectiveByOp[op.ID] = op.Effective
		}
	}
	kindByOp := make(map[string]string, len(env.Plan.Operations))
	for _, op := range env.Plan.Operations {
		kindByOp[op.ID] = op.Kind
	}

	db, err := openExistingStoreForWrite(context.Background(), "zotio")
	if err != nil {
		// Distinguish a real mirror open failure from db==nil (not synced yet)
		// and surface the degraded local-cache update.
		warnMirrorOpenFailed(env, err)
		return
	}
	if db == nil {
		// A delete on a never-synced install cannot leave a deletion marker, so
		// the first sync can store the row the read plane still lists.
		// Deliberately not fixed by creating the store here: a command that
		// removes something must not have "and now you have a local mirror" as a
		// side effect (ADR-0007).
		// The desktop itself erased a local-route delete, so no sync lists it.
		if !env.LocalPlane && envHasAppliedPermanentDelete(env) {
			fmt.Fprintln(os.Stderr, "notice: this machine has no local mirror yet, so the permanent delete could not be recorded locally; the first `zotio sync` may still list the deleted item(s), and `zotio sync --full` clears them")
		}
		return // not synced yet — nothing to update; next sync establishes the mirror
	}
	defer db.Close()
	qs := localQueryStore{db}

	singleWrite := env.Result.Summary.Applied == 1
	// Keys whose marker a reconciling op of this envelope already replaced.
	reconciled := make(map[string]bool)
	pending := map[string]store.PendingWrite{}
	if env.LocalPlane {
		if pending, err = db.PendingWrites("items"); err != nil {
			warnMirrorOpenFailed(env, err)
			return
		}
	}
	for i := range env.Result.Items {
		it := &env.Result.Items[i]
		if it.Status != "applied" || it.Key == "" {
			continue
		}
		// A marker holds the mirror against a read plane that lags. A local
		// write went to the read plane itself, so a new marker could only
		// overrule a later edit in Zotero. A marker an earlier Web API write
		// left must still learn the newer value, or it would replay the old one.
		_, marked := pending[it.Key]
		unmarked := env.LocalPlane && !marked
		// An op that skipped part of its plan (an undo leaves alone what the
		// live item no longer holds) replays and records only what it wrote.
		// Replaying the plan would overwrite a later edit in the mirror and
		// pin it there with a pending-write marker.
		if effective := effectiveByOp[it.OpID]; effective != nil {
			if landed := effective(); landed != nil {
				changesByOp[it.OpID] = landed
			}
		}
		// Trash, restore and permanent delete change an item's EXISTENCE or its
		// trash membership rather than a replayable field, so applyChangeToItemData
		// cannot express them and the generic replay below bails out. Handled here
		// instead: without this, `items trash` could not see what `items delete`
		// had just trashed, and a permanent delete left a row that offline reads
		// still served and every count still included.
		// Undoing a trash is a restore and undoing a restore is a trash, so the
		// undo kinds replay through the same mirror cases.
		switch undoKindToMirrorKind(kindByOp[it.OpID]) {
		case "item_create", "import_create":
			// A create has no cached row to replay onto, so the generic path
			// below bails out and the item stayed invisible to
			// `--data-source local` until the next sync (dev/roadmap.md Phase 8).
			// The op already carries the body that was sent and the engine has
			// adopted the key the write plane confirmed, which is everything a
			// row needs.
			if item, ok := mirrorCreatedItem(db, it.Key, changesByOp[it.OpID], unmarked); ok && singleWrite {
				it.Item = item
			}
			continue
		case "item_delete":
			if env.LocalPlane {
				reapErasedItem(db, it.Key)
			} else {
				reapMirroredItem(db, it.Key)
			}
			continue
		case "item_trash":
			mirrorTrashedItem(db, qs, it.Key)
			continue
		case "item_restore":
			// Restore reverses a trash. When the item was synced from
			// `items-trash` with a higher version than `items`,
			// reconcileItemLifecycleTx has already deleted the live row, so the
			// local mirror looks like the item is gone. The cloud PATCH
			// succeeded, so reconstruct the live row from the cached trash
			// payload when the live row is absent; otherwise the trash-row
			// removal is sufficient and we avoid overwriting a possibly newer
			// live row with stale data.
			trashRows, err := queryRaw(qs, "SELECT data FROM resources WHERE resource_type='items-trash' AND id=?", it.Key)
			if err != nil {
				warnMirrorUpdateFailed(it.Key, err)
				// Best-effort: still try to reap a possibly stale trash row.
				if rerr := db.ReapResource("items-trash", it.Key); rerr != nil {
					warnMirrorUpdateFailed(it.Key, rerr)
				}
				continue
			}
			if len(trashRows) == 0 {
				// Never synced / already reaped: don't silently leave both tables
				// empty. Warn explicitly so the user knows the local mirror is
				// stale and a sync is needed.
				warnMirrorUpdateFailed(it.Key, fmt.Errorf("no cached trash row for %s: local mirror is stale; next sync will reconcile", it.Key))
				if rerr := db.ReapResource("items-trash", it.Key); rerr != nil {
					warnMirrorUpdateFailed(it.Key, rerr)
				}
				continue
			}
			raw := json.RawMessage(sqlStringValue(trashRows[0]["data"]))
			var item map[string]any
			if err := json.Unmarshal([]byte(raw), &item); err != nil {
				warnMirrorUpdateFailed(it.Key, err)
				if rerr := db.ReapResource("items-trash", it.Key); rerr != nil {
					warnMirrorUpdateFailed(it.Key, rerr)
				}
				continue
			}
			// Clear the deleted marker — may appear top-level or under data.
			delete(item, "deleted")
			if data, ok := item["data"].(map[string]any); ok {
				delete(data, "deleted")
			}
			// Drop stale version metadata the same way normal write-through does;
			// the advanced Web version is not available here.
			dropStaleItemVersion(item)
			// Only reinstate when the live row is missing (sync-reconciled
			// case). When mirrorTrashedItem copied the item into trash without
			// deleting the live row, that row may be newer than the trashed
			// copy; blindly UpsertKeyed would overwrite it with stale data.
			// Check first so the common write-through trash path stays a
			// no-op apart from dropping the trash row.
			liveRows, err := queryRaw(qs, "SELECT id FROM resources WHERE resource_type='items' AND id=?", it.Key)
			if err != nil {
				warnMirrorUpdateFailed(it.Key, err)
				// Do NOT reap trash on live-row query error. The query never
				// established whether a live row exists; reaping would leave
				// neither table when live is absent — the exact
				// read-your-writes violation a13b50b fixed, reintroduced on
				// the error path. Retaining trash is recoverable by sync;
				// losing both rows makes the item invisible locally.
				continue
			}
			if len(liveRows) == 0 {
				restored, err := json.Marshal(item)
				if err != nil {
					warnMirrorUpdateFailed(it.Key, err)
					continue
				}
				if err := db.RestoreMirroredItem(it.Key, restored); err != nil {
					warnMirrorUpdateFailed(it.Key, err)
					continue
				}
				// Defect A: cached trash payload may be stale if the item
				// was edited on the server while trashed. item_restore's
				// Apply returns nil (no post-write payload from the write
				// plane is reachable here), so the mirror may hold pre-trash
				// field values. Emit an explicit degraded-cache warning
				// rather than silently claiming the mirror was updated.
				warnMirrorUpdateFailed(it.Key, fmt.Errorf("restored %s from cached trash payload; mirror may hold pre-trash field values pending sync; next sync will reconcile", it.Key))
				continue
			}
			if err := db.ReapResource("items-trash", it.Key); err != nil {
				warnMirrorUpdateFailed(it.Key, err)
			}
			continue
		}
		item, ok, err := replayItemChanges(qs, it.Key, changesByOp[it.OpID])
		if err != nil {
			warnMirrorUpdateFailed(it.Key, err)
			continue
		}
		if !ok {
			continue // unsupported change shape — leave for sync to reconcile
		}
		// Avoid surfacing or caching stale pre-write Zotero versions; the Web
		// API's advanced version is not available here.
		dropStaleItemVersion(item)
		raw, err := json.Marshal(item)
		if err != nil {
			warnMirrorUpdateFailed(it.Key, err)
			continue
		}
		// The read plane (local desktop API) does not know about this write until
		// Zotero syncs it down from zotero.org. Without a marker the next `sync`
		// re-applies the pre-write copy and rolls the mirror back. Row and marker
		// commit in one transaction, so a crash between them cannot strand the
		// confirmed write without its suppression (finding zotio-f570e9ac7c877d14).
		// Only the first reconciling op on an item replaces its marker: the
		// later ones add to it, or the earlier reversals would lose protection.
		reconciles := reconcilesByOp[it.OpID] && !reconciled[it.Key]
		recorded := changesByOp[it.OpID]
		if unmarked {
			recorded = nil
		}
		if err := recordMirroredWrite(db, it.Key, raw, recorded, reconciles); err != nil {
			warnMirrorUpdateFailed(it.Key, err)
			continue
		}
		if reconciles && len(changesByOp[it.OpID]) > 0 {
			reconciled[it.Key] = true
		}
		// Read-your-writes: return the post-write state so a targeted write needs
		// no follow-up read. Suppressed for a batch — a 53-group tag merge emitted
		// the full item JSON per op, megabytes of payload the caller already has,
		// and it only needs the keys.
		if singleWrite {
			it.Item = item
		}
	}
}

// mirrorCreatedItem writes the row for an item this run just created, so a
// `--data-source local` read sees it without waiting for a sync. It returns the
// stored item object and whether a row was written.
//
// The payload is the item body the create actually sent, carried on the op's
// "item" change (itemsCreatePreflightOps, runSingleItemCreate), plus the key the
// write plane confirmed. Both create routes record that same change, so the
// mirrored row does not depend on which route ran.
//
// The row deliberately carries NO version. Zotero assigns one this process never
// sees, and upsertGenericResourceTx's version-monotonic guard accepts any
// incoming row over a version-less one -- so the first sync that lists the item
// replaces this row with the server's authoritative copy. That is the same
// property Store.ClearResourceVersionsContext relies on, and the reason
// dropStaleItemVersion strips the version from every other replayed row.
// dateAdded, dateModified and meta are server-assigned; they stay absent rather
// than being fabricated from this machine's clock, so a local read reports what
// was created and nothing zotio cannot know.
func mirrorCreatedItem(db *store.Store, key string, changes []mutation.Change, unmarked bool) (map[string]any, bool) {
	data, ok := createdItemData(changes)
	if !ok {
		return nil, false // no recorded body — the next sync reconciles the create
	}
	data["key"] = key
	item := map[string]any{"key": key, "data": data}
	raw, err := json.Marshal(item)
	if err != nil {
		warnMirrorUpdateFailed(key, err)
		return nil, false
	}
	// A deletion marker for this key would make reconcilePendingWrites drop the
	// row from every synced page for as long as the marker stands, suppressing
	// an object that now exists. Nothing retires a deletion marker on a clock —
	// only a total-observation pass that stops listing the key does (ADR-0007) —
	// so without this the suppression would outlast the create indefinitely on
	// an installation that never runs a full sync. A create the write plane
	// confirmed under the key is strictly newer evidence than a marker saying
	// the key is gone, so the marker is retired here. Zotero mints item keys and
	// does not reuse them, so no real create can land on a purged key; the two
	// DELETEs are cheap and the failure they rule out — an item that silently
	// never mirrors — is invisible to the user until it is chased down.
	//
	// Marker retirement, row publication and the create's own pending-write
	// marker commit in one transaction (finding zotio-f570e9ac7c877d14), so a
	// crash between them cannot strand half of the three.
	var encoded []byte
	if len(changes) > 0 && !unmarked {
		var merr error
		encoded, merr = json.Marshal(changes)
		if merr != nil {
			warnMirrorUpdateFailed(key, fmt.Errorf("encoding pending write: %w", merr))
			return nil, false
		}
	}
	if err := db.CreateMirroredItem(key, raw, encoded); err != nil {
		warnMirrorUpdateFailed(key, err)
		return nil, false
	}
	return item, true
}

// recordMirroredWrite commits one replayed mirror row and its pending-write
// marker in a single store transaction, so a crash between the row and the
// marker cannot leave a confirmed write unsuppressed (finding
// zotio-f570e9ac7c877d14). The next sync would otherwise read the still-stale
// read plane over the just-written row and roll the confirmed write back
// until Zotero syncs it down. A local-transaction failure warns without
// failing the already-successful cloud write.
//
// The marker accumulates across writes to one item, later changes superseding
// the earlier entries they overrule. reconciles marks a write computed against
// the live item (a journal undo): its changes become the whole marker.
func recordMirroredWrite(db *store.Store, key string, raw json.RawMessage, changes []mutation.Change, reconciles bool) error {
	if len(changes) == 0 {
		_, err := db.UpsertKeyed("items", []string{key}, []json.RawMessage{raw})
		return err
	}
	encoded, err := json.Marshal(pendingChangesWithWas(db, key, changes, reconciles))
	if err != nil {
		// Unreachable in practice — changes marshal by construction — but keep
		// the prior degraded state (row lands, marker missing) rather than
		// dropping a good row over bookkeeping.
		if _, uerr := db.UpsertKeyed("items", []string{key}, []json.RawMessage{raw}); uerr != nil {
			return uerr
		}
		fmt.Fprintf(os.Stderr, "warning: could not record pending write for %s: %v\n", key, err)
		return nil
	}
	if reconciles {
		return db.ReconcileMirroredWrite("items", key, raw, encoded)
	}
	return db.UpsertMirroredWrite("items", key, raw, encoded)
}

// createdItemData copies the created item's body out of the op's changes. The
// copy is load-bearing: that map is the op's own recorded change, shared with
// the rendered plan and the journal entry, and the mirrored row has to add its
// own "key" without editing either.
//
// Fail-closed on anything that is not a Zotero item body. An "item" change does
// not always carry one: import file --via connector records a per-record
// descriptor ({file, via, record}) because the desktop translator, not zotio,
// produces the items. Mirroring that would store a row whose data has no Zotero
// fields at all, which offline reads and every mirror-derived count would then
// serve as an item. itemType is the discriminator because Zotero requires it on
// every item and the store indexes it ($.data.itemType); a body without one
// could not produce a usable row anyway, so it is skipped and the next sync
// reconciles the create as it did before.
func createdItemData(changes []mutation.Change) (map[string]any, bool) {
	for _, change := range changes {
		body, ok := change.Add.(map[string]any)
		if change.Field != "item" || !ok {
			continue
		}
		if itemType, ok := body["itemType"].(string); !ok || itemType == "" {
			return nil, false
		}
		data := make(map[string]any, len(body)+1)
		for field, value := range body {
			data[field] = value
		}
		return data, true
	}
	return nil, false
}

// reapMirroredItem removes an item the caller permanently deleted, from both the
// item mirror and the trash mirror. Nothing did this before, so a row survived
// its own object: offline reads served items that 404 on both planes, and every
// mirror-derived count included them.
//
// One store call, not two. Both lifecycle rows go in a single transaction under
// the store's write lock, so no reader observes the item gone from items while
// it is still in items-trash, and a failure cannot leave the trash row behind.
//
// The same transaction records a deletion marker per canonical resource, which
// is what stops the resurrection this reap used to leave open: the delete goes
// to api.zotero.org while sync reads the local desktop API, so until Zotero
// syncs the delete down the read plane keeps listing the item and any sync in
// that window re-inserted it. reconcilePendingWrites now drops a listed row
// whose key is marked deleted (ADR-0007).
func reapMirroredItem(db *store.Store, key string) {
	if err := db.ReapMirroredItem(key); err != nil {
		warnMirrorUpdateFailed(key, err)
	}
}

// reapErasedItem is reapMirroredItem for a delete that the desktop sync reads
// has applied. A deletion marker there would only hide an item that a later
// sync conflict restores, or one that had moved away in Zotero (ADR-0015).
func reapErasedItem(db *store.Store, key string) {
	if err := db.ReapErasedItem(key); err != nil {
		warnMirrorUpdateFailed(key, err)
	}
}

// reapPermanentDeleteNow is the per-op half of the permanent-delete write-through:
// it reaps the item the moment the delete landed, so a kill before the run ends
// cannot leave the purged item listed by offline reads. It is silent about a
// missing mirror and about failures: the final write-through repeats the reap
// and is the one that reports them once.
func reapPermanentDeleteNow(key string, localPlane bool) {
	db, err := openExistingStoreForWrite(context.Background(), "zotio")
	if err != nil || db == nil {
		return
	}
	defer db.Close()
	if localPlane {
		_ = db.ReapErasedItem(key)
		return
	}
	_ = db.ReapMirroredItem(key)
}

// writePlaneAbsence classifies what this machine's mirror knows about a key the
// write plane answers 404 for. That one status code covers three states, and
// they need three different reports.
//
// ADR-0007 reasoned about one direction of the plane lag: a write that landed
// on api.zotero.org and has not reached the desktop yet. This is the INVERSE
// window, which it did not cover. An item created through the desktop
// connector exists on the read plane, and in this mirror, while api.zotero.org
// has never heard of its key (~15-20s observed), so a delete routed to the Web
// API 404s for an item that is demonstrably alive. A repeated permanent delete
// 404s for the opposite reason: the key is gone there because an earlier run of
// this very command removed it.
type writePlaneAbsence int

const (
	// absenceUnknown: the mirror has nothing to say — no mirror file, no row,
	// no marker, or a mirror read that failed. The 404 stands on its own and is
	// reported as it always was.
	absenceUnknown writePlaneAbsence = iota
	// absencePurgedHere: a deletion marker exists, so THIS installation already
	// applied a permanent delete for the key against the write plane — a marker
	// is written only after that plane reported the delete applied (ADR-0007).
	// The 404 is that delete seen a second time, and the mirror is already in
	// the purged state, so the honest report is an idempotent no-op.
	absencePurgedHere
	// absenceMirroredOnly: a canonical row exists and carries no deletion
	// marker, so the key is live on the read plane and absent from the write
	// plane. Either it has not propagated up yet, or the mirror row is stale;
	// both are failures, and both leave the mirror untouched.
	absenceMirroredOnly
)

// classifyWritePlaneAbsence reads the mirror for one key's absence evidence.
//
// It runs only where write-through itself runs: mirrorWriteThrough is installed
// by the production entry points (root.go, cmd/zotio-mcp) and left nil by unit
// tests that drive commands without a mirror. That gate is the rule, not a test
// convenience — the classification exists to keep the reported status and the
// mirror in agreement, so where no mirror is being maintained there is nothing
// to agree with and the plain 404 is the whole truth.
//
// Every failure answers absenceUnknown. A mirror this path cannot read is not
// evidence, and a permanent delete must never soften a 404 on a guess.
func classifyWritePlaneAbsence(key string) writePlaneAbsence {
	if mirrorWriteThrough == nil || key == "" {
		return absenceUnknown
	}
	db, err := openExistingStoreForWrite(context.Background(), "zotio")
	if err != nil || db == nil {
		return absenceUnknown
	}
	defer db.Close()
	// The marker outranks the row: a purge reaps both canonical rows in the
	// same transaction as it writes the markers, so the two states cannot be
	// confused, and asking about the marker first keeps a resurrected row from
	// masking a confirmed delete.
	for _, resource := range []string{"items", "items-trash"} {
		marked, err := db.PendingDeletion(resource, key)
		if err != nil {
			return absenceUnknown
		}
		if marked {
			return absencePurgedHere
		}
	}
	for _, resource := range []string{"items", "items-trash"} {
		if _, err := db.Get(resource, key); err == nil {
			return absenceMirroredOnly
		}
	}
	return absenceUnknown
}

// mirrorTrashedItem copies an item's mirrored row into the trash mirror, so
// `items trash` can see it before Zotero has synced the trash down.
//
// The write lands on api.zotero.org while reads go to the local desktop API,
// which does not report the trash for ~15s. That window is precisely when a
// caller runs `items trash` to confirm what it just did.
func mirrorTrashedItem(db *store.Store, qs localQueryStore, key string) {
	rows, err := qs.QueryRaw("SELECT data FROM resources WHERE resource_type='items' AND id=?", key)
	if err != nil {
		warnMirrorUpdateFailed(key, err)
		return
	}
	if len(rows) == 0 {
		return // not mirrored yet; the next sync establishes it
	}
	raw := json.RawMessage(sqlStringValue(rows[0]["data"]))
	// Deliberately does not reap the live row. In Zotero a trashed item still
	// exists in the library with deleted=1, so `items get` must keep resolving
	// it; only a permanent delete removes the row (see reapMirroredItem). The
	// store's reconcileItemLifecycleTx arbitrates which of items/items-trash
	// survives once a synced payload carries a newer version.
	if _, err := db.UpsertKeyed("items-trash", []string{key}, []json.RawMessage{raw}); err != nil {
		warnMirrorUpdateFailed(key, err)
	}
}

// replayItemChanges loads the cached mirror item, applies the changes to its
// inner data, and returns the full updated item object. ok=false when the item
// is not in the mirror or a change can't be confidently replayed. A create no
// longer reaches here: mirrorCreatedItem writes its row from the op's own body.
// Errors are reserved for real local-mirror failures/corruption that should be
// warned about without failing the already-successful cloud write.
func replayItemChanges(qs localQueryStore, key string, changes []mutation.Change) (map[string]any, bool, error) {
	if len(changes) == 0 {
		return nil, false, nil
	}
	rows, err := qs.QueryRaw("SELECT data FROM resources WHERE resource_type='items' AND id=?", key)
	if err != nil {
		return nil, false, err
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	var item map[string]any
	if err := json.Unmarshal([]byte(sqlStringValue(rows[0]["data"])), &item); err != nil {
		return nil, false, err
	}
	data, ok := item["data"].(map[string]any)
	if !ok {
		return nil, false, fmt.Errorf("cached item %s has no data object", key)
	}
	for _, c := range changes {
		if !applyChangeToItemData(data, c) {
			return nil, false, nil // unsupported (e.g. merge []string add, trash) — abort this item
		}
	}
	item["data"] = data
	return item, true, nil
}

// envHasAppliedPermanentDelete reports whether the run purged at least one item.
// It answers a yes/no question rather than returning the keys because the notice
// it gates is emitted once per run: a 50-item purge has one cause and one
// remedy, and 50 identical lines would bury the command's real output.
func envHasAppliedPermanentDelete(env *mutation.Envelope) bool {
	if env == nil || env.Result == nil {
		return false
	}
	purges := make(map[string]bool, len(env.Plan.Operations))
	for _, op := range env.Plan.Operations {
		if op.Kind == "item_delete" {
			purges[op.ID] = true
		}
	}
	for _, item := range env.Result.Items {
		if item.Status == "applied" && purges[item.OpID] {
			return true
		}
	}
	return false
}

func warnMirrorOpenFailed(env *mutation.Envelope, err error) {
	if env == nil || env.Result == nil {
		return
	}
	for _, it := range env.Result.Items {
		if it.Status == "applied" && it.Key != "" {
			warnMirrorUpdateFailed(it.Key, err)
		}
	}
}

func warnMirrorUpdateFailed(key string, err error) {
	fmt.Fprintf(os.Stderr, "warning: read-your-writes mirror update failed for %s: %v\n", key, err)
}

func dropStaleItemVersion(item map[string]any) {
	delete(item, "version")
	if data, ok := item["data"].(map[string]any); ok {
		delete(data, "version")
		delete(data, "dateModified")
	}
}

// mirrorReplayableFields is a conservative allowlist of Zotero item fields
// applyChangeToItemData will replay as a scalar set/clear onto the local
// mirror. It's derived from the fields this CLI's own write paths actually
// set directly: items_update.go's --title/--abstract-note/--extra flags,
// items_enrich.go's provenance and --missing-pdf url writes, and
// items_preprint_check_fix.go's DOI corrections -- not from the full,
// item-type-dependent Zotero schema (see schema_item-fields.go), which
// varies per itemType and isn't resolvable offline at replay time.
//
// Anything absent here -- including every producer-invented or mis-scoped
// field name -- is deliberately left unreplayed for the next `sync` to
// reconcile authoritatively. Keep this list narrow: a field missing from it
// just waits one sync cycle to catch up; a field wrongly present in it can
// silently corrupt the mirror, which agents then trust as confirmed
// post-write state (see it.Item in applyMirrorWriteThrough).
var mirrorReplayableFields = map[string]bool{
	"title":            true,
	"abstractNote":     true,
	"extra":            true,
	"DOI":              true,
	"url":              true,
	"date":             true,
	"shortTitle":       true,
	"language":         true,
	"rights":           true,
	"publicationTitle": true,
	"volume":           true,
	"issue":            true,
	"pages":            true,
	"series":           true,
	"place":            true,
	"publisher":        true,
	"ISBN":             true,
	"ISSN":             true,
	"callNumber":       true,
	"archive":          true,
	"archiveLocation":  true,
	"libraryCatalog":   true,
	"accessDate":       true,
}

// mirrorIdentityFields are bookkeeping/identity fields that must never be
// replayed onto the mirror even if some producer names them: they aren't
// user-editable content, and blindly overwriting them (e.g. "key",
// "version") would desync the mirror's own bookkeeping from the API rather
// than reflect the write. Checked explicitly, in addition to being absent
// from mirrorReplayableFields, so the rejection survives future edits to
// the allowlist above.
var mirrorIdentityFields = map[string]bool{
	"key":          true,
	"version":      true,
	"itemType":     true,
	"dateAdded":    true,
	"dateModified": true,
	"deleted":      true,
	"parentItem":   true,
	"relations":    true,
	"library":      true,
	"links":        true,
	"meta":         true,
}

// applyChangeToItemData forward-applies one change to an item's data map. It
// handles tag/collection membership (scalar values only), whole-list tag and
// collection replacements ("tags_set"/"collections_set" as sent by items
// update), creator display-name renames over the ordered creators array,
// removal of one recorded Extra line, and scalar field set/clear for a
// conservative, explicit allowlist of known Zotero item fields; anything else
// ("deleted"/trash, structural edits, unrecognized or identity field names)
// returns false so the caller skips write-through for that item and leaves it
// for the next `sync`.
func applyChangeToItemData(data map[string]any, c mutation.Change) bool {
	switch c.Field {
	case "tags":
		return applyTagChangeToData(data, c)
	case "collections":
		return applyCollectionChangeToData(data, c)
	case "tags_set":
		return applyTagsSetChangeToData(data, c)
	case "collections_set":
		return applyCollectionsSetChangeToData(data, c)
	case "creators":
		return applyCreatorRenameChangeToData(data, c)
	case extraLineField:
		return applyExtraLineChangeToData(data, c)
	default:
		// Fail-closed: replay only fields this CLI knows to be directly-settable
		// Zotero item fields (mirrorReplayableFields), and never identity or
		// bookkeeping fields even if a producer names them explicitly. A field
		// left out of the allowlist is not an error -- it's simply skipped here
		// and self-heals on the next `sync`. That's strictly safer than the
		// alternative: a wrongly (or wrongly-scoped) replayed value sits in the
		// mirror silently wrong until the next sync, and in the meantime is
		// handed to agents as confirmed post-write state via it.Item in
		// applyMirrorWriteThrough -- read-your-writes becomes read-your-corruption.
		if mirrorIdentityFields[c.Field] || !mirrorReplayableFields[c.Field] {
			return false
		}
		if c.Add != nil {
			s, ok := c.Add.(string)
			if !ok {
				return false
			}
			data[c.Field] = s
			return true
		}
		if c.Remove != nil {
			if _, ok := c.Remove.(string); !ok {
				return false
			}
			data[c.Field] = ""
			return true
		}
		return true
	}
}

// applyExtraLineChangeToData replays the removal of one whole line of Extra,
// the inverse a journaled enrich write records for the provenance line it
// added. The line is removed from whatever Extra the mirror holds, which may
// predate the write, so an Extra without the line is a successful no-op. Only
// removal exists: no producer records an Extra-line addition (enrich writes
// Extra from a live read and keeps it out of its planned changes), so any
// other shape returns false rather than guess.
func applyExtraLineChangeToData(data map[string]any, c mutation.Change) bool {
	line, ok := c.Remove.(string)
	if !ok || line == "" || c.Add != nil {
		return false
	}
	if next, removed := removeExtraLine(stringFromMap(data, "extra"), line); removed {
		data["extra"] = next
	}
	return true
}

func applyTagChangeToData(data map[string]any, c mutation.Change) bool {
	tags, _ := data["tags"].([]any)
	if c.Add != nil {
		name, ok := c.Add.(string)
		if !ok {
			return false
		}
		present := false
		for _, t := range tags {
			if m, ok := t.(map[string]any); ok && m["tag"] == name {
				present = true
				break
			}
		}
		if !present {
			tag := map[string]any{"tag": name}
			if c.TagType != 0 {
				tag["type"] = c.TagType
			}
			tags = append(tags, tag)
		}
	}
	if c.Remove != nil {
		name, ok := c.Remove.(string)
		if !ok {
			return false
		}
		kept := make([]any, 0, len(tags))
		for _, t := range tags {
			if m, ok := t.(map[string]any); ok && m["tag"] == name {
				if c.TagType == 0 || itemTagType(m) == c.TagType {
					continue
				}
			}
			kept = append(kept, t)
		}
		tags = kept
	}
	data["tags"] = tags
	return true
}

func applyCreatorRenameChangeToData(data map[string]any, c mutation.Change) bool {
	oldName, ok := c.Remove.(string)
	if !ok || oldName == "" {
		return false
	}
	newName, ok := c.Add.(string)
	if !ok || newName == "" {
		return false
	}
	rawCreators, _ := data["creators"].([]any)
	renamed := make([]any, 0, len(rawCreators))
	changed := false
	for _, rawCreator := range rawCreators {
		creator, ok := rawCreator.(map[string]any)
		if !ok {
			renamed = append(renamed, rawCreator)
			continue
		}
		copied := copyCreatorObject(creator)
		if creatorDisplayNameFromObject(copied) == oldName {
			rewriteCreatorDisplayName(copied, newName)
			changed = true
		}
		renamed = append(renamed, copied)
	}
	// Without the old name the rename is already in place, or a later one
	// replaced it. That is a no-op, not a failure, so that replaying a marker
	// keeps the later writes recorded after it.
	if changed {
		data["creators"] = renamed
	}
	return true
}

func applyCollectionChangeToData(data map[string]any, c mutation.Change) bool {
	cols, _ := data["collections"].([]any)
	if c.Add != nil {
		name, ok := c.Add.(string)
		if !ok {
			return false
		}
		present := false
		for _, v := range cols {
			if s, ok := v.(string); ok && s == name {
				present = true
				break
			}
		}
		if !present {
			cols = append(cols, name)
		}
	}
	if c.Remove != nil {
		name, ok := c.Remove.(string)
		if !ok {
			return false
		}
		kept := make([]any, 0, len(cols))
		for _, v := range cols {
			if s, ok := v.(string); ok && s == name {
				continue
			}
			kept = append(kept, v)
		}
		cols = kept
	}
	data["collections"] = cols
	return true
}

// applyTagsSetChangeToData replays a whole-list tag replacement (Field
// "tags_set", as recorded by itemsUpdateChanges) onto the mirror. The Add
// value is the full tag array the PATCH set, so the mirror row is overwritten
// with exactly that list rather than merged: merging would keep tags the write
// just removed. Validation is fail-closed -- any malformed element returns
// false and the row is left for the next `sync`, exactly like any other
// unreplayable change. A nil Add is not a valid replacement (an empty clear
// arrives as an empty array). Remove records the previous list for the preview
// and journal; replay uses Add alone as the complete replacement.
func applyTagsSetChangeToData(data map[string]any, c mutation.Change) bool {
	if c.Add == nil {
		return false
	}
	if c.Remove != nil {
		raw, err := json.Marshal(c.Remove)
		if err != nil {
			return false
		}
		var previous []map[string]any
		if err := json.Unmarshal(raw, &previous); err != nil {
			return false
		}
		for _, tag := range previous {
			if name, ok := tag["tag"].(string); !ok || strings.TrimSpace(name) == "" {
				return false
			}
			if rawType := tag["type"]; rawType != nil {
				if _, ok := mirrorTagTypeNumber(rawType); !ok {
					return false
				}
			}
		}
	}
	raw, err := json.Marshal(c.Add)
	if err != nil {
		return false
	}
	var tags []map[string]any
	if err := json.Unmarshal(raw, &tags); err != nil {
		return false
	}
	// json.Unmarshal leaves a nil slice for JSON null, which c.Add == nil
	// already rules out, but an explicitly null element array must still not
	// become a JSON null in the mirror row: it would read back as "no tags
	// key" rather than "no tags".
	if tags == nil {
		tags = []map[string]any{}
	}
	replaced := make([]any, 0, len(tags))
	for _, t := range tags {
		name, ok := t["tag"].(string)
		if !ok || strings.TrimSpace(name) == "" {
			return false
		}
		tag := map[string]any{"tag": name}
		// Manual tags carry no type in the Zotero API; automatic ones carry
		// type 1. Store the canonical shape so a later read-plane row already
		// carrying the write compares equal and the pending-write marker can
		// retire instead of pinning the row.
		if rawType, present := t["type"]; present && rawType != nil {
			tagType, ok := mirrorTagTypeNumber(rawType)
			if !ok {
				return false
			}
			if tagType != 0 {
				tag["type"] = tagType
			}
		}
		replaced = append(replaced, tag)
	}
	data["tags"] = replaced
	return true
}

// mirrorTagTypeNumber reads a Zotero tag type coercion-free: JSON numbers
// decode as float64, but a Go-built change may carry any int width. Only the
// two types the API defines (0 manual, 1 automatic) are accepted.
func mirrorTagTypeNumber(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		if n == 0 || n == 1 {
			return int(n), true
		}
	case int:
		if n == 0 || n == 1 {
			return n, true
		}
	case int8:
		if n == 0 || n == 1 {
			return int(n), true
		}
	case int16:
		if n == 0 || n == 1 {
			return int(n), true
		}
	case int32:
		if n == 0 || n == 1 {
			return int(n), true
		}
	case int64:
		if n == 0 || n == 1 {
			return int(n), true
		}
	}
	return 0, false
}

// applyCollectionsSetChangeToData replays a whole-list collection replacement
// (Field "collections_set", as recorded by itemsUpdateChanges) onto the
// mirror. Same contract as applyTagsSetChangeToData: the Add value is the
// full key list the PATCH assigned, it overwrites rather than merges, and any
// malformed element returns false for the next `sync` to reconcile
// authoritatively. Remove is the informational previous list, not a separate
// membership removal to apply.
func applyCollectionsSetChangeToData(data map[string]any, c mutation.Change) bool {
	if c.Add == nil {
		return false
	}
	if c.Remove != nil {
		raw, err := json.Marshal(c.Remove)
		if err != nil {
			return false
		}
		var previous []string
		if err := json.Unmarshal(raw, &previous); err != nil {
			return false
		}
		for _, key := range previous {
			if strings.TrimSpace(key) == "" {
				return false
			}
		}
	}
	raw, err := json.Marshal(c.Add)
	if err != nil {
		return false
	}
	var keys []string
	if err := json.Unmarshal(raw, &keys); err != nil {
		return false
	}
	if keys == nil {
		keys = []string{}
	}
	replaced := make([]any, 0, len(keys))
	for _, k := range keys {
		if strings.TrimSpace(k) == "" {
			return false
		}
		replaced = append(replaced, k)
	}
	data["collections"] = replaced
	return true
}

// pendingChange is one marker entry: the applied change plus, for a scalar
// field or a replaced list (pendingListState), the values the read plane could still show while it lags the write.
type pendingChange struct {
	mutation.Change
	Was []string `json:"was,omitempty"`
	// StatesLost names the fields whose earlier entries a journal undo
	// replaced: the read plane may still show a state no entry records. "item"
	// stands for every field. Each entry of a marker carries the same list.
	StatesLost []string `json:"states_lost,omitempty"`
}

// isMirrorScalarChange reports whether applyChangeToItemData replays c as a
// plain set or clear of one allowlisted field, returning the value it leaves.
func isMirrorScalarChange(c mutation.Change) (string, bool) {
	if mirrorIdentityFields[c.Field] || !mirrorReplayableFields[c.Field] {
		return "", false
	}
	if c.Add != nil {
		v, ok := c.Add.(string)
		return v, ok
	}
	if _, ok := c.Remove.(string); ok {
		return "", true
	}
	return "", false
}

// pendingChangesWithWas annotates each scalar change with the value the mirror
// holds for its field right now, before this write lands. That value is what the
// read plane shows until Zotero syncs the write down, so a later sync can tell a
// lagging read plane from a field someone else changed in the meantime
// (reconcilePendingWrites): a plane that shows neither the written value nor a
// Was value has moved on, and the marker must not replay the write over it. A
// missing or unreadable row leaves the entries unannotated, which keeps plain
// replay.
func pendingChangesWithWas(db *store.Store, key string, changes []mutation.Change, reconciles bool) []pendingChange {
	entries := make([]pendingChange, len(changes))
	for i, c := range changes {
		entries[i] = pendingChange{Change: c}
	}
	earlier, known := pendingEntries(db, key)
	fieldOf := func(c pendingChange) string { return cmp.Or(pendingListOf(c.Field), c.Field) }
	lost := map[string]bool{}
	if !known {
		lost["item"] = true
	}
	for _, e := range earlier {
		for _, field := range e.StatesLost {
			lost[field] = true
		}
	}
	defer func() {
		if reconciles {
			for _, e := range earlier {
				lost[fieldOf(e)] = true
			}
		}
		for _, e := range entries {
			if len(e.Was) > 0 {
				delete(lost, fieldOf(e))
			}
		}
		fields := slices.Sorted(maps.Keys(lost))
		for i := range entries {
			entries[i].StatesLost = fields
		}
	}()
	raw, err := db.Get("items", key)
	if err != nil || len(raw) == 0 {
		return entries
	}
	var item struct {
		Data map[string]any `json:"data"`
	}
	if json.Unmarshal(raw, &item) != nil || item.Data == nil {
		return entries
	}
	for i, c := range changes {
		if lost["item"] || lost[fieldOf(entries[i])] {
			continue
		}
		if _, ok := isMirrorScalarChange(c); ok {
			entries[i].Was = pendingScalarWas(earlier, c.Field, stringFromMap(item.Data, c.Field))
		} else if list := pendingListOf(c.Field); list != "" {
			entries[i].Was = pendingListWas(earlier, c, item.Data[list])
		}
	}
	return entries
}

// pendingEntries returns the changes of key that the read plane has not
// confirmed, and whether they could be read.
func pendingEntries(db *store.Store, key string) ([]pendingChange, bool) {
	pending, err := db.PendingWrites("items")
	if err != nil {
		return nil, false
	}
	mark, ok := pending[key]
	if !ok || mark.Deleted {
		return nil, true
	}
	var entries []pendingChange
	err = json.Unmarshal(mark.Changes, &entries)
	return entries, err == nil
}

// pendingScalarWas returns the values of a field the read plane could still show
// while it lags a write: the mirrored one and those behind an earlier write that
// is still pending. An earlier write without recorded values leaves no list.
func pendingScalarWas(earlier []pendingChange, field, mirrored string) []string {
	was := []string{mirrored}
	for _, change := range earlier {
		if change.Field != field {
			continue
		}
		if len(change.Was) == 0 {
			return nil
		}
		was = append(was, change.Was...)
	}
	slices.Sort(was)
	return slices.Compact(was)
}

// pendingListOf names the item list a whole-list replacement writes.
func pendingListOf(field string) string {
	switch field {
	case "tags_set":
		return "tags"
	case "collections_set":
		return "collections"
	}
	return ""
}

// pendingListWas returns the states of a list the read plane could still show
// while it lags a replacement: the mirrored one, the live one the write replaced
// (c.Remove, which a stale mirror lacks) and those behind an earlier replacement
// that is still pending. An earlier change to single members has no recorded
// state, so then there is no list and the replacement always replays.
func pendingListWas(earlier []pendingChange, c mutation.Change, mirrored any) []string {
	field := c.Field
	state, ok := pendingListState(field, mirrored)
	if !ok {
		return nil
	}
	was := []string{state}
	if c.Remove != nil {
		replaced, ok := pendingListState(field, c.Remove)
		if !ok {
			return nil
		}
		was = append(was, replaced)
	}
	for _, change := range earlier {
		switch change.Field {
		case pendingListOf(field), "item":
			return nil
		case field:
			written, ok := pendingListState(field, change.Add)
			if !ok || len(change.Was) == 0 {
				return nil
			}
			was = append(append(was, written), change.Was...)
		}
	}
	slices.Sort(was)
	return slices.Compact(was)
}

// pendingListState encodes a tag or collection list without its order, which
// the planes do not keep.
func pendingListState(field string, value any) (string, bool) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", false
	}
	members := []string{}
	if field == "collections_set" {
		if json.Unmarshal(raw, &members) != nil {
			return "", false
		}
		if members == nil {
			members = []string{} // a child item has no collections key
		}
	} else {
		var tags []map[string]any
		if json.Unmarshal(raw, &tags) != nil {
			return "", false
		}
		for _, tag := range tags {
			name, ok := tag["tag"].(string)
			if !ok {
				return "", false
			}
			kind := 0
			if tag["type"] != nil {
				if kind, ok = mirrorTagTypeNumber(tag["type"]); !ok {
					return "", false
				}
			}
			members = append(members, fmt.Sprintf("%d:%s", kind, name))
		}
	}
	slices.Sort(members)
	encoded, err := json.Marshal(slices.Compact(members))
	return string(encoded), err == nil
}

// undoKindToMirrorKind maps the journal-undo kinds that trash or restore an
// item to the kind whose mirror replay they share; every other kind passes
// through.
func undoKindToMirrorKind(kind string) string {
	switch kind {
	case "undo.item_trash":
		return "item_restore"
	case "undo.item_restore", "undo.item_create":
		return "item_trash"
	}
	return kind
}
