# ADR 0013 — Incremental sync on the Web API reads the deletion feed

**Status:** Accepted (2026-12-10). Amends ADR 0007 (pending-write markers).

## Context

An incremental sync asks each resource for objects changed `since` the stored
library version. A permanent deletion is not a change to any object, so it
never appears there. Measured on api.zotero.org:

- An item and a saved search were mirrored, then deleted by another client.
  The next `sync` succeeded and kept both. `items get --data-source local`
  still returned the item; the server answered 404. Only `sync --full`
  removed them. (Collections and the trash already had their own sweeps.)
- `GET /deleted?since=<version>` returns the keys of items, collections,
  searches and tags deleted after that version, with
  `Last-Modified-Version`. An item moved to the trash is not in it. The
  desktop local API has no such route.
- A key can come back: a snapshot restore creates objects under their
  archived keys.

Three related defects surfaced in the same runs:

- `sync --since-version N` on a resource that never completed a plain pass
  stamped the same completion evidence as a full sync. Every mirror reader
  then trusted a mirror that held only recent objects.
- A pending-write marker for an item that was created and then trashed never
  cleared: the read plane showed the object only under the trash.
- Local search and item lists returned items in the trash; live did not.

## Decision

**The feed is part of an incremental Web pass.**

- Resource passes on the Web plane defer their completion stamp. After all
  passes the run reads `/deleted?since=<lowest stored version>` once.
- A key that the feed names and the mirror holds is confirmed absent with a
  keyed read (`itemKey`, `collectionKey`, `searchKey`, at most 50 per
  request, answered at or above the feed's version) before it is removed. A
  key that exists again stays.
- Only the keys the feed names are removed. There is no cascade by parent
  link: Zotero lists every deleted descendant itself, and a child that moved
  to another parent must survive.
- A row is removed only if its recorded library is the feed's library.
- One transaction removes rows, full text and index entries and commits the
  deferred checkpoints. A checkpoint is the lower of the pass's own watermark
  and the feed's version, so nothing between the two is skipped.
- An unreadable feed (request failure, no version header, a version below
  `since`, a missing or non-array bucket, a failed keyed read) keeps every
  deferred checkpoint. The run is partial (exit 13) and the next run reads
  the same window.
- The desktop plane sends no feed request. The plane is decided by
  `isLocalZoteroAPI`, never by probing for a 404.
- `--full` runs skip the feed: the full sweep already proves absence.

**Markers (amends ADR 0007).** Delete markers keep the ADR 0007 rules
unchanged. For create and update markers:

- A listed object confirms only the create part of a marker. Update entries
  that the listed copy does not reflect stay under the replay rule.
- A marker is confirmed when the object is listed under any alias of its
  resource, the trash included.
- A key named by the feed, or absent from both complete listings of a
  `--full` pass, drops its create or update marker and is reported as
  `deleted_upstream`.

**`--since-version` needs a baseline.** An explicit positive
`--since-version` for a resource without a completed plain pass from the same
API is refused (exit 9) before any request or mirror change. The check opens
the mirror read-only.

**Trash is not a result.** Local search, item lists, children, collection
members and full-text reads share one indexed predicate that excludes a row
in the trash, a row flagged deleted, and a row whose parent or grandparent is
trashed. The query that reads the trash on purpose is unchanged.

## Consequences

- A mirror fed by the Web API converges on every sync, at the cost of one
  feed request per run and one keyed read per 50 deleted keys it holds.
- Objects deleted before this change first synced a mirror are outside every
  feed window. One `zotio sync --full` removes them.
- A desktop API reached through a proxy on another port is treated as the Web
  plane and fails the feed read. That setup needs an explicit plane setting,
  which does not exist yet.
- A mirror that holds rows of two libraries (a shared `--db`) is detected at
  reap time and reported; it is not repaired here.

## Alternatives rejected

| Alternative | Why not |
|---|---|
| Periodic automatic full sync | Between sweeps the mirror answers with objects that no longer exist, and nothing says so. |
| Trust the feed without the keyed read | A restored key would be removed and the checkpoint would move past the object that replaced it. |
| Cascade to children of a deleted parent | It removes a live attachment that was moved before the parent was deleted. |
| A new "baseline complete" column | With the refusal in place every new completion stamp already proves an unfiltered pass; a migration could not repair stamps written before it. |

## Amendments

- **2026-12-25 — a threshold above the checkpoint does not advance it.** A
  `--since-version N` pass with N above the stored checkpoint of a resource
  never reads the versions between them. It stores its rows and keeps that
  checkpoint, on a plain pass, a `--full` pass and the commit with the deletion
  feed alike. N at or below the checkpoint advances it as before.
- **2026-12-25 — sync refuses to mix two libraries.** Before a run changes the
  mirror, it compares the library the API serves with the one the mirrored rows
  name, and exits 9 on a difference. A mirror that already mixes the served
  library with another keeps syncing, with a warning. sync never replaces a library on its own: a
  short visit to another desktop profile would sweep the first library and its
  deletion markers (ADR 0007). `sync --full --max-pages 0` replaces it on
  request. For that, a full pass sweeps collections and saved searches of more
  than one page from one complete key listing, as it does items. A replacement
  first forgets every library checkpoint, so one that stops early counts as an
  unfinished first sync. A live read of a library that the mirror does not hold
  answers, but its rows are not cached: they would make the mirror look mixed.
  A full pass keeps a collection erased during the run, which items still name,
  for the incremental reconciliation to repair them (ADR 0007).
- **2026-12-30 — one listing no longer drops a pending edit.** An item that
  moves to the trash is absent from the live listing, so the live sweep dropped
  its update marker before the trash pass ran. A run that reads both item states
  whole now leaves create and update markers to one step at its end, which has
  both listings. A key in neither is read once more by key, because an item can
  move between the two listings; if it is gone, its marker is dropped and
  reported. If a listing or the step fails, the markers stay for the next full
  run and the run exits 13. A library replacement first drops the create and
  update markers of the previous library.
- **2026-12-30 — a restored desktop library restarts both item states.** Before
  its first pass, a run compares the desktop's library version with the highest
  item checkpoint, unfinished passes included. A lower one makes
  both item passes full, without the default page cap, because a full pass
  cannot resume. The `sync_state` row `items-restored` records this until one
  run has settled both listings, since a pass that succeeds replaces its own
  evidence. The full-text checkpoint returns to 0; documents held at the listed
  version are not fetched again, and text that the restored index does not list
  stays, as with `--full`. A desktop that sends no library version leaves the
  check to each pass, which repairs its own state and writes the record, so the
  next run reads both. Not detected: a library that has passed the old
  checkpoint again before the next sync. That needs `sync --full`.
  The Web API does not go backwards and is not asked.
