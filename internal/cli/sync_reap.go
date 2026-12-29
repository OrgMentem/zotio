// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"zotio/internal/store"
)

// Bounded incremental reconciliation (finding zotio-e647c89d4ad919eb).
//
// A default `zotio sync` never sweeps: SweepMissing runs only after a pass
// that observed every object, and an incremental pass carries a `since`
// filter, so absence means "unchanged", not "gone". Two staleness gaps
// follow from that, both confirmed live against the Zotero desktop API:
//
//   - a collection erased upstream is absent from the incremental
//     collections pass, so its mirror row survives;
//   - erasing a collection does not bump member item versions (it only
//     deletes the collectionItems rows), so the incremental items pass never
//     refetches the members and their data.collections keeps naming it;
//   - a trash row purged upstream is absent from the incremental trash pass,
//     so the mirror keeps it.
//
// The desktop plane has no /deleted feed (ADR-0007), so the only complete
// evidence of absence is a complete listing. This file fetches exactly two:
// the collection key set and the trash key set, both with `format=keys`.
// Each costs one small request: both planes return the full key set when
// `limit` is omitted (local API docs; dataserver applies LIMIT only when the
// param is present), so one response is one consistent snapshot and there is
// no paging whose offsets a concurrent change could shift. A Total-Results
// mismatch refuses the listing the same way a parse failure does.
//
// The wire format is newline-separated text (text/plain, no trailing
// newline, empty body for an empty set), per the Web API v3 docs and the
// desktop's makeDataObjectResponse (`keys.join('\n')`). The parser accepts
// exactly that and refuses everything else.
//
// Trash is not erase, and the listing cannot tell them apart: the desktop
// omits trashed collections from /collections (getByLibrary without
// includeTrashed) but keeps their member links (trash() only inserts into
// deletedCollections, for restore), while erase deletes the collectionItems
// rows. So before reaping an absent collection that still has mirrored live
// members, one member is probed on the plane: if it still names the
// collection, the collection is merely trashed and everything is kept (the
// mirror already matches the plane, and a later restore needs no repair);
// otherwise it is erased and the row is reaped with member repair. The row
// goes after the repair, never before: it is the only durable record that
// repair is owed (an erase bumps no member version), so a crash or a failed
// member fetch in between leaves it for the next sync to find again.
//
// Member repair refetches by key only the mirrored items that listed a
// confirmed-erased collection — zero requests when nothing was erased, which
// is the common case. Trash rows are never edited: the mirror reflects the
// plane's last observation, and invented payload edits would diverge from it
// on any plane whose trash payloads keep the key. A full pass already sweeps
// everything, so this runs on incremental passes only and never changes exit
// codes: every failure warns and keeps the mirror, exactly like today's
// behavior without it.
type incrementalReapOutcome struct {
	collectionsReaped int
	trashReaped       int
	itemsReaped       int // erased with a purged trash row above them
	deletedUpstream   []store.UpstreamDeletedWrite
	membersRefreshed  int
	membersSkipped    int
	requests          int
	incomplete        bool
}

// reconcileIncrementalSync reaps upstream deletions an incremental pass
// cannot observe. resources is the normalized sync set; clean marks the
// resources whose pass completed without error or access warning. A
// resource that did not sync, or did not complete, is left alone: the
// reconciliation only acts on evidence its own complete listing provides,
// and only for resources this run already observed successfully.
//
// It never fails the sync. Every problem warns (stderr prose when
// human-friendly, a sync_anomaly event otherwise) and keeps the mirror.
func reconcileIncrementalSync(ctx context.Context, c syncHTTPClient, db *store.Store, resources []string, clean map[string]bool, trashListed bool) incrementalReapOutcome {
	var out incrementalReapOutcome
	if ctx.Err() != nil {
		return out
	}
	inSet := make(map[string]bool, len(resources))
	for _, r := range resources {
		inSet[r] = true
	}
	var plan collectionReapPlan
	if inSet["collections"] && clean["collections"] {
		plan = sweepIncrementalCollections(ctx, c, db, &out)
	}
	if ctx.Err() != nil || syncLibraryGuardFrom(ctx).refused() != nil {
		return out
	}
	if inSet["items-trash"] && clean["items-trash"] {
		sweepIncrementalTrash(ctx, c, db, trashListed, &out)
	}
	if len(plan.confirmed) == 0 {
		return out
	}
	if ctx.Err() != nil || syncLibraryGuardFrom(ctx).refused() != nil {
		return out
	}
	// A confirmed-erased collection's row is its members' only durable
	// repair trigger: after a restart the candidates are rediscovered from
	// the mirrored collection rows, so the row goes last, and only once
	// every member that listed it has been refreshed. Anything short of
	// that keeps the row, and the next ordinary sync probes, repairs and
	// reaps it again.
	if !inSet["items"] || !clean["items"] {
		out.warn(ctx, "items",
			"an erased collection was kept because items did not sync, so member links still name it; run `"+syncCommandFor("zotio sync")+"` (which includes items) to repair them and drop it")
		return out
	}
	if !refreshReapedCollectionMembers(ctx, c, db, plan.confirmed, plan.probes, &out) {
		return out
	}
	reapConfirmedCollections(ctx, db, plan, &out)
	return out
}

// restoreMovedDescendants reads by key what a permanent delete cascaded below
// an item that turned out to have moved away first. An incremental pass lists
// none of it again, since only the moved item changed. The work is found from
// mirror state, so a failed read is retried by the next sync.
func restoreMovedDescendants(ctx context.Context, c syncHTTPClient, db *store.Store, out *incrementalReapOutcome) {
	// Each round stores or settles every key it reads, and a stored key can
	// expose the next level down. A round with a failure ends the work.
	reader := &keyReader{c: c}
	var firstErr error
	for ctx.Err() == nil && firstErr == nil {
		keys, err := db.CascadedBelowLiveContext(ctx)
		if err != nil {
			firstErr = err
			break
		}
		if len(keys) == 0 {
			return
		}
		for batch := range slices.Chunk(keys, keyedReadBatchSize) {
			firstErr = cmp.Or(firstErr, settleCascadedBatch(ctx, reader, db, batch))
			if syncLibraryGuardFrom(ctx).refused() != nil {
				return
			}
		}
	}
	if firstErr != nil {
		out.warn(ctx, "items", fmt.Sprintf("could not restore the items below one that moved before its former parent was deleted: %v; the next `zotio sync` retries", firstErr))
	}
}

func settleCascadedBatch(ctx context.Context, reader *keyReader, db *store.Store, keys []string) error {
	found, err := reader.read(ctx, "/items", "itemKey", map[string]string{"includeTrashed": "1"}, keys, 0)
	if err != nil {
		return err
	}
	var present []store.MirrorRow
	var absent []string
	for _, key := range keys {
		if raw, ok := found[key]; ok {
			present = append(present, planeItemRow(key, raw))
		} else {
			absent = append(absent, key)
		}
	}
	return trackSyncRowChanges(ctx, db, func() []syncRowRef { return mirrorRowRefs(present) }, func(ctx context.Context) error {
		return db.SettleCascadedContext(ctx, present, absent)
	})
}

// reapErasedFulltext removes full text that no item row owns and that a keyed
// read, trashed items included, says the library no longer has. It works from
// mirror state alone, so a run that stopped between a sweep and this step, or
// an older binary's sweep, is repaired by the next --full.
func reapErasedFulltext(ctx context.Context, c syncHTTPClient, db *store.Store) (int, error) {
	orphans, err := db.OrphanFulltextKeys(ctx)
	if err != nil {
		return 0, err
	}
	// Each batch is removed as soon as it is confirmed, so a read that keeps
	// failing costs its own batch only.
	reader := &keyReader{c: c}
	total := 0
	var firstErr error
	for batch := range slices.Chunk(orphans, keyedReadBatchSize) {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		found, err := reader.read(ctx, "/items", "itemKey", map[string]string{"includeTrashed": "1"}, batch, 0)
		if err != nil {
			if refusal := syncLibraryGuardFrom(ctx).refused(); refusal != nil {
				return total, refusal
			}
			firstErr = cmp.Or(firstErr, err)
			continue
		}
		var erased []string
		for _, key := range batch {
			if _, ok := found[key]; !ok {
				erased = append(erased, key)
			}
		}
		n, err := db.ReapOrphanFulltextContext(ctx, erased)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, firstErr
}

// storeUnmirroredTrash fetches the listed trash keys the mirror holds in
// neither item state. Trashing or restoring a parent does not change its
// children, so a desktop pass that dropped a child from the live items before
// the trash pass stored it would leave it out of every later incremental pass.
// Keys with a deletion marker stay out.
func storeUnmirroredTrash(ctx context.Context, c syncHTTPClient, db *store.Store, path string, listed map[string]bool) error {
	keys := slices.Sorted(maps.Keys(listed))
	held, err := db.HeldKeysContext(ctx, []string{"items", "items-trash"}, keys)
	if err != nil {
		return err
	}
	pending, err := db.PendingWritesContext(ctx, "items-trash")
	if err != nil {
		return err
	}
	keys = slices.DeleteFunc(keys, func(key string) bool { return held[key] || pending[key].Deleted })
	_, err = storeUnseenKeys(ctx, c, db, "items-trash", path, keys)
	return err
}

// sweepIncrementalTrash reaps mirrored trash rows absent from the complete key
// listing. It reuses SweepMissing, so deletion markers retire exactly as on a
// full pass (ADR-0007): a marker whose key the complete listing stopped
// carrying is confirmed, one the listing still carries keeps suppressing.
//
// A purge also erases everything below the item, which no incremental pass
// reports, and only the trash row above those children hides them. So the
// keys below a departing row are read by key first: the absent ones go with
// the row, the present ones (moved away, or the parent restored) are stored
// as read, in the transaction that sweeps the row. A failed read keeps the
// row, and with it the children hidden, for the next sync.
//
// The desktop also lists the unflagged children of trashed items in the trash,
// and restoring the parent does not change them. There every departing row is
// read, leaf or not.
//
// Reads are settled batch by batch, so one that keeps failing does not hold the
// rest back.
func sweepIncrementalTrash(ctx context.Context, c syncHTTPClient, db *store.Store, passEnded bool, out *incrementalReapOutcome) {
	const resource = "items-trash"
	path, err := syncResourcePath(resource)
	if err != nil {
		out.warn(ctx, resource, fmt.Sprintf("could not reconcile deleted %s rows: %v", resource, err))
		return
	}
	seen, complete := fetchPlaneKeySet(ctx, syncClientForResource(c, resource), path, resource, out)
	if !complete {
		// fetchPlaneKeySet already warned with the reason.
		return
	}
	c = syncClientForResource(c, "items")
	// A pass stopped by a page cap has not stored the rest of the trash yet.
	if passEnded && isLocalZoteroAPI(c.Plane()) {
		if err := storeUnmirroredTrash(ctx, c, db, path, seen); err != nil {
			out.warn(ctx, resource, fmt.Sprintf("could not read trash items the mirror lacks: %v", err))
		}
	}
	if syncLibraryGuardFrom(ctx).refused() != nil {
		return
	}
	batches, err := planPurgedTrash(ctx, db, seen, isLocalZoteroAPI(c.Plane()))
	if err != nil {
		out.warn(ctx, resource, fmt.Sprintf("could not reap deleted %s rows: %v; kept them", resource, err))
		return
	}
	// A key waiting for its read counts as listed until the read answers.
	for _, batch := range batches {
		for _, id := range batch {
			seen[id] = true
		}
	}
	var swept, reaped int
	defer func() {
		out.trashReaped += swept
		out.itemsReaped += reaped
		if swept > 0 && humanFriendly {
			fmt.Fprintf(os.Stderr, "  reaped %d %s row(s) for objects that no longer exist\n", swept, resource)
		}
		if reaped > 0 && humanFriendly {
			fmt.Fprintf(os.Stderr, "  reaped %d item(s) erased with them\n", reaped)
		}
	}()
	sweep := func(erased []string, present []store.MirrorRow) error {
		return trackSyncRowChanges(ctx, db, func() []syncRowRef { return mirrorRowRefs(present) }, func(ctx context.Context) error {
			n, m, dropped, err := db.SweepEmptiedTrashContext(ctx, seen, erased, present)
			swept += n
			reaped += m
			out.deletedUpstream = append(out.deletedUpstream, dropped...)
			reportDeletedUpstream(ctx, dropped, "a purge of the trash erased it; dropped the local write zotio had not seen confirmed")
			return err
		})
	}
	// Rows that hide nothing go first.
	if err := sweep(nil, nil); err != nil {
		out.warn(ctx, resource, fmt.Sprintf("could not reap deleted %s rows: %v; kept them", resource, err))
		return
	}
	reader := &keyReader{c: c}
	var unsettled int
	var firstErr error
	for _, batch := range batches {
		if ctx.Err() != nil {
			return
		}
		out.requests++
		erased, present, err := readPurgedBatch(ctx, reader, db, batch)
		if syncLibraryGuardFrom(ctx).refused() != nil {
			return
		}
		if err == nil {
			for _, id := range batch {
				delete(seen, id)
			}
			// A newer keyed read can put an item back in the trash.
			// Neither this nor later batches may sweep it from the older listing.
			for _, row := range present {
				if row.ResourceType == resource {
					seen[row.ID] = true
				}
			}
			err = sweep(erased, present)
		}
		if err != nil {
			unsettled += len(batch)
			firstErr = cmp.Or(firstErr, err)
			for _, id := range batch {
				seen[id] = true
			}
		}
	}
	if firstErr != nil {
		out.warn(ctx, resource, fmt.Sprintf("could not check %d item(s) at or below purged trash items: %v; kept them for the next sync", unsettled, firstErr))
	}
}

// planPurgedTrash groups the keys to read before the trash rows the listing no
// longer carries may go, in batches of about one keyed read that never split a
// row from what hangs below it. A row zotio created and the plane has not
// listed yet is added to listed and left alone.
func planPurgedTrash(ctx context.Context, db *store.Store, listed map[string]bool, desktop bool) ([][]string, error) {
	mirrored, err := db.ResourceIDs("items-trash")
	if err != nil {
		return nil, err
	}
	var departing []string
	for id := range mirrored {
		if !listed[id] {
			departing = append(departing, id)
		}
	}
	if len(departing) == 0 {
		return nil, nil
	}
	sort.Strings(departing)
	created, err := unlistedCreates(ctx, db)
	if err != nil {
		return nil, err
	}
	// A departing row with full text of its own needs the read as much as one
	// with children: a restore must not cost the text.
	texts, err := db.HeldKeysContext(ctx, []string{"fulltext"}, departing)
	if err != nil {
		return nil, err
	}
	var batches [][]string
	var batch []string
	planned := map[string]bool{}
	for _, root := range departing {
		if created[root] {
			listed[root] = true
			continue
		}
		if planned[root] {
			continue
		}
		below, err := db.MirroredDescendantsContext(ctx, root)
		if err != nil {
			return nil, err
		}
		if !desktop && len(below) == 0 && !texts[root] {
			continue
		}
		for _, id := range append([]string{root}, below...) {
			if !planned[id] && !listed[id] && !created[id] {
				planned[id] = true
				batch = append(batch, id)
			}
		}
		if len(batch) >= keyedReadBatchSize {
			batches = append(batches, batch)
			batch = nil
		}
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}
	return batches, nil
}

// readPurgedBatch reads one batch by key, returning the erased keys and the
// rows to store.
func readPurgedBatch(ctx context.Context, reader *keyReader, db *store.Store, batch []string) (erased []string, present []store.MirrorRow, err error) {
	found, err := reader.read(ctx, "/items", "itemKey", map[string]string{"includeTrashed": "1"}, batch, 0)
	if err != nil {
		return nil, nil, err
	}
	rows := make([]json.RawMessage, 0, len(found))
	for _, id := range batch {
		if raw, ok := found[id]; ok {
			rows = append(rows, raw)
		} else {
			erased = append(erased, id)
		}
	}
	rows, _, err = reconcilePendingWrites(ctx, db, "items", rows)
	if err != nil {
		return nil, nil, err
	}
	for _, raw := range rows {
		present = append(present, planeItemRow(pendingWriteID("items", raw), raw))
	}
	return erased, present, nil
}

// planeItemRow files a plane item object under the state its own flag names.
func planeItemRow(key string, raw json.RawMessage) store.MirrorRow {
	row := store.MirrorRow{ResourceType: "items", ID: key, Data: raw}
	if planeItemTrashed(raw) {
		row.ResourceType = "items-trash"
	}
	return row
}

func mirrorRowRefs(rows []store.MirrorRow) []syncRowRef {
	refs := make([]syncRowRef, 0, len(rows))
	for _, row := range rows {
		refs = append(refs, syncRowRef{resource: row.ResourceType, id: row.ID})
	}
	return refs
}

// unlistedCreates names the items zotio created that no listing has confirmed:
// their absence from a read is not evidence they were erased.
func unlistedCreates(ctx context.Context, db *store.Store) (map[string]bool, error) {
	created := map[string]bool{}
	for _, resource := range []string{"items", "items-trash"} {
		pending, err := db.PendingWritesContext(ctx, resource)
		if err != nil {
			return nil, fmt.Errorf("reading pending writes for %s: %w", resource, err)
		}
		for id, mark := range pending {
			if mark.Deleted {
				continue
			}
			// An unreadable marker is kept on the side of the row.
			if _, hadCreate, err := withoutCreateEntries(mark.Changes); hadCreate || err != nil {
				created[id] = true
			}
		}
	}
	return created, nil
}

// planeItemTrashed reports whether a plane item object is in the trash.
func planeItemTrashed(raw json.RawMessage) bool {
	var obj struct {
		Data struct {
			Deleted any `json:"deleted"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return false
	}
	switch v := obj.Data.Deleted.(type) {
	case bool:
		return v
	case float64:
		return v != 0
	}
	return false
}

// collectionReapPlan is what sweepIncrementalCollections hands to the member
// repair: the confirmed-erased collections whose rows are still mirrored, the
// probe cache their repair reuses, and the key set that finishes the reap.
type collectionReapPlan struct {
	confirmed []string
	probes    *reapProbes
	// listed is the complete listing plus the spared (trashed) collections:
	// every key a sweep must keep. Sweeping with it reaps exactly the rows
	// that are still absent, i.e. the confirmed ones.
	listed map[string]bool
}

// sweepIncrementalCollections reaps mirrored collections absent from the
// complete key listing, except ones the plane still references (see
// classifyAbsentCollections) and the confirmed-erased ones, whose rows stay
// until reapConfirmedCollections runs after their members are repaired. The
// returned plan names those confirmed ids — the only ones whose member links
// may be repaired — with the probe cache that lets the repair reuse their
// fetches.
//
// The confirmed rows are not swept here because the sweep would destroy the
// only durable evidence that member repair is owed: erasing a collection
// bumps no member version, so nothing but the surviving row makes a later
// sync probe the collection again. Reaping first and repairing second left
// stale data.collections behind forever when the process died, or a member
// fetch failed, in between.
func sweepIncrementalCollections(ctx context.Context, c syncHTTPClient, db *store.Store, out *incrementalReapOutcome) collectionReapPlan {
	path, err := syncResourcePath("collections")
	if err != nil {
		out.warn(ctx, "collections", fmt.Sprintf("could not reconcile deleted collections rows: %v", err))
		return collectionReapPlan{}
	}
	before, err := db.ResourceIDs("collections")
	if err != nil {
		out.warn(ctx, "collections", fmt.Sprintf("could not read mirrored collections rows: %v; kept them", err))
		return collectionReapPlan{}
	}
	seen, complete := fetchPlaneKeySet(ctx, syncClientForResource(c, "collections"), path, "collections", out)
	if !complete {
		// fetchPlaneKeySet already warned with the reason.
		return collectionReapPlan{}
	}
	var absent []string
	for id := range before {
		if !seen[id] {
			absent = append(absent, id)
		}
	}
	if len(absent) == 0 {
		return collectionReapPlan{}
	}
	confirmed, spared, probes := classifyAbsentCollections(ctx, syncClientForResource(c, "collections"), db, absent, out)
	if syncLibraryGuardFrom(ctx).refused() != nil {
		return collectionReapPlan{}
	}
	for _, id := range spared {
		seen[id] = true
	}
	listed := make(map[string]bool, len(seen))
	for id := range seen {
		listed[id] = true
	}
	for _, id := range confirmed {
		seen[id] = true
	}
	reaped, err := db.SweepMissingContext(ctx, "collections", seen)
	if err != nil {
		out.warn(ctx, "collections", fmt.Sprintf("could not reap deleted collections rows: %v; kept them", err))
		return collectionReapPlan{}
	}
	out.collectionsReaped += reaped
	if reaped > 0 && humanFriendly {
		fmt.Fprintf(os.Stderr, "  reaped %d collections row(s) for objects that no longer exist\n", reaped)
	}
	return collectionReapPlan{confirmed: confirmed, probes: probes, listed: listed}
}

// reapConfirmedCollections removes the confirmed-erased collection rows once
// their members were repaired. It sweeps with the listing-plus-spared key set
// of the earlier pass, which never contained the confirmed ids, so exactly
// those rows are reaped.
func reapConfirmedCollections(ctx context.Context, db *store.Store, plan collectionReapPlan, out *incrementalReapOutcome) {
	reaped, err := db.SweepMissingContext(ctx, "collections", plan.listed)
	if err != nil {
		out.warn(ctx, "collections", fmt.Sprintf("could not reap erased collections rows after repairing their members: %v; kept them, the next sync retries", err))
		return
	}
	out.collectionsReaped += reaped
	if reaped > 0 && humanFriendly {
		fmt.Fprintf(os.Stderr, "  reaped %d collections row(s) for objects that no longer exist\n", reaped)
	}
}

func fetchPlaneKeySet(ctx context.Context, c syncHTTPClient, path, resource string, out *incrementalReapOutcome) (seen map[string]bool, complete bool) {
	headerClient, ok := c.(syncHeaderHTTPClient)
	if !ok {
		out.warn(ctx, resource, fmt.Sprintf("could not list %s keys: header reads unsupported; kept mirror rows (run `%s` to reap)", resource, syncCommandFor("zotio sync --full")))
		return nil, false
	}
	out.requests++
	seen, err := readPlaneKeySet(ctx, headerClient, path)
	if err != nil {
		out.warn(ctx, resource, fmt.Sprintf("could not list %s keys: %v; kept mirror rows (run `%s` to reap)", resource, err, syncCommandFor("zotio sync --full")))
		return nil, false
	}
	return seen, true
}

// tagSyncPage is one versioned response, including the count evidence from
// that same response. A version probe is never part of a later walk.
type tagSyncPage struct {
	body    json.RawMessage
	version int
	total   string
}

func fetchTagSyncPage(ctx context.Context, c syncVersionHeaderHTTPClient, path string, start, limit int) (tagSyncPage, error) {
	body, version, total, err := c.GetWithVersionAndHeaderContext(ctx, path,
		map[string]string{"start": strconv.Itoa(start), "limit": strconv.Itoa(limit)}, "Total-Results")
	return tagSyncPage{body, version, total}, err
}

func fetchTagSnapshot(ctx context.Context, c syncVersionHeaderHTTPClient, path string, first tagSyncPage, limit, maxPages int) (map[string]json.RawMessage, error) {
	walk := zeroTotalTagWalk{version: first.version, seen: make(map[string]json.RawMessage)}
	page := first
	for start, nonemptyPages := 0, 0; ; {
		rows, err := decodeListPage[json.RawMessage](page.body, fmt.Sprintf("tag listing at offset %d", start))
		if err != nil {
			return nil, err
		}
		done, err := walk.observe(page.total, page.version, start, limit, rows)
		if err != nil {
			return nil, err
		}
		if done {
			return walk.seen, nil
		}
		if len(rows) > 0 {
			nonemptyPages++
			if maxPages > 0 && nonemptyPages > maxPages {
				return nil, errTagSnapshotPageCap
			}
		}
		start += len(rows)
		page, err = fetchTagSyncPage(ctx, c, path, start, limit)
		if err != nil {
			return nil, err
		}
	}
}

var errTagSnapshotPageCap = errors.New("tag listing exceeds the --max-pages cap; rerun with --max-pages 0 to verify it")

func syncTagSnapshot(ctx context.Context, c syncVersionHeaderHTTPClient, db *store.Store, plane, path string, first tagSyncPage, limit, maxPages int, headRefresh bool, started time.Time) syncResult {
	tags, err := fetchTagSnapshot(ctx, c, path, first, limit, maxPages)
	if headRefresh && errors.Is(err, errTagSnapshotPageCap) {
		const reason = "tag_snapshot_exceeds_head"
		const message = "Tag sync kept the previous snapshot because the new listing does not fit a head-only pass. Run `zotio sync --resources tags` to refresh it."
		if humanFriendly {
			fmt.Fprintf(os.Stderr, "warning: %s\n", message)
		} else {
			emitSyncEvent(ctx, map[string]any{"event": "sync_warning", "resource": "tags", "reason": reason, "message": message})
		}
		return syncResult{Resource: "tags", Incomplete: message, Duration: time.Since(started)}
	}
	if err != nil {
		return failTagSnapshot(ctx, db, err, started)
	}
	var emptyConfirmed bool
	if len(tags) == 0 {
		emptyConfirmed, err = confirmEmptyTagSnapshot(ctx, c, db, first.version)
		if err != nil {
			return failTagSnapshot(ctx, db, err, started)
		}
	}

	var reaped int
	err = trackSyncRowChanges(ctx, db, func() []syncRowRef {
		refs := make([]syncRowRef, 0, len(tags))
		for id := range tags {
			refs = append(refs, syncRowRef{resource: "tags", id: id})
		}
		return refs
	}, func(ctx context.Context) error {
		var err error
		reaped, err = db.PublishTagSnapshotContext(ctx, plane, first.version, tags, emptyConfirmed)
		return err
	})
	if err != nil {
		return failTagSnapshot(ctx, db, err, started)
	}
	syncChangeTrackerFrom(ctx).addDeleted("tags", reaped)
	if humanFriendly && reaped > 0 {
		fmt.Fprintf(os.Stderr, "  reaped %d tags row(s) for tags that no longer exist\n", reaped)
	}
	return completeTagSnapshot(ctx, len(tags), started)
}

func confirmEmptyTagSnapshot(ctx context.Context, c syncVersionHeaderHTTPClient, db *store.Store, version int) (bool, error) {
	names, err := db.TagSnapshotEmptyProbeNamesContext(ctx)
	if err != nil {
		return false, err
	}
	for _, name := range names {
		// A name containing the OR operator cannot prove absence with this filter.
		if strings.Contains(name, "||") {
			return false, fmt.Errorf("cannot probe mirrored tag %q as a literal item filter", name)
		}
		body, probeVersion, header, err := c.GetWithVersionAndHeaderContext(ctx, "/items",
			map[string]string{"tag": zoteroLiteralTagQuery(name), "limit": "1"}, "Total-Results")
		if err != nil {
			return false, fmt.Errorf("probing items for mirrored tag %q: %w", name, err)
		}
		if probeVersion != version {
			return false, fmt.Errorf("probing items for mirrored tag %q: library version changed from %d to %d", name, version, probeVersion)
		}
		total, present, err := parseTotalResults(header)
		if err != nil {
			return false, fmt.Errorf("probing items for mirrored tag %q: %w", name, err)
		}
		if !present {
			return false, fmt.Errorf("probing items for mirrored tag %q: missing Total-Results", name)
		}
		rows, err := decodeListPage[json.RawMessage](body, "tag item probe")
		if err != nil {
			return false, fmt.Errorf("probing items for mirrored tag %q: %w", name, err)
		}
		if total > 0 || len(rows) > 0 {
			return false, fmt.Errorf("the tag listing is empty but live items carry mirrored tag %q", name)
		}
	}
	return len(names) > 0, nil
}

func failTagSnapshot(ctx context.Context, db *store.Store, err error, started time.Time) syncResult {
	if ctx.Err() == nil {
		if stateErr := db.RestartTagSnapshotContext(ctx); stateErr != nil {
			err = errors.Join(err, fmt.Errorf("marking tag sync incomplete: %w", stateErr))
		}
	}
	err = degradedErr(fmt.Errorf("tag sync incomplete (no rows stored or reaped): %w", err))
	return syncResult{Resource: "tags", Err: err, Duration: time.Since(started)}
}

func completeTagSnapshot(ctx context.Context, count int, started time.Time) syncResult {
	elapsed := time.Since(started)
	if !humanFriendly {
		emitSyncEvent(ctx, map[string]any{"event": "sync_complete", "resource": "tags", "total": count, "duration_ms": elapsed.Milliseconds()})
	}
	return syncResult{Resource: "tags", Count: count, Duration: elapsed}
}

// readPlaneKeySet verifies one unfiltered, unpaginated key response. Its
// absences are deletion evidence only if the distinct key count matches
// Total-Results from the same response.
func readPlaneKeySet(ctx context.Context, c syncHeaderHTTPClient, path string) (map[string]bool, error) {
	data, totalHeader, err := c.GetWithHeaderContext(ctx, path, map[string]string{"format": "keys"}, "Total-Results")
	if err != nil {
		return nil, err
	}
	return verifiedKeySet(data, totalHeader)
}

// verifiedKeySet parses a key listing and holds it to its Total-Results.
func verifiedKeySet(data json.RawMessage, totalHeader string) (map[string]bool, error) {
	total, present, err := parseTotalResults(totalHeader)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, errors.New("key listing has no Total-Results")
	}
	keys, ok := parsePlaneKeySet(data)
	if !ok {
		return nil, errors.New("invalid key listing")
	}
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		seen[k] = true
	}
	if len(seen) != total {
		return nil, fmt.Errorf("Total-Results %d does not match the %d distinct keys sent", total, len(seen))
	}
	return seen, nil
}
func parsePlaneKeySet(data json.RawMessage) ([]string, bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, true
	}
	if trimmed[0] == '[' || trimmed[0] == '{' {
		return nil, false
	}
	var keys []string
	for _, line := range bytes.Split(trimmed, []byte{'\n'}) {
		key := string(bytes.TrimSpace(line))
		if key == "" {
			continue
		}
		if err := validateKeyArg("item", key); err != nil {
			return nil, false
		}
		keys = append(keys, key)
	}
	return keys, true
}

// reapProbe caches one member's plane state so an item shared by several
// absent collections is fetched at most once per sync.
type reapProbe struct {
	fetched   bool
	ok        bool // fetch succeeded with a parseable object
	notFound  bool // the plane 404s the member
	obj       json.RawMessage
	fetchErr  error
	readable  bool // no deletion marker; a marked key is gone locally
	canUpsert bool // no local trash row; the lifecycle tie would kill the live row
	upserted  bool
}

// reapProbes carries classifyAbsentCollections' per-member fetch cache and
// trash-row guard to refreshReapedCollectionMembers within one
// reconciliation. Both run sequentially inside reconcileIncrementalSync.
type reapProbes struct {
	byKey   map[string]*reapProbe
	inTrash map[string]bool
	members map[string][]string // nil if membership could not be read
	// named are the absent collections a probed member still names on the
	// plane: they are in the desktop's trash.
	named map[string]bool
}

// forMember shares the deletion-marker check between classification and repair.
// A marker read error is not evidence that the item was deleted.
func (probes *reapProbes) forMember(db *store.Store, key string) (*reapProbe, error) {
	if p := probes.byKey[key]; p != nil {
		return p, nil
	}
	deleted, err := db.PendingDeletion("items", key)
	if err != nil {
		return nil, fmt.Errorf("checking deletion marker for item %s: %w", key, err)
	}
	p := &reapProbe{readable: !deleted, canUpsert: !deleted && !probes.inTrash[key]}
	probes.byKey[key] = p
	return p, nil
}

// absentCollectionMembers finds witnesses in one scan of the mirror. A scan
// per erased collection is quadratic when a large collection tree disappears.
func absentCollectionMembers(ctx context.Context, db *store.Store, absent []string) (map[string][]string, error) {
	keys, err := json.Marshal(absent)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT ce.value, r.id
		FROM resources r, json_each(r.data, '$.data.collections') ce
		WHERE r.resource_type = 'items' AND ce.value IN (SELECT value FROM json_each(?))`, string(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members := map[string][]string{}
	for rows.Next() {
		var collection, item string
		if err := rows.Scan(&collection, &item); err != nil {
			return nil, err
		}
		members[collection] = append(members[collection], item)
	}
	return members, rows.Err()
}

// classifyAbsentCollections splits mirrored collections absent from the key
// listing into confirmed-erased and spared. An absent collection with
// mirrored live members is probed: the first usable member is fetched, and
// if the plane object still names the collection it is merely trashed —
// spared with its links intact (a later restore then needs no repair). Any
// fetch error spares too, so a transient failure retries next sync instead
// of reaping on doubt. With no usable member (none, all locally deleted, or
// all gone on the plane) the row is still reaped — an empty collection has
// no links to break and restore resurrects the row — but no member links are
// touched without confirmation.
func classifyAbsentCollections(ctx context.Context, c syncHTTPClient, db *store.Store, absent []string, out *incrementalReapOutcome) (confirmed, spared []string, probes *reapProbes) {
	sort.Strings(absent)
	probes = &reapProbes{byKey: map[string]*reapProbe{}, inTrash: map[string]bool{}, named: map[string]bool{}}
	membersByCollection, err := absentCollectionMembers(ctx, db, absent)
	if err != nil {
		out.warn(ctx, "collections", fmt.Sprintf("could not find items listing deleted collections: %v; kept them", err))
		return nil, absent, probes
	}
	probes.members = membersByCollection
	guarded, err := db.KeysWithCollections(ctx, "items-trash", absent)
	if err != nil {
		// The trash-row guard is lost; lifecycle arbitration in the normal
		// upsert path is the backstop, same as any sync pass.
		out.warn(ctx, "items", fmt.Sprintf("could not read trashed items listing a deleted collection: %v", err))
	}
	for _, k := range guarded {
		probes.inTrash[k] = true
	}
	fetchProbe := func(key string, p *reapProbe) {
		if p.fetched || !p.readable {
			return
		}
		p.fetched = true
		p.obj, p.fetchErr = readOneByKey(ctx, c, "/items", key)
		out.requests++
		p.notFound = p.fetchErr == nil && p.obj == nil
		p.ok = p.fetchErr == nil && p.obj != nil
	}
	var fetchFailed int
	var firstFetchErr error
collections:
	for _, id := range absent {
		if err := ctx.Err(); err != nil {
			return confirmed, spared, probes
		}
		members := probes.members[id]
		sort.Strings(members)
		reparented := false
		for _, m := range members {
			p, probeErr := probes.forMember(db, m)
			if probeErr == nil {
				if !p.readable {
					continue
				}
				fetchProbe(m, p)
				if p.fetchErr != nil && syncLibraryGuardFrom(ctx).refused() != nil {
					return nil, absent, probes
				}
				probeErr = p.fetchErr
			}
			if probeErr != nil {
				fetchFailed++
				if firstFetchErr == nil {
					firstFetchErr = probeErr
				}
				spared = append(spared, id)
				continue collections
			}
			if p.notFound {
				continue
			}
			lists, ok := planeCollections(p.obj)
			if !ok {
				fetchFailed++
				p.fetchErr = fmt.Errorf("unparseable item %s", m)
				if firstFetchErr == nil {
					firstFetchErr = p.fetchErr
				}
				spared = append(spared, id)
				continue collections
			}
			if lists == nil {
				// A child can be repaired but cannot witness an erase.
				reparented = true
				continue
			}
			if lists[id] {
				// The plane still names the collection: trashed, not
				// erased. Keep the row and every link; restore needs no
				// repair because nothing was stripped.
				spared = append(spared, id)
				probes.named[id] = true
			} else {
				confirmed = append(confirmed, id)
			}
			continue collections
		}
		if reparented {
			fetchFailed++
			if firstFetchErr == nil {
				firstFetchErr = fmt.Errorf("every readable member of %s moved under a parent item", id)
			}
			spared = append(spared, id)
			continue
		}
		// No usable witness (no live members, all locally deleted, or all
		// gone on the plane): the row is still reaped below, but no member
		// links are touched without confirmation.
	}
	if fetchFailed > 0 {
		out.warn(ctx, "collections", fmt.Sprintf("could not probe %d collection(s) absent from the listing (first error: %v); kept them for the next sync", fetchFailed, firstFetchErr))
	}
	return confirmed, spared, probes
}

// planeCollections returns the collection set a plane item object names.
// A child without the field returns nil, true, distinct from an empty set.
func planeCollections(raw json.RawMessage) (map[string]bool, bool) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, false
	}
	data, ok := obj["data"].(map[string]any)
	if !ok {
		return nil, false
	}
	if _, present := data["collections"]; !present {
		// A member moved under a parent has no collections field.
		parent, _ := data["parentItem"].(string)
		return nil, parent != ""
	}
	colls, ok := data["collections"].([]any)
	if !ok {
		return nil, false
	}
	out := make(map[string]bool, len(colls))
	for _, entry := range colls {
		s, ok := entry.(string)
		if !ok {
			return nil, false
		}
		out[s] = true
	}
	return out, true
}

// reapMemberBatchSize caps one /items repair fetch: Zotero accepts up to 50
// itemKey values per request.
const reapMemberBatchSize = 50

// refreshReapedCollectionMembers refetches by key every mirrored live item
// that still lists a confirmed-erased collection, so its data.collections
// matches the plane. Probe-fetched objects are reused, and the rest are
// fetched via /items?itemKey= in batches of up to 50, so N members cost at
// most ceil(N/50) requests plus the earlier probes; the desktop adds the reads
// readByKey needs for members its listing leaves out. Batches are upserted
// through the normal batch path, which replays pending field writes and
// drops rows carrying a deletion marker — a member deleted locally is
// skipped before any request. Equal versions still land (the store guard is
// >=), which is exactly the unchanged-version case that motivated this
// repair.
//
// It reports whether every member was either refreshed or deliberately
// skipped: false means a lookup, fetch, upsert or cancellation left some
// member's links unrepaired, and the caller must then keep the collection
// rows so the next sync rediscovers the work.
//
// Rows the mirror cannot arbitrate are left for the normal sync: a member
// with local trash state (the tie would kill the just-confirmed live row),
// and a member the plane no longer returns (gone; the next full pass reaps
// the row). A member the plane reports trashed is stored as trash.
func refreshReapedCollectionMembers(ctx context.Context, c syncHTTPClient, db *store.Store, reaped []string, probes *reapProbes, out *incrementalReapOutcome) bool {
	members, err := db.KeysWithCollections(ctx, "items", reaped)
	if err != nil {
		out.warn(ctx, "items", fmt.Sprintf("could not find items listing an erased collection: %v; kept the collection row so the next `zotio sync` retries the repair", err))
		return false
	}
	if probes == nil {
		probes = &reapProbes{byKey: map[string]*reapProbe{}, inTrash: map[string]bool{}}
	}
	guarded, err := db.KeysWithCollections(ctx, "items-trash", reaped)
	if err != nil {
		out.warn(ctx, "items", fmt.Sprintf("could not read trashed items listing an erased collection: %v", err))
	} else {
		for _, k := range guarded {
			probes.inTrash[k] = true
		}
	}
	sort.Strings(members)
	// Partition members into probe-cached objects (no new request), keys to
	// fetch in itemKey batches, and skips. Each member lands in exactly one.
	type pendingRefetch struct {
		key   string
		obj   json.RawMessage
		probe *reapProbe
	}
	var cached []pendingRefetch
	var fetchQueue []string
	var failed int
	var firstErr error
	for _, key := range members {
		if err := ctx.Err(); err != nil {
			return false
		}
		p, probeErr := probes.forMember(db, key)
		if probeErr == nil && p.canUpsert {
			// A failed probe for another collection is not a missing item.
			probeErr = p.fetchErr
		}
		if probeErr != nil {
			failed++
			if firstErr == nil {
				firstErr = probeErr
			}
			continue
		}
		if !p.readable || !p.canUpsert {
			out.membersSkipped++
			continue
		}
		if p.upserted {
			continue
		}
		if p.fetched {
			if p.ok {
				cached = append(cached, pendingRefetch{key: key, obj: p.obj, probe: p})
			} else {
				out.membersSkipped++
			}
			continue
		}
		fetchQueue = append(fetchQueue, key)
	}
	upsertRefetches := func(batch []pendingRefetch) {
		var live, trashed []json.RawMessage
		for _, r := range batch {
			if planeItemTrashed(r.obj) {
				trashed = append(trashed, r.obj)
			} else {
				live = append(live, r.obj)
			}
		}
		for _, state := range []struct {
			resource string
			objs     []json.RawMessage
		}{{"items", live}, {"items-trash", trashed}} {
			if len(state.objs) == 0 {
				continue
			}
			if _, _, uerr := upsertResourceBatch(ctx, db, state.resource, state.objs); uerr != nil {
				failed += len(batch)
				if firstErr == nil {
					firstErr = uerr
				}
				return
			}
		}
		for _, r := range batch {
			r.probe.upserted = true
		}
		out.membersRefreshed += len(batch)
	}
	for start := 0; start < len(cached); start += reapMemberBatchSize {
		if err := ctx.Err(); err != nil {
			return false
		}
		end := start + reapMemberBatchSize
		if end > len(cached) {
			end = len(cached)
		}
		upsertRefetches(cached[start:end])
	}
	reader := &keyReader{c: c}
	for start := 0; start < len(fetchQueue); start += reapMemberBatchSize {
		if err := ctx.Err(); err != nil {
			return false
		}
		end := start + reapMemberBatchSize
		if end > len(fetchQueue) {
			end = len(fetchQueue)
		}
		chunk := fetchQueue[start:end]
		found, rerr := reader.read(ctx, "/items", "itemKey", map[string]string{"includeTrashed": "1"}, chunk, 0)
		out.requests++
		if rerr != nil {
			if syncLibraryGuardFrom(ctx).refused() != nil {
				return false
			}
			failed += len(chunk)
			if firstErr == nil {
				firstErr = rerr
			}
			continue
		}
		var batch []pendingRefetch
		for _, id := range chunk {
			raw, ok := found[id]
			if !ok {
				// Gone on the plane; the next full pass reaps the row.
				out.membersSkipped++
				continue
			}
			p := probes.byKey[id]
			p.fetched = true
			p.obj = raw
			p.ok = true
			batch = append(batch, pendingRefetch{key: id, obj: raw, probe: p})
		}
		upsertRefetches(batch)
	}
	if failed > 0 {
		out.warn(ctx, "items", fmt.Sprintf("could not refresh %d item(s) that listed an erased collection (first error: %v); kept the collection row so the next `zotio sync` retries the repair", failed, firstErr))
		return false
	}
	if out.membersRefreshed > 0 && humanFriendly {
		fmt.Fprintf(os.Stderr, "  refreshed %d item(s) that listed an erased collection\n", out.membersRefreshed)
	}
	return true
}

// warn records an incomplete reconciliation without changing sync's warning
// output or exit policy.
func (out *incrementalReapOutcome) warn(ctx context.Context, resource, message string) {
	out.incomplete = true
	if humanFriendly {
		fmt.Fprintf(os.Stderr, "warning: %s\n", sanitizeErrorForTerminal(message))
		return
	}
	emitSyncEvent(ctx, struct {
		Event    string `json:"event"`
		Resource string `json:"resource"`
		Reason   string `json:"reason"`
		Message  string `json:"message"`
	}{
		Event:    "sync_anomaly",
		Resource: resource,
		Reason:   "incremental_reap_skipped",
		Message:  message,
	})
}
