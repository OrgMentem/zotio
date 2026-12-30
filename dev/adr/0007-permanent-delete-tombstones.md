# ADR 0007 — Permanent deletes are tombstoned in `pending_writes`

- **Status:** Accepted (2026-09-03); extended 2026-09-05 with the inverse propagation window; amended 2026-12-10 by ADR 0013 (a mirror fed by the Web API reads the `/deleted` feed; create and update markers gain three confirmation rules; delete markers are unchanged).
- **Scope:** `Store.ReapMirroredItem`, `Store.SweepMissing`, `Store.PendingDeletion` and the `pending_writes` table in `internal/store/store.go`; `reconcilePendingWrites` in `internal/cli/pending_writes.go`; the `item_delete` write-through path and `classifyWritePlaneAbsence` in `internal/cli/write_through.go`; the write-plane 404 classification in `internal/cli/items_delete.go`.
- **Deciders:** enieuwy.

## Amendment 2026-12-30 — confirm the item, not its listing

This replaces the independent retirement rules in decisions 5 and 9 and the
incremental trash amendment. An item can move to the trash and back on the
desktop before the desktop sees a permanent delete. Absence from either
listing alone proves nothing about the other one. A later move can bring
the item back through the listing whose marker the sweep retired.

Sync keeps both deletion markers. Before it reads items, it restores a missing
half left by an older sweep. A full pass that verifies both listings checks
the absent keys again, including the trash, because an item can move between
the two reads. Only then does it retire both markers in one transaction.
An ordinary trash sweep no longer confirms a permanent deletion. A quiet
mirror can therefore carry the pair until the next full pass. A confirmed
create or a child that moved away from the deleted parent still supersedes
the deletion as before.

## Context

zotio's two planes are asymmetric by design. Reads go to Zotero's **local
desktop API**, which zotio only reads and which has no `/deleted` feed. Writes are
auto-routed to **api.zotero.org**, and they reach the desktop only when Zotero
itself next syncs. Every locally-applied write therefore spends a window —
normally seconds to minutes — being invisible to the plane `sync` reads from.

For a field change that window is already handled. Write-through replays the
applied change onto the mirror, records a **pending-write marker** holding the
serialized `[]mutation.Change`, and `reconcilePendingWrites` re-applies those
changes on top of each row the read plane reports. When replaying becomes a
no-op the plane has caught up and the marker is dropped; `pendingWriteTTL`
(7 days) is the backstop for a write that never propagates.

A **permanent delete** has the same window and no field to replay, and nothing
covered it. `reapMirroredItem` removed the live row, the trash row and both FTS
documents, and — before this decision — deleted the marker as well. The marker
table had no way to express "this key no longer exists", so `reconcilePendingWrites`
could not suppress anything: any sync between the delete and Zotero syncing the
delete down re-inserted the purged item into `resources` from the read plane's
still-current listing. Offline reads, `search` and every mirror-derived count
then served an item that 404s on **both** planes, until a later full pass swept
it (finding `zotio-ec7c129c5d58bd24`).

Commit `8b22538` made the reap one transaction. That closed the torn
intermediate state — a reader observing the item gone from `items` while still
present in `items-trash` — and nothing else. The store's own comment said so.

## Decision

**A permanent delete writes a deletion marker into `pending_writes`, in the same
transaction as the reap, and the sync reconciliation drops any read-plane row
whose key carries one.**

1. **`pending_writes` gains a `deleted` flag; the initial schema migration is
   7-to-8.** The current stamp is 9, as recorded in the amendment below.
   `deleted = 1` reclassifies the row from "these changes are applied but
   unconfirmed" to "this key is gone but unconfirmed"; `changes` stays `'[]'`,
   because a deletion is not expressible as a field change. Adding the column is
   mechanically additive (`INTEGER NOT NULL DEFAULT 0`, applied to existing
   databases by `ensureColumn` in `backfillColumns`, which is the whole 7-to-8
   migration — there is no accompanying data repair), but it is **not** a
   compatible addition, and the bump is load-bearing rather than bookkeeping.
   An older binary passes the version guard when the stamp is still 7, reads the
   table with a `SELECT` that omits the column, and therefore reads a deletion
   marker as a field-change marker carrying an empty change set. Its reconcile
   then replays nothing and stores the read-plane row the marker exists to
   suppress: the resurrection bug returns, silently, on any machine where an
   older zotio is still on `PATH` — a normal state during a staged rollout.
   Version 8 turns that into the loud refusal `store.go` and
   `readiness.go` already implement for a database newer than the binary.
   Reinterpreting an existing row is a shape change, not an addition.

2. **The marker is written by the reap, not after it.** `ReapMirroredItem`
   interleaves `reapResourceLocked` and `markPendingDeletionLocked` for `items`
   and `items-trash` inside one transaction under `writeMu`. There is no instant
   at which the rows are gone and the suppression is not yet in force. Both
   canonical resources get a marker because both listings keep reporting the key:
   `/items` during the lag, and `/items/trash` when the item was trashed before
   it was purged.
   The reap follows the server's erase cascade: every mirrored descendant of the
   key (child notes and attachments, and the annotations of those attachments),
   in `items` and `items-trash` alike, is reaped and marked in the same
   transaction (`mirroredItemDescendantsLocked`). The read plane keeps listing
   the destroyed children exactly as it keeps listing the parent, and no
   incremental sync reaps items, so without the cascade they stayed live in
   offline reads, search and counts until `sync --full`.
   That transaction commits on a connection set to `synchronous=FULL`
   (`withDurableTx`), so an acknowledged reap survives a power loss; the rest
   of the store keeps `synchronous=NORMAL`. Under NORMAL, a WAL commit not yet
   synced could be rolled back on recovery while the remote delete stands, and
   the next sync would accept the stale desktop row.

3. **A deletion outranks a field change for the same key.** One envelope can
   carry both, and the order inside it is not the store's to choose, so
   `RecordPendingWrite`'s upsert skips a row with `deleted = 1`. For field
   changes the marker accumulates instead of being replaced: a second write to
   an item whose first write is still unconfirmed appends its changes to the
   marker's list (`recordPendingWriteTx`), so a sync inside the lag window
   replays both onto the stale read-plane row, and the marker clears only once
   replaying the whole list is a no-op.

4. **`reconcilePendingWrites` drops the row.** A listed key with a live deletion
   marker is removed from the page before it is stored, per key — every other row
   the plane reported still lands. Rows reaped by `ReapResource` and
   `SweepMissing` get **no** marker: those reaps act on evidence that the read
   plane already stopped reporting the key, so a marker there would suppress
   nothing and only leak.

5. **Confirmation is the mirror image of the field case, and belongs to
   `SweepMissing`.** For a field write, the read plane *carrying* the change
   proves it landed. For a delete, the read plane *no longer listing* the key
   proves it landed — and only a pass that could have observed **every** object
   can establish that, because absence in any narrower pass means "not
   reported", not "gone". So `SweepMissing` retires every deletion marker of the
   swept resource whose key is absent from the pass's seen-set, in the same
   transaction as its reaps, and nothing else confirms.

6. **The sweep requires total observation, verified counts, and an order that
   edits cannot change.** `--full` states the user's intent but does not prove
   those properties. `syncResource` requires all five conditions:

   - **The requests do not exclude objects.**
     `syncRequestObservesEveryObject` allows pagination (`limit`, `start`) and
     ordering (`sort`, `direction`). All other parameters disable the sweep,
     including future parameters and `since`.
   - **Pagination reaches the end** (`completedNaturally`). An unfiltered pass
     stopped by `--max-pages` still observes only a prefix, so it cannot sweep.
   - **Server counts agree with the walk** (`countsVerified`).
     `pageTotals` in `internal/cli/sync_total.go` requires `Total-Results` on
     every page, a constant total, and a final offset equal to that total.
     Global schema resources return one unpaginated response without this
     header, so they are exempt.
   - **Edits cannot move unseen objects into an already-read prefix**
     (`orderVerified`). Full item walks request `sort=dateAdded&direction=asc`
     on both planes. Edits change `dateModified` and version, but not
     `dateAdded`. Other resources need a complete one-page listing or the
     unpaginated schema response. If an API rejects the item sort, sync retries
     without it, and that walk cannot sweep. The count check remains
     necessary because additions and deletions can still move offsets.
   - **The pages come from one snapshot** (`snapshotVerified`). A multi-page
     walk needs one unchanged `Last-Modified-Version`, and the walk must see as
     many distinct keys as `Total-Results` reports.

   When an unfiltered, complete `--full` walk of an item resource fails the
   count, order or snapshot condition, sync reads one `format=keys` listing
   (`readPlaneKeySet`). If its key count matches its `Total-Results`, the sweep
   uses that listing instead of the walk. Otherwise there is no sweep.

7. **`--full --since-version N` runs without sweeping, and says so.** It is not refused.
   The sweep is the only part of `--full` that requires a total observation;
   cursor reset, stored-version invalidation and authoritative re-fetch of the
   selected objects are all coherent under a `since` filter, so refusing the
   whole request to withhold one component would deny a meaningful ask, break a
   combination the flags already accept, and follow no precedent — `--latest-only`
   plus `--since-version` already resolves by warning and degrading, not by erroring. But
   silence was the actual defect: a filtered pass masqueraded as a complete one.
   So a skipped sweep prints a warning naming the resource, why it was skipped,
   and the command that does reap (`zotio sync --full` without `--since-version`).

   Other skipped sweeps also name the missing evidence:

   - `sweep_skipped_unverified_total` means the API omitted `Total-Results`.
     Run `zotio sync --full` against an API that supplies it on every page.
     `TestFullSyncSkipsSweepWithoutTotalResults` pins this behavior.
   - `sweep_skipped_unverified_snapshot` means nothing proved that the walk was
     one snapshot: the library changed during a multi-page walk, the API sent no
     `Last-Modified-Version` (the desktop omits it), or the walk saw a different
     number of keys than `Total-Results`. For item resources the `format=keys`
     listing failed too.
   - `sweep_skipped_unstable_order` means the API rejected the stable item
     sort, or another resource required multiple pages without a stable order.
     Use an API that supports the stable item sort, or a complete one-page
     listing for other resources.

   `TestFullSyncKeepsItemEditedDuringWalk` proves that an edit in the unread
   suffix preserves both the live mirror row and its pending-write marker.
   `TestFullSyncSkipsSweepWhenStableOrderUnsupported` pins the fallback.

8. **A deletion marker retires on confirmation, or on a confirmed create of the
   same key, and on nothing else. There is no TTL backstop.** The marker is
   written only after `deleteWithVersionGuard`
   reports the delete applied, so the key is gone on the authoritative plane.
   Retiring the marker on a clock would let elapsed time overrule that confirmed
   fact, and it would do so in precisely the situation the marker exists for: a
   desktop that has not synced, whose read plane keeps listing an item the cloud
   says is gone. Restoring the row there puts a ghost into offline reads and
   `search`, and a warning does not undo a ghost. So the marker stays until a
   total-observation pass stops listing the key.

   The one other retirement is newer evidence, not a clock: when write-through
   mirrors a create the write plane confirmed (`CreateMirroredItem`, reached from
   `mirrorCreatedItem`), it clears the key's markers for both canonical resources
   in the same transaction that publishes the row. Left in place, the marker
   would make `reconcilePendingWrites` drop an object that now exists. Zotero
   mints item keys and does not reuse them, so no ordinary create reaches this
   path; it is defensive, deliberately kept, and pinned by
   `TestCreateMirroredItemRetiresDeletionMarkerAtomically` and
   `TestMirrorCreatedItemRetiresADeletionMarkerForTheSameKey`. It does not make
   `SweepMissing` any less the only thing that *confirms* a delete (decision 5).

   The TTL survives as a **diagnostic only**. Past `pendingWriteTTL`,
   `checkPendingWriteAges` warns that a confirmed delete has not propagated,
   names the key, and says what to check (the Zotero desktop is not syncing). It
   changes no state. A field-change marker keeps the old rule and is retired at
   the TTL, because it holds a local guess that may never converge, and yielding
   to the read plane there contradicts nothing the write plane asserted.

   Both halves are age-driven, so neither can be tested per-row inside
   `reconcilePendingWrites`, which only ever inspects keys a fetched page
   contained. A marker guards precisely the row the read plane is not
   reporting, and a sync with nothing to report returns an **empty page** that
   breaks out of the paging loop before the reconciliation runs at all — the
   common case on a quiet installation. `syncResource` therefore calls
   `checkPendingWriteAges` unconditionally, once per resource, **before** it
   fetches anything: before, so an expired field marker does not hold the mirror
   against the very pass that retires it. It retires; it never confirms.

9. **Growth is two rows per reaped key (one for `items`, one for
   `items-trash`; see decision 2): the deleted item and each mirrored
   descendant the reap cascades to, each retired by the next total-observation
   pass of its own resource.** `pending_writes` is keyed on
   `(resource_type, id)`, so the paired markers are distinct rows, and each
   retires independently when a complete pass of that resource stops listing the
   key. One resource's completed pass therefore does not lift the suppression
   the other resource still needs. Count pending deletions in marker rows, not
   in deleted items. For a user whose desktop syncs, that is a handful
   of rows for minutes. For a user whose desktop never syncs again, the rows
   persist indefinitely, and that is the correct trade: each one suppresses a
   row that genuinely no longer exists, so the cost of keeping it is a
   `pending_writes` row and the cost of dropping it is a ghost in every offline
   read, search result and mirror-derived count. `doctor` already reports
   `pending_writes`, which is where a count of long-unconfirmed deletions would
   naturally belong; that is not built here.

### Interaction with ADR-0005

Nothing here weakens the single-writer contract. The marker lives in the SQLite
mirror, which ADR-0005 classifies as a concurrent-read subsystem: readers stay
lock-free under WAL and take no writer lock. The reap and the sweep are store
mutations serialized on `writeMu` inside one transaction each, and the CLI
commands that reach them (`items delete`, `sync`) already acquire the
installation-scope writer lock before their first state read, because a remote
library mutation is derivation-dependent. Suppression is a *sync-path* decision,
deliberately not enforced inside `UpsertKeyed`/`UpsertBatch`: local write-through
must stay authoritative over the mirror, and pushing the check into the store's
unconditional upsert would make every local write consult a marker table it does
not need.

### Bound: a delete on an install that has never synced

`applyMirrorWriteThrough` opens the mirror through `openExistingStoreForWrite`,
which returns nil when the database **file** does not exist, and returns early.
So a permanent delete on a machine that has never synced writes no marker, and
the first sync can insert the stale read-plane row.

This is accepted, not fixed. Creating the database from the delete path is the
wrong trade: a command that removes something must not have "and now you have a
local mirror" as a side effect, and it would put store creation on a path with
no other reason to touch the store.

The honest bound, checked against the code rather than assumed:

- **At delete time nothing is harmed.** There is no mirror, so there is no
  offline read to poison and nothing mirrored to resurrect.
- **The first sync may store the row**, because the read plane still lists the
  item until Zotero syncs the delete down.
- **The row then survives until the next `zotio sync --full` without `--since-version`,
  which the user may never run.** Not "the first sync": a default `zotio sync`
  is not a full pass (`full` comes only from the `--full` flag), and
  `SweepMissing` is the only thing that can reap a row for an object that is
  gone, because the local desktop API implements no `/deleted` feed. This is
  true at HEAD too and is not a consequence of the observation gate.
- **Once landed, the row carries no marker**, so nothing suppresses it on later
  passes. The state is latent, not self-healing.
- **What the user sees** is an item they permanently deleted appearing in the
  first synced listing — which is what they would report as a bug.

This is one instance of a general property of the mirror, not a quirk of the
delete path: a default sync never sweeps, so any object that disappears upstream
outlives its object locally until a full pass. See the comment on
`TestSweepMissingReapsAbsentRows`, which already states that a full pass is the
only way zotio learns an object is gone.

Amendment 2026-09-25 (finding `zotio-e647c89d4ad919eb`): the bound above is
narrowed for collections and trash. An incremental `zotio sync` now fetches
two complete key listings (`/collections` and `/items/trash` with
`format=keys`, one small request each) and reaps mirrored rows absent from
them with `SweepMissing` semantics, then refetches by key the mirrored items
that listed a reaped collection — in `/items?itemKey=` batches of up to 50 —
since an erase does not bump member versions and the items pass would never
carry them. The listings are the documented text wire format
(newline-separated keys, empty body when empty; both planes return the full
set when `limit` is omitted, so one response is one consistent snapshot). A
listing is swept only with a present, numeric `Total-Results` header equal
to the parsed key count; a missing or mismatched header refuses the listing
like a parse failure, so a 200 with a swallowed body can never read as an
empty library. Deletion markers are respected throughout: the sweep
confirms markers the complete listing stopped carrying, and refetched rows
pass through `reconcilePendingWrites`.

Trash is not erase, and the listing cannot tell them apart: the desktop
omits trashed collections from `/collections` but keeps their member links
(trash only records the collection for restore), while erase deletes the
membership rows. An absent collection with mirrored live members is
therefore probed — one member fetched, spared with all links intact when
the plane still names the collection — so a trashed collection with a usable
live member witness is never reaped and its restore needs no repair. An absent
collection with no usable witness (none, all locally deleted, or all gone on
the plane) is still reaped, because an empty collection has no links to break,
and a later versioned collections sync resurrects the row on restore. Trash
rows are never edited: the mirror reflects the plane's last observation.
Item rows themselves, and every other resource, still need a full pass, as stated above.

`items delete` therefore emits a one-line stderr notice when the mirror does not
exist, naming what happened, what the user will see, and the remedy. That notice
lives in `write_through.go`, which this slice does not own.

### The inverse window: a key the read plane has and the write plane never had

Everything above reasons about one direction of the plane lag — a write that
landed on api.zotero.org and has not reached the desktop. Live testing of
0.24.0 exercised the other direction, which this ADR did not cover.

An item created through the **desktop connector** is born on the read plane. It
is mirrored immediately by `mirrorCreatedItem`, and api.zotero.org has never
heard of its key until Zotero syncs (~15-20s observed). A delete is routed to
the write plane, so it 404s for an item that is demonstrably alive. The same
404 also arrives for the opposite reason: a permanent delete this installation
already applied. One status code, three states, and one bare
`Error: GET /items/<key> returned HTTP 404: Item does not exist` was reported
for all of them. In run `20260905T113310Z-5c1f3af3` that told the operator the
permanent delete had failed while the mirror had already purged the row and
written its markers — the report and the mirror answering the same question
differently.

**Decision. Without `--ignore-missing`, a write-plane 404 on the delete path is
classified against the mirror, and the report agrees with the mirror state.**

1. **A deletion marker for the key means the 404 confirms a delete this
   installation already applied.** A marker is written only after the write
   plane reported the delete applied (decision 8), so the key is authoritatively
   gone there. The run is the idempotent no-op it actually is
   (`code: already_deleted`), and the mirror is left exactly as the applied
   delete left it: rows reaped, markers intact for the sync that still lists the
   key. Nothing about the ADR's confirmation lifetime changes — a repeat delete
   neither confirms nor retires a marker, because it observed one key, not every
   object.
2. **A live mirror row with no marker is the inverse window, and it stays a
   failure.** The item is alive on the read plane, so reporting success would be
   the false success `SDLDFA9W` produced (`dev/field-report-2026-08-08-walktest-4.md`). The mirror keeps its row and gets no
   marker: a marker asserts the write plane no longer has the key, and no write
   ever established that here. The error names the state and stderr carries the
   remedy (wait for Zotero to sync and retry; if it has already synced, the row
   is stale and `zotio sync --full` drops it).
3. **No mirror, no row and no marker is unchanged**: the plain 404 failure, as
   before. The classification reads the mirror only where the mirror is being
   maintained — it is gated on the same `mirrorWriteThrough` hook that gates
   write-through itself — because its purpose is agreement with the mirror, and
   where there is no mirror there is nothing to agree with. Every failure to
   read one answers "unknown": a permanent delete must not soften a 404 on a
   guess.

`--ignore-missing` is the one explicit exception to this classification: with the
flag set, a 404 reports a `no_op` (`code: already_deleted`) without consulting the
mirror, so a connector-born item that is still alive locally reads as already done.
That no-op is flag-driven risk acceptance for idempotent retries, not a
marker-confirmed delete, and it must never be treated as mirror-verified.

The reconciliation inside `deleteWithVersionGuard` is untouched and stays
sound. It treats a 404 from its post-write read as "applied", which is correct
**there** and only there: the pre-write version GET already proved the key was
on that plane moments earlier, so its absence can only mean the delete landed.
An inverse-window key never reaches that code — the version GET fails first.

## Consequences

- A sync inside the read-plane lag window can no longer resurrect a permanently
  deleted item, in either `items` or `items-trash`.
- `doctor`'s `pending_writes` count now includes outstanding deletions. That
  remains truthful — a pending delete is a local write Zotero has not synced down
  — and it makes the delete window visible instead of invisible.
- **The delivered lifetime, stated once.** A deletion marker lives until the
  first pass that observed every object of its resource stops listing the key.
  Nothing else retires it — there is no TTL backstop, and any earlier wording
  promising one is superseded. Past `pendingWriteTTL` the marker is reported,
  not removed. A field-change marker keeps the older lifetime: confirmed by a
  page that carries the write, or retired at the TTL.
- An installation whose desktop never syncs keeps its deletion markers
  indefinitely, and keeps suppressing rows for objects that genuinely do not
  exist. It is warned on every sync of the affected resource. That noise is the
  price of not serving a ghost.
- A filtered `--full` pass (`--full --since-version N`) reaps nothing and confirms
  nothing, and warns that it skipped the reap. That is a behaviour change for
  that combination: before, it reaped almost the whole mirror.
- The trash and restore paths are untouched. `mirrorTrashedItem` still keeps the
  live row (a trashed Zotero item still exists with `deleted=1`), and
  `RestoreMirroredItem` still reconstructs the live row from the cached trash
  payload. A restore cannot collide with a deletion marker: a purged key 404s on
  the write plane, so no restore write-through ever runs for one.
- `reconcilePendingWrites` may now return a **shorter** page than it received.
  Its caller (`upsertResourceBatch`) reports the stored count from that page, so
  a suppressed row is honestly counted as not stored.
- Live reads that cache their rows into the mirror (`writeThroughCacheForPath`
  in `internal/cli/data_source.go`, the default `auto` data source) use
  `Store.UpsertReadCacheContext` in `internal/store/cache_upsert.go`.
  The deletion-marker check and cache write share one write-locked transaction
  for `items` and `items-trash`, so a concurrent permanent delete cannot reopen
  the resurrection window. A marker lookup error rolls back the cache write
  rather than storing an unchecked page.
- The atomicity guarantee is now two-sided: the rows and the marker commit or
  roll back together, so no observer sees the live row gone with no marker
  written.
- **Mixed-version installations refuse unsupported schema stamps.** The
  initial tombstone migration raises the stamp from 7 to 8. Current binaries
  write 9 after the FTS repair described below. A binary that supports a lower
  version refuses both read-write and read-only opens with the existing
  "newer than supported version; upgrade the CLI binary" error.
  `backfillColumns` still adds the deletion-marker column during an upgrade
  from version 7; the open completes the later repair and stamps version 9.

## Alternatives considered

| Option | Why not |
|---|---|
| **Deletion marker in `pending_writes` (chosen)** | Reuses machinery that already exists and is tested: one marker table, one confirmation sweep, one doctor counter, one table the reap transaction already touches. The delete *is* an unconfirmed local write; the only thing missing was a way to say the write was a deletion. The clock is where the two kinds part company, and that difference is one column, not one table. |
| **A separate tombstone table** | Duplicates a lifetime that already exists. It would need its own insert path, its own TTL, its own clear-on-confirm sweep, its own doctor surface and its own tests, all parallel to `pending_writes` and free to drift from it — and it would still have to be written inside the reap's transaction and read at exactly the point `reconcilePendingWrites` already reads markers. A second table buys separation zotio has no use for: a key cannot simultaneously carry a field write and a deletion, so the two never need to coexist per row. |
| **Accept and document the window** | The window is user-visible data corruption, not a cosmetic lag: offline reads, `search`, `library health` and every mirror-derived count serve an item that 404s on both planes, and the reporter hit exactly this (933 mirrored top-level items against 929 real ones). Documenting it also does not bound it — without a full pass the resurrected row survives indefinitely. |
| **Enforce suppression inside `UpsertKeyed`/`UpsertBatch`** | Would make local write-through non-authoritative over its own mirror and put a marker lookup on every mirror write, to protect one caller (`sync`) that can check once per page. |
| **Retire the marker on any pass that omits the key** | Absence in an incremental pass means unchanged, not gone, so this clears the marker on the first sync after the delete — precisely when the plane is still lagging — and the next page resurrects the item. |
| **Retire a deletion marker at the TTL and restore the row** | This was the first design here, and it is wrong. The marker is written only after the write plane reported the delete applied, so the clock would overrule a confirmed fact — and it would fire in exactly the scenario the marker exists for, a desktop that has not synced, putting a purged item into offline reads and `search`. A warning does not undo a ghost. The clock stays as a diagnostic. |
| **Retire a deletion marker at the TTL and leave the row reaped** | Retires the only thing suppressing re-insertion while the read plane still lists the key, so the next page that reports it stores it. The marker's absence is not neutral; it is permission. |
| **Check the TTL per row, inside `reconcilePendingWrites`** | It only sees keys a fetched page contained, and a marker guards precisely the key the plane is not reporting. A quiet sync returns an empty page and breaks out before the reconciliation runs at all, so the field-marker TTL was never reached and an abandoned write pinned its row forever. It also reads as correct, which is why the age pass is separate and commented against being folded back in. |
| **Gate the sweep on the `--full` flag** | A flag names intent, not the property the sweep needs. `--full --since-version N` kept the flag true while every request narrowed the response, so the sweep reaped almost the whole mirror and confirmed every marker. |
| **Allowlist known narrowing params instead of default-deny** | Puts the next filter's author in charge of remembering to disable the sweep. Default-deny fails safe: an unrecognized param costs one skipped reap and a warning, while a missed one costs mirror rows and a reopened resurrection window. |
| **Refuse `--full --since-version N` as a contradiction** | Only the sweep needs a total observation; the rest of `--full` (cursor reset, stored-version invalidation, authoritative re-fetch of the selected objects) is coherent under a filter. Refusing would break a combination the flags accept today to withhold one component of it, and it has no precedent here: `--latest-only` plus `--since-version` warns and degrades. The defect was the silence, so the fix is the warning. |
| **Create the mirror from the delete path so a never-synced install gets a marker** | A command that removes something must not have "and now you have a local mirror" as a side effect, and it would put store creation on a path with no other reason to touch the store. The bound is documented instead, with a stderr notice at delete time. |
| **Keep reporting every write-plane 404 on the delete path as a plain error** | It answers three different states with one sentence, and for one of them the sentence is false. A key carrying a deletion marker is gone because this installation's own confirmed delete removed it, so the error contradicted the mirror it had itself purged; the operator who hit this read it as "the delete failed" and went looking for a live item. Correctness of a report is not cosmetic when the report is the only thing the operator can see. |
| **Treat any write-plane 404 as a reconciled success** | Reintroduces the false success `SDLDFA9W` produced. Inside the inverse window the item is alive on the read plane and the write plane has simply not heard of it yet; reporting the delete as done leaves an untouched item the operator believes is destroyed. Absence on one plane is not absence. |
| **Consult the read plane over HTTP instead of the mirror** | The mirror already holds both facts the classification needs, and one of them — a deletion marker — exists nowhere else: it is the record of what this installation confirmed with the write plane. A read-plane GET would add a request on a failure path, would need the desktop to be up to say anything, and still could not distinguish "already purged here" from "never existed". |
| **Reap the mirror whenever a delete is attempted, and let sync sort it out** | This is the shape the live evidence first suggested and it is the one thing that must not happen. A marker asserts that the write plane no longer has the key; written for a key that still exists, it suppresses a live item from offline reads, `search` and every mirror-derived count until a total-observation pass sweeps it. The status gate in `applyMirrorWriteThrough` (only `applied` items reach the reap) is what keeps that impossible, per item, so one key failing in a batch cannot reap another's row. |

## Validation

- Seeding a mirrored item, reaping it, then syncing against a read plane that
  **still lists that key** must leave `resources` without the row, for both
  `items` and `items-trash`, while every other row on the page is stored.
- Once a complete pass stops listing the key, the marker must be gone: no
  outstanding marker may leak into `doctor`'s count or suppress a later row.
- An incremental pass that omits the key must **keep** the marker.
- A deletion marker past its TTL must SURVIVE a sync, the purged row must stay
  out of `resources`, and a warning must name the key and the unpropagated
  delete. This is the assertion that pins the clock as a diagnostic; an earlier
  revision asserted the opposite.
- An expired FIELD marker must be retired by a sync that never sees its key,
  including a sync that fetches an empty page.
- `RecordPendingWrite` must not overwrite a deletion marker, and must still
  record normally for keys that carry none.
- The reap must roll the row deletions back when the marker insert fails, proving
  the two are one transaction in both directions.
- Trash and restore must be unaffected: `items trash` still sees what
  `items delete` trashed, and a restore still reconstructs the live row from the
  cached trash payload.
- A database stamped one version ABOVE this binary must be refused on both open
  paths — read-write and read-only — naming the version mismatch. The adjacent
  version is the case that matters; a far-future stamp does not prove the guard
  is strict.
- A database an older binary created (version 7, `pending_writes` without the
  column) must still open, gain the column, keep its existing markers as
  field-change markers, and be able to record a deletion marker afterwards.
- A deletion marker inside its TTL must also survive a sync that never sees its
  key. Absence is not confirmation, and that is what stops the age pass from
  being simplified into the confirmation pass.
- A marker whose `written_at` is NULL must never be retired by the age pass: an
  unrecorded clock is not an expired one.
- `--full --since-version N` must reap no rows, retire no markers, and warn that it
  skipped the reap; `--full` alone must still reap and still retire a confirmed
  marker, so the gate is not "never sweep".
- `--full --max-pages 1` over a multi-page resource must reap no rows and retire
  no markers, and must report itself incomplete.
- A repeat permanent delete against a write plane that 404s, for a key carrying
  a deletion marker, must report a no-op and must leave the mirror exactly as
  the applied delete left it: rows still reaped, both markers still present. It
  must dispatch no DELETE.
- A permanent delete against a write plane that 404s, for a key that is still
  mirrored and carries no marker, must FAIL, must keep the mirror row, and must
  write no marker. The error must name the mirrored row and stderr must name the
  connector propagation window.
- A permanent delete the write plane rejects outright (HTTP 500) must keep the
  mirror row and write no marker. A marker for a key that still exists is worse
  than no reap at all.

## Amendments

- **2026-10-26 — current schema stamp:** `StoreSchemaVersion` is 9.
  Version 9 reaps orphaned `resources_fts` rows from superseded `ftsRowID`
  schemes when the store opens. Those rows otherwise duplicate search results.
  The 7-to-8 column migration and the refusal of unsupported newer databases
  remain unchanged.
- **2026-10-26 — pass safety:** resume provenance includes the listing's
  `Total-Results` and first `Last-Modified-Version` header, separate from the
  checkpoint watermark. A resumed pass restarts at `start=0` if either value
  changes or cannot be confirmed, while keeping its original `since` and
  watermark. Equal totals alone do not prove unchanged offsets: deleting a
  prefix item and adding a suffix item can preserve the count.
  A rejected pass retains cursor `0` rather than clearing its cursor, so
  readiness checks still recognize an unfinished initial pass.
  Only completion clears that state; restarting changes no freshness timestamp.
  A completed, unfiltered full pass replaces the library-version checkpoint,
  including a lower version after a desktop restore at the same URL.
  An incremental pass that detects a lower version restarts as a full pass.
  For an empty desktop response without a version header, sync checks the
  complete, unfiltered `format=versions` snapshot before deciding whether to
  reset. That snapshot can trigger a reset but never advances the checkpoint.
  `TestSyncResumeRestartsUnverifiedOffsets`,
  `TestSyncTotalShiftDiscardsSavedOffset`, and
  `TestSyncVersionRegressionResetsCheckpoint` cover these cases.
- **2026-10-22:** `sync` registers the version filter as `--since-version`, not
  `--since` (commit `70c88db`). Command references in the active decisions above
  name the current flag. `since` still names the Web API query parameter that
  flag sends. Decision 9 originally said "one row per permanent delete", which
  contradicted decision 2 (a marker for each of `items` and `items-trash`); it
  now counts two rows.
- **2026-10-22:** the incremental collection reconciliation reaps a
  confirmed-erased collection **after** its members are repaired, not before
  (finding `zotio-aca1c81c9de802d0`). The mirrored collection row is the only
  durable record that member repair is owed, because an erase bumps no member
  version; committing the reap first lost that record if the process died, or a
  member refetch failed, before the repair. The row is now kept until every
  member that listed it was refreshed, so the next sync probes and repairs it
  again. A sync that does not include `items` keeps such a collection and warns
  instead of reaping it. The Amendment 2026-09-25 text above ("reaps mirrored
  rows absent from them ... then refetches by key") describes the earlier order.
  A failed probe for a member shared by two collections cannot confirm that
  member's repair. An unreadable deletion marker cannot confirm a deletion.
  Either error keeps the collection row so a later sync can retry.
- **2026-10-22:** field-change markers accumulate (finding
  `zotio-1cae2be097ce0be3`). The marker is the obligation to replay every
  write the read plane has not reported, so a second write to the same item
  extends its change list instead of replacing it; replacing let a sync inside
  the plane-lag window replay only the newest change onto the stale read-plane
  row and roll the earlier write back in the mirror. A later change
  **supersedes** the earlier entries it overrules, so the list stays bounded
  and never replays a value a newer write already replaced: a scalar field
  keeps only its latest change; tag and collection membership supersede **per
  value** (a later add or remove of V supersedes earlier ones for V); a
  whole-list replacement (`tags_set`, `collections_set`) supersedes every
  earlier change to that list. An entry the rule cannot read, and creator
  renames (relative to each other), are kept. A deletion marker still outranks
  every field change. A journal undo is the exception: it is a reconciliation
  against the live write-plane item, so the first write of an undo to an item
  **replaces** its marker with exactly what it sent (`mutation.Op.Reconciles`,
  `Store.ReconcileMirroredWrite`); later writes of the same undo to that item
  add to it, so no reversal loses its protection. Accumulating from the start would keep an entry the undo skipped (a field
  the user corrected after the run) and replay it over the user's edit on the
  next sync. The cost is that an unrelated write still unconfirmed on the read
  plane loses its marker entry when an undo touches the same item; the mirror
  row keeps it, and the next sync that carries the write on the read plane
  restores agreement.

  Accumulation widens what a marker can wrongly replay, because an entry now
  outlives the write that follows it. The write-through holds no live
  write-plane snapshot (only the mirror row and the changes), so the protection
  differs by kind. A **scalar** entry records `was`: the value the mirror held
  before the write, plus the values of every earlier write to that field it
  superseded. Replay skips a scalar entry when the read plane shows neither the
  written value nor a `was` value, because someone else changed the field after
  the write; the entry no longer pins the marker open, and the marker clears
  once the plane carries the remaining writes. **Membership** entries (tags,
  collections) have no such evidence: a plane without tag V looks the same
  whether it lags or the user removed V after the write, so an unconfirmed
  add/remove can be replayed over a later user edit until the plane confirms it
  or the TTL retires the marker. That window existed for a single write before
  and now also covers the item's earlier writes. Closing it needs the live item
  threaded to the write-through.

Amendment 2026-12-25 (the evidence an incremental sync needs before it keeps
or drops a row):

- **A purged trash row takes its erased children with it.** The trash key
  listing shows that the row is gone, not what was below it, and only that row
  hid the children. Before the sweep, the mirrored subtree of each departing
  row is read by key (`itemKey`, `includeTrashed=1`, 50 per request). Absent
  keys are reaped with their full text and get no deletion marker, since the
  plane already reports them gone; an unconfirmed write dropped with one is
  reported as `deleted_upstream`. Present keys (moved away, or the parent
  restored) are stored as read. The desktop also lists the unflagged children of
  trashed items in the trash, and restoring the parent does not change them, so
  there every departing row is read. Each batch of reads is swept, reaped and
  stored in one transaction; a failed read keeps its trash rows for the next
  sync. A key with an unconfirmed create is never reaped on absence.
- **A cascade marker records its parent.** This replaces "changes stays `'[]'`"
  in decision 1 for descendants only: their marker holds
  `{"cascadedFrom":"<parent>"}`. The mirrored link the cascade follows can be
  stale. A listed row whose `parentItem` differs from the recorded parent had
  moved before the delete: its markers retire and the row is stored. Keys
  cascaded below it are then read by key, found from the markers themselves, so
  a failed read is retried by any later sync. A present key is stored; an
  absent one gets a plain `'[]'` marker. A lagging plane shows the old parent
  and stays suppressed. That holds only while the mirror is not ahead of the
  plane: a descendant with an unconfirmed `parentItem` write (a merge moves
  children on the Web API) records `'[]'`. So does the key a delete names, and a
  cascade never replaces an existing `'[]'`. Markers written without a parent keep the earlier rule.
  Older binaries do not read `changes` on a deleted row, so no schema version
  change is needed.
- **An expired field marker takes the plane's copy with it.** Decision 8
  retired the marker and left the replayed value in the row, which no
  incremental pass rewrites when the object never changes again. Expiry now
  reads the expired keys by key and, in the transaction that retires the
  markers, replaces each row with the plane's copy at any version. It replaces
  both item states from one read, so it runs before the item passes start. A
  failed read keeps the markers. A key the plane does not return only loses its
  marker.
- **A desktop keyed listing never proves absence.** Its `itemKey` omits trashed
  items and what hangs below them, `includeTrashed` or not, and adds children
  nobody asked for; `collectionKey` and `searchKey` are ignored. On that plane
  the three rules above send no `limit`, ignore extra rows, and do not take a
  missing row for absence. An item key is absent when the complete `/items` and
  `/items/trash` key listings, both verified and at one library version, leave
  it out (the trash listing includes the children of trashed items). Every other
  missing key is read on its own, where only a 404 means absent.

## References

- ADR-0005 — Single-writer concurrency contract: the reap, the sweep and their
  commands stay inside it; readers remain lock-free.
- `dev/api-routing-contracts.md`: zotio only reads the local API, it has no
  `/deleted` feed, and Web API writes reach the desktop only on the next Zotero sync.
- Finding `zotio-ec7c129c5d58bd24`; commit `8b22538` (atomic reap, which closed
  the torn state only).
- **2026-12-25 — a moved listing must be read whole before the checkpoint
  advances.** A paged walk whose `Last-Modified-Version` changed, or was not
  reported, did not read one snapshot: a removal before a page boundary shifts
  an unchanged object into a page already read, and an insertion keeps
  `Total-Results` equal. The next incremental sync never returns that object.
  For items, trash, collections and saved searches, such a pass reads the key
  listing with its own filters (`format=keys`, with `since`), fetches by key
  (at most 50 per request) the listed objects the walk did not see, and stores
  them as pages, pending-write reconciliation included. A key the keyed read no
  longer returns was removed after the listing. If the listing or a keyed read
  fails, the pass keeps the previous checkpoint, restarts its cursor and is
  incomplete (exit 13). A resumed pass knows only its own keys, so it refetches
  the earlier prefix too, unless a new walk costs fewer requests: then it
  restarts its cursor and is incomplete. One-page and version-stable passes
  send no extra request. The desktop returns the children of a requested item
  and ignores `collectionKey` and `searchKey`, so there the keyed read sends no
  `limit` and ignores unrequested rows. A plane that reports neither
  `Total-Results` nor a version cannot be verified: the pass warns and
  advances. The sweep rules of decision 6 do not change.
- **2026-12-25 — a full pass sweeps saved searches by key listing.** Their
  listing has no edit-stable order, so a walk of more than one page skipped the
  sweep, and no other pass removes an erased saved search on the desktop.
  Decision 6's `format=keys` fallback now applies to them as it does to items.
  It applies to collections of more than one page too (ADR 0013, amendment
  2026-12-25). A full pass with a verified collection listing removes a
  collection that mirrored items name only after the items pass, and keeps it
  if that pass failed. If items still name it then, one member is read by key.
  A member that still names it shows the desktop trash, and the row goes.
  Otherwise the collection was erased during the run, and the row stays: the
  incremental reconciliation removes it after it has repaired the members.
- **2026-12-25 — desktop versions.** Decision 6 says that the desktop omits
  `Last-Modified-Version`. By its source it reports one on every list: Zotero 7
  and 9 the synced library version, which local edits do not change, Zotero 10
  and later a local change counter that started at 0 with the upgrade. So a
  stable version does not prove one snapshot on the desktop: a complete walk of
  more than one page there also reads the key listing, stores what the walk did
  not see, and sweeps from the listing. A version below the cursor makes `tail`
  start again from the current records, as `sync` restarts its pass.
