# Field report — hardening against a copied 5,000-object library (2026-12-11)

**Method.** The owner's real library (5,029 objects: 1,256 regular items,
1,346 attachments, 2,358 annotations, 51 notes, 77 collections, 1 saved
search, 793 tags) was exported read-only from the local mirror and copied,
keys preserved, into a separate Zotero account created for this work (user
22893465, its own API key and its own `HOME`). A second copy went into a
private group owned by that account (group 6796111). Every write in this
report went to those two libraries; the real library was never written.

Each defect below was found by running zotio against the copies, fixed in a
change set that passed at least one independent static review, and then
checked live against api.zotero.org with an independent reader: a small
paged client that talks to the Web API directly (never through zotio) and
diffs full snapshots before and after each apply.

## Measured API facts that the code now relies on

| Fact | Evidence |
| --- | --- |
| A write request holds at most 50 objects; more gives HTTP 413 for the whole request. | 1,271 creates in one request: 0 created. |
| A keyed create needs `version: 0`; without it, 428. | `import collections` of a child-first file in 0.34.0: both records 428. |
| `POST /items` with `{key, version, field}` merges; this holds for `deleted` too. | `journal undo --batch`: 119 trashes, independent read shows only `deleted` changed. |
| Web `/tags` always reports `Total-Results: 0` and no `rel=next`; `since` reports only name/type changes. | 794 tag rows read by an unfiltered walk. |
| `/collections/K/tags` is empty on the Web API; `/collections/K/items/tags` works. | collection with 217 tags. |
| A permanent deletion is visible only in `/deleted?since=`; an incremental `since` walk never shows it. | item, collection and search deleted by another client stayed in the mirror. |
| Write tokens are remembered per API key, not per library. | Same create in the personal library, then the group: 412 "Write token already used". |
| OpenCitations moved to `api.opencitations.net` (301). | `collections gaps` and DOI validation failed on every request. |
| CrossRef's polite pool advertises 3 requests per second; Semantic Scholar without a key answers 429 at once; OpenAlex without a key has a small daily budget. | `items enrich` on 58 items: 68 x 429, exit 5. |

## Defects found and fixed

| Area | Defect (live evidence) | After the fix (live evidence) |
| --- | --- | --- |
| `items create` | All objects in one request; 1,271 previewed fine, 0 created. Keyed input silently ignored. | Chunks of 50 in input order; keyed creates honoured; 120 objects in 3 requests. |
| tags on the Web API | `tags list` exit 5; `collections tags` empty with exit 0; renames left stale rows. | Mirror equals the independent read (794 rows); rename and undo reflected after sync. |
| `export snapshot` | No collections, no saved searches, no source identity; `--data-source local` ignored. | v3 manifest; offline snapshot of 5,029 objects in 5 s; wrong-library verify exits 2. |
| restore | No inverse of `export snapshot`. | `import snapshot`: a restore applied exactly the 23 changed fields; a copy into a new group matched the archive field by field (4,979 items, 77 collections, 1 search). |
| `items duplicates resolve` | Trashed duplicates with their children inside; dropped the duplicate's fields. | Full merge on 108 pairs: 107 attachments and every note moved, 2,358 annotations still reachable; the mirror reflects the merge without a sync (275 rows equal the server). |
| `journal undo` | Undo could run against another account with the same keys; trashed a created parent with foreign children; one request per item (120 items: 91 s). | Library identity checked; foreign children refuse; `--batch`: 120 items in 11 s. |
| `--agent` / `--compact` | Text payloads stripped: `items cite --agent` printed `{"format":"bib"}`. | Content kept. |
| `items enrich` | Rate limits lost the run (exit 5); a published DOI assigned to a preprint; a provenance line in Extra leaked into BibTeX `note`; one request per item. | Per-provider pacing and cache; preprint and author guards; provenance in the journal (375 old lines stripped, exact); `--batch`: 115 fills in 15 s. |
| sync | Objects deleted elsewhere stayed in the mirror; `--since-version` stamped a partial mirror as complete; local search returned trashed items. | Deletion feed reaped item, collection and search; a key deleted and re-created inside one window kept its new object; pending writes fell from 120 to 1. |
| artifacts | A health baseline, workflow checkpoint or import manifest of another library was accepted. | A group run against a personal baseline exits 2; unknown libraries proceed with a warning. |
| vault | A group sync into a shared vault overwrote all 4 personal notes with the same keys. | Notes kept; the group writes `<citekey>--<KEY>.md`; audit counts foreign notes. |
| relations | A relation into another library resolved to a same-key item here. | Shown with its library; kept verbatim by merges and copies. |
| write tokens | Same create in a second library refused (412). | Both apply. 38 attachment URLs carried `#zotio-write-<token>`; `attachments strip-write-markers` removed exactly those fragments. |
| `library health` | On a Web-only setup the default gate always exited 9 (0.34.0 too). | Broken-attachment check is not applicable there; gates decide on findings. New `item_in_deleted_collection` check found an item filed in a trashed collection. |
| `import <resource>` | Child before parent failed; keyed records failed 428; one request per record. | Parent-first order, 50 per request, exported envelopes accepted. |
| reads | Every Web walk read one page at a time: `sync --full` 97 s. | Read-ahead under one library version, at most 4 requests in flight: 35 s; mirror equal to the independent read. |

## What the copied library gained

`library health --for all`, the same checks on both sides. "Before" is the
real library's mirror (read-only); "after" is the personal copy at the end of
the work. The copy also holds about 15 test items created to probe writes,
which add a few `missing_pdf`, `missing_citation` and `citekey_missing`
findings of their own.

| Finding | Before | After |
| --- | --- | --- |
| duplicate candidates (groups) | 130 | 7 |
| missing tags | 798 | 701 |
| missing abstract | 554 | 490 |
| missing DOI | 58 | 53 |
| missing citation fields | 108 | 98 |

Curation runs applied on the copy, each checked by the independent reader:
108 duplicate merges; 318 items with citation fields filled (volume, issue,
pages, date, venue); 25 abstracts; 6 DOIs; MeSH subject tags on 43 items; 17
creator-name normalisations; 38 attachment URLs cleaned of write markers; 375
old provenance lines removed from Extra.

The remaining missing-DOI and missing-abstract items had no confident match.
The enrich guards refused a same-title work by another first author and a
preprint whose only candidate was the published version.

## Open

- Merges are not undoable (every step has an inverse; a partial undo across
  re-parented children needs its own design).
- Live Web reads that walk the whole library (`annotations timeline --since`,
  `library wrapped`) still take 25-45 s; read-ahead helps but they need
  server-side filters.
- A collection-scope snapshot holds members and their direct children only.
- A desktop API behind a proxy on another port is treated as the Web plane.
- Not run here: the desktop plane with a second Zotero profile. Starting a
  second Zotero on port 23119 would have received saves meant for the owner's
  real library from other local tools.
