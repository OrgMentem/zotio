# Local read parity

`zotio` keeps a synced SQLite mirror of your library so reads can run **offline** and **fast** — full-text search, analytics, and audits don't need the desktop app open or the network up.

## Data sources

Every read command takes `--data-source`:

- `auto` (default) — normally the live API with local fallback. `annotations search` prefers the mirror, and `items trash` combines live and mirrored rows. Mirror-only commands such as `library health` and `search --fulltext` use the mirror.
- `live` — API only
- `local` — synced mirror only

Populate and refresh the mirror with `sync` and `watch`. `tail` is a change-event feed: it streams changes and keeps its own cursor, but it does not update the mirrored rows, so run `sync` or `watch` to refresh offline data:

```bash
zotio sync                                   # initial sync, then incremental updates
zotio search 'automation trust' --data-source local --json
zotio watch                                  # keep the mirror fresh
```

`sync --full` walks items in `dateAdded` order. If the API cannot provide stable ordering, sync checks the mirror against one listing of all item keys instead. If that listing fails too, sync skips the deletion sweep and reports `sweep_skipped_unstable_order`.

An incremental `sync` against the Web API also reads Zotero's deletion feed. Items, collections, and saved searches that another client deleted permanently leave the mirror, with their full text, after zotio confirms each key, so an object restored under its old key stays. If the feed cannot be read, sync exits 13 and the next sync reads the same window. Objects deleted before you upgraded to this behaviour leave the mirror on one `zotio sync --full`.

After you restore an older copy of the Zotero database, run `zotio sync` before you edit the library. The sync sees the lower library version and reads the items and the trash whole. If you edited the restored library so much that its version passed the old one, run `zotio sync --full`.

`sync --since-version` needs a completed plain sync of each resource first. On a resource that never finished one, it exits 9 before any request, so a mirror holding only recent objects is never marked complete.

A live read also caches the rows it returns, but a few cached rows are not a library. Until `sync` has run, local lists of items, children, collections, and tags exit 9 and name the sync command to run. While the first sync is unfinished, they answer with what the mirror holds and print a warning on stderr.

One mirror holds one library. Zotero desktop serves whichever account or profile is open under the same address, so `sync` compares the library the API serves with the one the mirror holds. If they differ, it exits 9 and changes nothing. Open the first account again, keep a second mirror with `zotio sync --db <file>`, or replace the mirror with `zotio sync --full --max-pages 0`. A live read of the other library still answers, but the mirror does not cache its rows. A replacement that stops early counts as an unfinished first sync.

## Supported local scopes

The synced mirror supports these resource-specific reads:

- Item lists across the library, within a collection, for a parent's children, or restricted to top-level items. Filters include item type, tag, quick search, sorting, and pagination. Like live reads, local item lists, children lists, and local search leave out items in the trash and the children of a trashed parent; a read of one item by key also answers for an item in the trash. Local item lists follow the desktop API:
    - `date*` sorts are newest first by default; other sorts are ascending.
    - `--item-type` and `--tag` accept `-x`, `a || b` and `\-x`. Tag matching ignores case and accents.
    - `--query` is a substring search over top-level items: title, publication title, short title, court, citation key, creator and year. An exact item key also matches, including a child's.
    - Item and tag lists of a collection include child attachments and notes. Top-level lists include children only when `--item-type` or `--tag` matches them.
    - Sorting by `addedBy` or `numItems` exits 9 and requires the live API.
- Tag lists, including collection tags, with name search and pagination; individual tags by name.
- A collection's direct subcollections, with pagination.
- Trash lists, with pagination.
- Schema lists. A plain sync mirrors the item types and the general field lists. The fields and creator types of each item type need one explicit `zotio sync --resources schema-item-type-fields,schema-item-type-creator-types`. `schema new-item-template` can then build a template offline from the item type’s fields and creator types, plus the general creator fields. A missing schema list exits 9 and names the sync command. `schema drift` reads live.
- Collections, saved searches, and tags by name, through `search`. A mirror synced by an older version needs `zotio sync --full` once for this.
- Saved-search results through `searches run` and `--scope saved-search:KEY`, within the supported condition subset. This includes text fields, creators, tags, collections, item types, dates, and selected parent/child flags. Unsupported conditions refuse the whole search.

Top-level collection lists have no local planner and return an unsupported-scope error. Local item lists refuse `--since-version` and `--format` with an exit-9 precondition requiring the live API; they never fall back to an unfiltered dump.


## A deliberate, per-resource subsystem

Local read parity is Zotero-aware and grown **on demand, per resource** (`internal/store/query.go` and the `resolveLocal*` path) — it is *not* a generic query-planner layer. A local scope is added for a resource only where users actually pass filters against it, keeping the surface small and the behavior faithful to the live API rather than a lowest-common-denominator abstraction.

The reasoning, boundaries, and the rule for adding a new `--data-source local` scope are summarized in [Architecture decisions › Local read parity](../contributing/architecture-decisions.md#local-read-parity), with the full record in the repo. Read it before extending local reads.

## Freshness

`zotio doctor` reports cache freshness, and the MCP server exposes `zotero://freshness`. The generic `auto` resolver tries live first and falls back to the local mirror when the live call fails with a network error or when the desktop API lacks the endpoint ("No endpoint found"). Other HTTP errors propagate. There is no freshness threshold, so the fallback can serve arbitrarily old rows. `annotations search` is a deliberate exception: under `auto` it searches the local index first, because its stemming, Boolean operators, and ranking have no live equivalent, and it goes live only when there is no synced mirror. Pass `--refresh` or `--data-source live` to make `annotations search` read live. Inspect provenance, or pass `--require-fresh` where supported, when a decision needs current data.
