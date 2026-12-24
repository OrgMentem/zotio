# ADR 0008 — Batched item writes are opt-in, and only the writes batch

**Status:** Accepted (2026-09-15)

## Context

Every item mutation costs one HTTP write. A tag sweep costs three requests per
item: a planning read, an apply-time re-read inside `applyItemTagAdd` /
`applyItemTagRemove`, and the guarded `PATCH`. Measured at roughly 0.95s per
item (`dev/field-report-2026-08-08-verification.md:71-74`), a 500-item hygiene
run takes about eight minutes and 1,500 requests. That is the single largest
cost in bulk library hygiene, which is a stated product capability.

Zotero's Web API accepts up to 50 objects in one write request and answers
with `successful` / `unchanged` / `failed` maps keyed by the object's index in
the submitted array, where each `failed` entry carries the object `key`, a
`code`, and a `message`.

This was previously declined on the grounds that **array writes cannot
preserve per-item conflict attribution**. That reason is wrong, and no record
of the decline existed, so the finding resurfaced on every review. The
response is index-keyed and index maps deterministically to the submitted
object; the `failed` entry also names the key outright. Multi-object update
additionally accepts a per-object `version`, so per-item preconditions
survive. Attribution is not the obstacle.

## Decision

Batched writes ship as an **opt-in** `--batch` flag, starting with
`items tags add` and `items tags remove`. The implementation reuses the
`collections create` shape: one `mutation.Op` per item, where the first op's
`Apply` issues the array request and caches the decoded response, and every
other op reads its own outcome from that cache.

**Zotero's multi-object update merges.** Every prior batched write in this
repo is a create, so nothing established what an *update* does with omitted
fields. If it replaced them, `{key, version, tags}` would clear the title,
date and creators of up to 50 items per request, and the test fake could
never reveal it. Measured live on 2026-09-15 against api.zotero.org:
omitted fields are preserved and the submitted field is replaced wholesale.
See `dev/field-report-2026-09-15-batch-write-semantics.md`. The `tags` array
must therefore always be the item's complete intended tag set.

Three contract differences are accepted and documented at the flag, not
hidden:

1. **The precondition moves into the object body.** `write_precondition.go`
   deliberately prefers `If-Unmodified-Since-Version` over a body `version` to
   avoid two preconditions that can disagree. One header cannot express many
   versions, so a heterogeneous batch has no alternative. A lost precondition
   returns code 412 in `failed` and is reported as that item's `conflict`,
   exactly as the per-item path reports it — at exit 1, not the degraded
   exit 13.

2. **Fail-fast cannot hold.** Every object in a request reaches Zotero
   together, so an early rejection cannot un-send its batch-mates. Reporting
   them as `not_attempted` would be false and would invite a duplicating
   retry. `--batch` therefore forces `ContinueOnError`, and both
   `--max-failures` and an explicit `--continue-on-error=false` are
   **refused** rather than silently ignored or silently overridden. The
   refusal is checked before the dry-run branch, so a preview cannot succeed
   for a flag set the apply rejects.

3. **Retry safety must be declared.** Only four request headers mark a write
   rate-limit retry-safe, and a body-carried precondition sets none of them.
   Left alone, a batched write would lose the 429 retry and the adaptive
   limiter back-off that every per-item guarded PATCH gets — and lose it
   exactly on the large sweeps `--batch` exists for, failing 50 items per
   429. `Client.PostVersionedObjects` declares the request conditional, which
   is true: replaying a per-object conditional write is at-most-once.

Cancellation remains the one stop the engine can still apply mid-run. Because
the chunk carrying the remaining ops has already been sent, those items are
reported `failed` with an explicit unknown-outcome reason rather than
`not_attempted`, which would be the same lie point 2 refuses.

The batched path also reuses the planning read instead of re-reading at apply
time. This is what removes the second request per item. It widens the window
in which a concurrent edit can land; that edit loses the precondition and is
reported as a conflict, never as a silent overwrite.

**Reads are not batched.** Tag merging needs each item's current tags, so the
saving is in writes only: 200 items that all need a write go from 600
requests to 204, not to 4. An item that already carries the tag is planned as
a no-op and costs only its one planning read. Claiming a 50x speedup would be
dishonest.

## Consequences

- Bulk tag hygiene gets roughly a 3x request reduction, opt-in, with per-item
  status, per-item conflicts, and Zotero's own per-object error messages
  intact. Measured on a real 59-item library sweep: 2.8x fewer requests and
  2.5x faster wall clock, with a live 412 exiting 1 and attributed to the
  edited item (`dev/field-report-2026-09-15-batch-write-semantics.md`).
- The default path is unchanged, so no existing caller loses fail-fast.
- `items enrich` is **not** batched. Its apply path resolves each field change
  against a live write-plane read and composes Extra provenance per item;
  batching it means restructuring that read, which is a separate change with
  its own risk. The helper (`internal/cli/batch_item_update.go`) is written
  against object arrays, not tags, so enrich can adopt it later.
- If a future caller needs fail-fast over large key sets, the answer is
  smaller chunks or the default path, not a partial batch abort.
- `import apply --attach-mode stored --via connector` (2026-10-01) is a
  second batched write under the same rules, although it has no `--batch`
  flag: its one connector save session commits every stored create in one
  `saveItems` call. It therefore forces `ContinueOnError` and refuses
  `--max-failures` and an explicit `--continue-on-error=false` before any
  request. On cancellation the session already holds each sent entry's
  outcome, so the opt-in `mutation.Op.Dispatched` hook lets the engine
  collect that real outcome instead of reporting `not_attempted`; entries
  never sent stay `not_attempted`.

## Amendments

- **2026-10-22 — planning reads are batched; both write paths reuse the
  planning snapshot.** This supersedes "**Reads are not batched.**" and the
  sentence that limits snapshot reuse to the batched path. Tag merging still
  needs each item's current tags, but planning now fetches them with
  `GET /items?itemKey=K1,K2,...`, at most 50 keys per request
  (`fetchItemSnapshots` in `internal/cli/items_tags_write.go`), in preview and
  apply alike, so N items cost `ceil(N/50)` planning requests. Without
  `--batch` each item that needs a write adds one guarded `PATCH`; with
  `--batch` the M writes cost `ceil(M/50)` requests. For 200 items that all
  need a write that is 4 + 200 requests, or 4 + 4 with `--batch`. Both paths
  carry the snapshot's version as the precondition, so a concurrent edit is
  still reported as a conflict, never a silent overwrite.
  `TestItemsTagsPlanningReadIsBatched` and
  `TestItemsTagsBatchSplitsAtZoteroCeiling` pin these counts. The roughly 3x
  figure in Consequences is the historical measurement of batched writes with
  snapshot reuse, taken while planning was still per item.

- **2026-10-26 — cancellation preserves decoded outcomes and uncertain writes.**
  This supersedes the blanket unknown-outcome statement in Decision 2's
  cancellation paragraph. Each batch op exposes `Dispatched`, so the engine
  collects the chunk's decoded outcomes before checkpointing and final
  journaling. Cancellation never relabels a known applied or rejected result
  as unknown. An ambiguous transport failure or unattributable response keeps
  `committed: true` and `outcome: "unknown"` evidence, including the requested
  fields, in the journal. Undo explicitly refuses these uncertain writes rather
  than silently omitting them. Guarded single-item writes reconcile through a
  bounded context that survives cancellation of the write request.

- **2026-12-11 — more commands accept `--batch`.** This supersedes
  "`items enrich` is **not** batched." `items enrich --batch` batches field
  fills under the rules above; PDF attachments, tags and `--strip-provenance`
  stay one request per item. `journal undo`, `tags delete` and `tags prune`
  accept `--batch` too.
