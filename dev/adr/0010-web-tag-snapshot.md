# ADR 0010 — On the Web API, tags are mirrored as one confirmed snapshot

**Status:** Accepted (2026-12-10)

## Context

The tag resource behaves differently from every other listing on
api.zotero.org. Measured on a library with 794 tag rows:

- Every tag listing reports `Total-Results: 0` and sends no `rel="next"` link.
  The paging code trusted the total, so `sync` failed on tags, `tags list`
  exited 5, and every mirror tag command had no data.
- `since=<version>` on `/tags` reports only name and type changes. A tag name
  that was removed and added again, and changes in which items carry a tag,
  do not appear. After a rename and its undo, an incremental mirror held 792
  rows against 793 in the library.
- `/collections/<key>/tags` answers an empty list. `collections tags` printed
  nothing, with exit 0, for a collection with 217 tags.
  `/collections/<key>/items/tags` returns them.

The desktop local API has none of these defects.

## Decision

On the Web plane the tag mirror is a **snapshot**, not an incremental feed.

- One unfiltered walk reads the whole listing at one `Last-Modified-Version`.
  The end is confirmed by an empty page at the next offset, never by the
  total. A version change during the walk fails the pass; the next sync walks
  from the start.
- The store applies the walk in one transaction: upsert, remove every row the
  walk did not see, and advance the checkpoint.
- A library whose version has not changed skips the walk.
- An empty listing replaces a non-empty mirror only with independent evidence
  from the items (mirrored items first, then probes of a few tag names). A
  failed probe keeps the rows and the checkpoint, and the run is partial.
- A cached read never writes tags into the mirror.
- `sync --latest-only` keeps the previous snapshot and says so when the
  listing does not fit one page.
- `collections tags` uses the items-tags route on the Web plane.
- The plane is decided by the existing `isLocalZoteroAPI` predicate. The
  desktop plane keeps its routes and its incremental behaviour.

## Consequences

- Tag commands work without Zotero desktop. A renamed or removed tag leaves
  the mirror on the next sync.
- A tag sync costs one request per 100 tags when the library changed, and
  nothing when it did not.
- A Web API fake in a test must send a stable positive
  `Last-Modified-Version` for tag pages, as the real server does.

## Alternatives rejected

| Alternative | Why not |
|---|---|
| Trust `Total-Results` when it is positive | It is never positive for tags; a special case that cannot fire is dead code. |
| Keep `since` and add a periodic full walk | Between full walks the mirror is wrong in ways no command can detect. |
| Derive tags from mirrored items | Tag types and unused tags are not recoverable from items. |
