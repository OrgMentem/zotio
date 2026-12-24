# ADR 0012 — `items duplicates resolve` merges; it does not discard

**Status:** Accepted (2026-12-10)

## Context

`items duplicates resolve` united collections and tags on one item of a
duplicate group and moved the others to the trash. Zotero hides the children
of a trashed item with it. On a library with 108 DOI duplicates the plan would
have hidden 107 attachments with their annotations, dropped the fields that
only a duplicate had filled, and left no link from the kept item to the
merged ones, so a document that cites a merged item loses its reference.

Zotero desktop's own merge moves children, fills fields and records the merged
item's URI under `dc:replaces`.

## Decision

A resolve run performs that merge per duplicate, over the Web API.

1. **Choose the kept item** by projected field completeness, then child notes
   and annotations, then a DOI, then a PDF, then the lowest key. The choice is
   stable across retries.
2. **Move children first.** Each child note and attachment of the duplicate is
   re-parented to the kept item. An attachment stays with the duplicate only
   when the kept item holds the same stored file (equal non-empty MD5) or the
   same link, and neither the mirror nor the Web API shows a note or an
   annotation under it. When the two sources disagree, the attachment moves.
   Annotations follow their attachment.
3. **Update the kept item:** fill empty fields (same item type only), union
   collections, tags and `dc:relation`/`dc:replaces` links (every other link
   stays with the duplicate; preview and journal name it), add `dc:replaces` with the duplicate's
   URI (`users/<id>` or `groups/<id>`, never the desktop alias), carry older
   `dc:replaces` values over, drop relations that point at members of the
   group being merged. The duplicate's citation key is not copied.
4. **Trash the duplicate last.** A final scan of its children (complete by
   `Total-Results`, trash included) must find nothing that still needs moving.

Safety fences:

- Every write carries `If-Unmodified-Since-Version` with the library version
  of the scan that validated both parents, and chains the version of each
  response. A 412 revalidates both parents and the match, a bounded number of
  times, then stops as a conflict with the duplicate still live.
- The match (DOI, or title key) is checked again against live data at apply.
- Every mirrored child must be accounted for live. A child listed under
  neither parent needs positive evidence, or the merge stops.
- The API key must be able to read notes, or the run refuses before any write.
- Each confirmed sub-write is checkpointed in the journal before the next.
- A merge is not undoable. `journal undo` says so per pair.
- Every merge needs `--allow-destructive`; `--max-changes` counts pairs.

## Consequences

- Validated on 108 DOI duplicates: 108 applied, 107 attachments moved, 1 left
  as planned; an independent check found all 2358 annotations and all notes
  still reachable, the kept items' non-empty fields unchanged, and no
  unrelated item touched.
- A merge costs several guarded requests: about 5 s per pair.
- Links from other items to a merged duplicate are not rewritten. The
  duplicate stays in the trash, so they still resolve until the trash is
  emptied; the help says so.
- After each applied pair, the run reads the changed objects back from the
  Web API (keyed, 50 per request) and writes them to the mirror with
  pending-write markers (ADR 0007/0013), so a new preview no longer lists the
  pair without a `sync`. A failed read, or a mirror of another library, leaves
  the mirror as it was and the run warns. (Amended 2026-12-11; the first
  version left the mirror at the pre-merge state until the next `sync`.)

## Alternatives rejected

| Alternative | Why not |
|---|---|
| Keep the old behaviour behind the same flag | It hides user annotations. No gate makes that acceptable as a default. |
| Copy children instead of moving them | It duplicates files and annotations and leaves the originals in the trash. |
| Trash first, move after | A failure between the two steps strands the children in the trash. |
| Make the merge undoable | Each step has an inverse, but a partial undo across re-parented children is a second merge in reverse. It needs its own design. |
