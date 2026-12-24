# ADR 0009 — A snapshot is a library archive, and `import snapshot` reconciles by key

**Status:** Accepted (2026-12-10)

## Context

`export snapshot` wrote the items of a library and a manifest that pinned each
item by key and content hash. It was a drift detector, not an archive:

- Collections and saved searches were not in it, so an archive could not
  rebuild the library it described.
- The manifest did not say which library it came from. Verify compared a
  label, and a manifest of one account verified against another.
- It read only the live API. A library whose Zotero was closed could not be
  archived although a complete mirror of it was on disk.
- Nothing could read an archive back. Copying a 5029-object library to another
  account with the existing commands took a hand-written script per resource:
  `import <resource>` sends one request per record and has no dependency
  order, and `items create` sent every object in one request, which Zotero
  refuses above 50.

Measured on the Web API while designing this:

- A multi-object write takes at most 50 objects and answers per object.
- An object with a `key` needs a `version`. `version: 0` means "create only if
  absent": an existing key gives a per-object 412.
- A `dc:relation` entry does not waive another object's version check.
- Text is normalised on write: each C0 control character except tab and line
  feed becomes one space; regular fields are trimmed; `note` and
  `annotationComment` are not; Unicode is not normalised.
- `dc:replaces` values name items that were merged away and no longer exist.
- `/collections/K/items` returns members and their direct children, not
  grandchildren. The desktop plane and the mirror returned other sets.
- Linked-file attachments are refused in group libraries.

## Decision

**Manifest version 3.** The manifest gains two optional sections; version 2
stays valid and verifiable.

- `source`: `plane` (`web`, `desktop`, `mirror`), `library` (`users/<id>` or
  `groups/<id>`, never the desktop alias), `library_version` when the plane
  has one, `synced_at` on the mirror plane (the oldest completed sync among
  the archived resources).
- `resources`: `collections` and `searches`, each with `coverage`
  (`complete`, `unavailable` with a reason, or `out_of_scope`), `count`,
  `sha256` and the objects.

**Three planes, one archive.** The export reads the Web API, the desktop local
API, or the synced mirror (`--data-source local`; the default falls back to
the mirror with a note). A mirror resource is used only with completed-sync
evidence and its own library identity. The item walk pins the library version;
resource pages are read at that version; a change stops the run. A collection
scope is members plus direct children on every plane.

**`import snapshot <archive>` is the inverse, by key.**

- Absent objects are created under their archived key with `version: 0`.
- Present objects that differ get a field-level update guarded by the
  target's current version, only with `--allow-destructive`.
- Objects only in the target are never touched. There is no prune.
- Order: collections parents first, top-level items, children, grandchildren,
  saved searches; at most 50 objects per request; children of a failed parent
  are skipped with the reason.
- The target read is pinned to one library version and must be proven complete
  (`Total-Results`) before "absent" is concluded.
- Equality applies the measured text normalisation, compares
  `annotationPosition` as JSON and treats a relation given as a string or as a
  one-element array as equal, so a second run plans nothing.
- Copy mode (archive library differs from the target): `dc:relation` is
  rewritten to the target library when the related key is in the archive and
  dropped with a warning otherwise; `dc:replaces`, `owl:sameAs` and unknown
  predicates stay verbatim. Group targets skip linked files and omit
  `lastRead`.
- Attachments are metadata only. File bytes are never sent.
- The run does not write through to the local mirror: the mirror's account is
  not bound to the write target. The result points to `zotio sync`.

## Consequences

- One command copies or restores a library. A 5029-object archive went into
  an empty group in 331 s, and an independent field-by-field comparison of
  4979 items, 77 collections and 1 search found no difference.
- `import <resource>` stays for raw record import; it is not the restore path.
- A collection-scope archive has no annotations (grandchildren) and no
  subcollection members. This matches what Zotero returns for the scope and is
  documented, not hidden.
- A mirror archive can hold resources from different sync passes. `synced_at`
  bounds the staleness; it does not claim one pass.

## Alternatives rejected

| Alternative | Why not |
|---|---|
| Prune target-only objects on restore | A restore that deletes is a different, far more dangerous command. It needs its own gate and its own evidence. |
| Rewrite every relation URI to the target library | `dc:replaces` URIs identify items that no longer exist; rewriting them breaks the citation continuity they exist for. |
| Write tokens on keyed creates | A replayed token hides the per-object conflict that `version: 0` reports. |
| Mirror write-through after apply | The mirror cannot be proven to belong to the target library at that point. |
