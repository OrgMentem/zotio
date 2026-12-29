# Zotero API Coverage & Refresh

Living record of which Zotero endpoints this CLI uses, what it's missing, and
**how to re-check** so the tool keeps maximal endpoint coverage as Zotero evolves.
Re-run the refresh procedure when a new Zotero version ships (the release cycle is
fast now — see below) and update the "Last reviewed" line at the bottom.

This is maintenance knowledge for agents *developing* the repo. Product-usage docs
live in `README.md` / `SKILL.md`; the missable invariants live in `AGENTS.md`.

## Where the truth lives

The CLI targets Zotero's **local API**, not Better BibTeX and not the cloud API by
default. Canonical, continuously-updated sources (check the "Last updated" date on
each page):

- Local API contract: https://www.zotero.org/support/dev/web_api/v3/local_api
- Web API basics (endpoint list, params): https://www.zotero.org/support/dev/web_api/v3/basics
- Item types & fields: https://www.zotero.org/support/dev/web_api/v3/types_and_fields
- Write requests (Web API; Zotero 10 local writes follow the same format): https://www.zotero.org/support/dev/web_api/v3/write_requests
- Version history / release notes: https://www.zotero.org/support/changelog (current major) plus split `…/8.0_changelog`, `…/7.0_changelog`
- Beta builds (unreleased changes): https://www.zotero.org/support/beta_builds
- Source of truth ahead of the changelog: https://github.com/zotero/zotero/commits/ and local-API PRs (e.g. [#2842](https://github.com/zotero/zotero/pull/2842) original local API, [#5004](https://github.com/zotero/zotero/pull/5004) `/fulltext`)

NOT API references: the per-version "Zotero N for Developers" pages are
Mozilla-platform migration guides for plugin authors, tied to big Firefox jumps
(7 = FF115, 8 = FF140). They do not document REST endpoints. Don't rely on their
presence/absence to judge API changes.

## How initial coverage was bootstrapped (why coverage can lag)

Initial coverage was generated (by the build agent, via the now-retired CLI Printing
Press) from a community OpenAPI spec (bitowl/zotero-openapi, ~25 Web API v3
endpoints), **not** a live probe of a running Zotero — the press's sniff gate skipped
because Zotero wasn't running at build time. Endpoint coverage is therefore exactly:
what that community spec seeded, plus the hand-written commands in `internal/cli/`.
New endpoints never appear on their own; they must be implemented as hand-written
commands. The generator and its `spec.yaml` are gone — the matrix below is the record
of coverage now.

## Invariants & constraints (the gotchas)

- **zotio uses the local API for reads only, except with `--via local`.** Up to Zotero 9 the local API
  rejects writes: `POST /items` → `400` "Endpoint does not support method",
  `PUT /items/<key>` → `501` "Method not implemented" (verified 2026-06-17 against a
  10.0 beta). The released Zotero 10.0 accepts them (exercised
  2026-12-25 against 10.0.10): a write needs a local key from
  `POST /api/local/authorize`, which asks the user in Zotero and is unrelated to a
  zotero.org key, and a `Zotero-Server-ID` header (`428` without it). Object versions
  on the local API are local to that Zotero instance and unrelated to Web API
  versions, so never use one as a precondition for a Web API write. `--via local`
  uses this route (ADR 0015); all other writes go to the Web API (`api.zotero.org` +
  API key) or the connector. The desktop's `/items?itemKey=…&includeTrashed=1` leaves
  out trashed items and adds the children of the named items. The CLI detects the old rejection
  (`classifyAPIError`/`isLocalWriteRejection` in `helpers.go`) and prints read-only
  guidance instead of a misleading auth hint; `doctor` reports it under `writes:`.
  `501` is excluded from the HTTP retry loop so the rejection returns immediately.
- **Writes auto-route to the Web API** when an `api_key` is configured. With the
  default local base URL, mutating commands (`items create/update/delete/move/restore`,
  `collections *`, `tags rename`, `import *`, `items enrich --yes`) send their non-GET
  requests to `https://api.zotero.org/users/<id>` (or `/groups/<gid>`) while reads stay
  local. The numeric user ID is resolved once via `keys/current` and cached to config
  (`user_id`; override with `ZOTERO_USER_ID`). Routing is in the client (`baseURLFor`/
  `resolveWriteRoute`) with the resolver wired in `newClient`; `resolveWebWriteBase`
  lives in `write_routing.go`. A one-time stderr notice names the target. Web API
  changes sync down to the desktop. With **no** key, the write fails with the
  missing-key precondition (exit 9) and nothing is sent. The version precondition is
  read from the Web API too, so a `412` means a concurrent change: the hint says to
  review it and re-run.
- **Stored attachment uploads always land in Zotero's own cloud storage, and the
  connector cannot substitute for them on an existing item.** The Web API
  file-upload protocol writes into Zotero File Storage ("zfs") and bills the
  account's storage plan. Zotero's own file store is a *client-side* setting the
  API does not report: `sync.storage.protocol = webdav` puts personal-library
  files on a WebDAV server instead (`Zotero.Sync.Storage.Local.getModeForLibrary`
  in `storage/storageLocal.js`; group libraries are always `zfs`, WebDAV is
  personal-library only). **Verified 2026-08-17 against Zotero 7:**
  `POST /connector/saveAttachment` resolves `parentItemID` exclusively through
  `SaveSession.getItemByConnectorKey` — an in-memory, per-session map keyed by the
  `id` a same-session `saveItems` assigned — so a **real library item key is not
  addressable**: `500` for a live session, `400 SESSION_NOT_FOUND` otherwise. No
  connector endpoint (`saveItems`, `saveSnapshot`, `saveSingleFile`,
  `saveStandaloneAttachment`, `saveAttachmentFromResolver`) accepts one. So the
  connector cannot attach a file directly to an item that already exists, and
  zotio refuses Web API uploads when the desktop keeps files elsewhere rather than
  misrouting them (`internal/cli/file_storage_guard.go`, precondition
  `zotero_file_storage`; `doctor` reports it under `file_storage:`). The paths
  that reach a WebDAV store save the file in a **connector session**: see "Stored
  attachment bytes" in `dev/api-routing-contracts.md`.
- **`POST /connector/saveAttachment` requires a non-empty `url`.** Zotero's
  `Attachments.importFromNetworkStream` throws `'url' not provided` and the
  connector reports it as a bare `500` **after** the parent item has already been
  created, leaving a childless item and no reason. A locally scanned PDF has no
  web source, so callers must fall back to the file's own `file://` URI;
  `connector.SaveAttachment` rejects an empty one up front so the failure is named.
- **Zotero's process and its connector come up at different times.** Measured
  2026-09-24 against Zotero 7 on macOS: the process takes an fcntl write lock on
  `<profile>/.parentlock` (F_GETLK from another process names the Zotero PID)
  about 3s after launch, creates `zotero.sqlite-wal`/`-shm` in the data directory
  about 4s after launch, and `/connector/ping` answers 200 a few seconds later,
  only while Zotero runs. Windows builds hold `parent.lock` open with share mode 0
  and delete-on-close instead. Only the connector answering proves an import can
  proceed; `desktop status` reports both signals and `desktop wait` sleeps on
  filesystem events for the profile and data directories until the connector
  answers (`internal/desktop`). Mozilla's lock open truncates `.parentlock`, so
  its mtime is the lock time (measured: 3s after process start on a file created
  years earlier); past a 2-minute startup window a silent connector is reported
  as `busy` for one check, `unresponsive` only after 60s of silence across 3+
  checks (seen live the same day, with the window's accessibility tree also
  failing), or `connector_off` (refused). The connector runs on Zotero's main
  thread, so a long sync can stall it for seconds without a hang.
  The hung listener is also why refusal is weak evidence: Zotero listened on
  127.0.0.1 only, `[::1]` refused, and Go reports the first address's error, so
  a ping said "connection refused" for a held port; and 127.0.0.1 itself reset
  or refused some back-to-back connects. `connector_off` therefore needs every
  address to refuse repeated dials (`desktop.ListeningOn`), and in `wait` the
  whole stall span.
- **Schema/type endpoints are global**, served under `/api` directly, NOT under the
  `/users|groups/<id>` library prefix the configured base URL carries:
  `/api/itemTypes`, `/api/itemFields`, `/api/itemTypeFields`,
  `/api/itemTypeCreatorTypes`, `/api/creatorFields`, `/api/items/new`. The CLI routes
  every schema command (and `schema drift`) through `newSchemaClient`
  (`internal/cli/schema_drift.go`), which strips the prefix via `stripLibraryPrefix`.
  Keep using it for any new schema/type command — `flags.newClient()` alone 404s.
  (`/items/new` is global too, but the **local API does not implement it**, so
  `schema new-item-template` 404s against local Zotero and only works on the Web API.)
- **The local API does not implement `/deleted`.** **Verified 2026-08-17 against
  the running desktop app:** `GET /api/users/0/deleted?since=1` → `404` "No
  endpoint found", with and without `since`. It is a standard Web API v3 endpoint
  and the only way to observe deletions in a change feed, so `tail` cannot report
  deletions against a local base at all — and because local is the default base,
  that is the common case, not an edge one. `tail` therefore classifies the
  failure: `404`/`501` means the plane can never report deletions, so the cursor
  advances (nothing is lost that was ever observable) and a one-time notice is
  printed; any other failure means deletions may exist and went unread, so the
  cursor is held and the window retried on the next poll. Treating both alike in
  either direction is a bug — advancing always loses deletions silently on the
  Web API, holding always wedges the feed on local and replays the whole library
  every interval. Re-check this on Zotero upgrades: if `/deleted` lands locally,
  the `404` branch stops being reachable and the notice should disappear on its
  own.
- **Web API v3 endpoint set is stable/versioned**; the **local API is the evolving
  surface**. New Zotero releases (fast cycle: 8 → 9 → 10 …, every 6–10 weeks) almost
  always add *fields/data*, rarely endpoints. Use `schema drift` to catch field/type
  deltas after an upgrade.
- **`Zotero-Schema-Version` response header** reports the installed schema version
  (verified `42` on Zotero 10.0-beta). Without `--deep` or `--update`, `schema drift`
  stops after one `/itemTypes` request if the reported version and item types match
  the baseline. With `--deep`, it reads all three global lists from Zotero and
  compares the fields and creator types for each item type. It reads those per-type
  lists from Zotero unless `--db` supplies a verified cache.
- The local API must be enabled in Zotero: Settings → Advanced → "Allow other
  applications on this computer to communicate with Zotero" (else `403`). Pass user
  ID `0` or the real numeric ID; any other ID returns `400`.

## Endpoint coverage matrix

Covered = exercised by an implemented command. Verify with
`grep -rn 'c.Get' internal/cli` against this matrix.

| Endpoint(s) | Covered | Where |
| --- | --- | --- |
| `/collections`, `/collections/top`, `/collections/<key>`, `…/collections`, `…/items[/top]`, `…/tags` | ✅ | collections commands |
| `/items`, `/items/top`, `/items/trash`, `/items/<key>`, `/items/<key>/children`, `/items/<key>/tags` | ✅ | items commands |
| `/searches`, `/searches/<key>` | ✅ | searches commands |
| `/searches/<key>/items` (execute saved search — local-only) | ✅ | `searches run` |
| `/tags`, `/tags/<name>` | ✅ | tags commands |
| `/itemTypes`, `/itemFields`, `/itemTypeFields`, `/itemTypeCreatorTypes`, `/creatorFields` | ✅ | `schema *` commands + `schema drift` (prefix stripped) |
| `/items/new` (new-item template — global) | ⚠️ | `schema new-item-template`: prefix stripped, but the local API doesn't implement it (Web API only) |
| `/items/<key>/fulltext`, `/fulltext?since=` | ✅ | `sync --fulltext`, `items fulltext` (hhup) |
| `/items/<key>/file/view/url` (on-disk attachment path — local-only) | ✅ | `items file` |
| `/deleted?since=` (deleted-object keys) | ⚠️ | `tail` uses it to emit delete events and incremental `sync` uses it to remove deleted rows, but the local API returns `404`, so deletions are only observable against the Web API |
| `/publications/items`, `/publications/items/tags` (My Publications) | ❌ | gap (low value) |
| `format=keys`, `format=versions` modes | ⚠️ | `format=keys` bounds the `collections export` page walk when the server omits `Total-Results` (keys stay countable for item types an export format renders as nothing); `format=keys` also verifies the mirror during `sync`; `format=versions` serves the `sync` reconciliation and `vault push` |
| `/keys/<key>` | ⚠️ | only `/keys/current`: user ID, group access and write permissions (Web API only) |

### Known gaps worth considering

1. **My Publications** (`/publications/items`) — niche; not implemented.
2. **`/items/new`** (new-item template) — the command exists but the **local API
   does not serve this endpoint**; it works only against the Web API.
3. **`/deleted`** (deleted-object keys) — not served by the local API, so a
   `tail` against the default local base never emits deletions, and nothing in the
   CLI can work around it. `tail items` also refuses a desktop that sends no
   `Last-Modified-Version` on `/items` (measured 2026-08-08); the Zotero 10.0
   source sends it (not exercised).

Resolved this session: attachment file paths (`items file`), and the generated
`schema *` commands' library-prefix 404 (now routed through `newSchemaClient`).

## Refresh procedure

Run this when a new Zotero version ships, or periodically:

1. **Read the docs**, note each page's "Last updated" date: Local API, Web API
   basics, types_and_fields. Diff against this matrix.
2. **Skim the changelog** for the current major (`/support/changelog`) and the
   GitHub commit log / local-API PRs since the last review. Beta changelogs are NOT
   published — the commit log is the only source for unreleased (e.g. *-beta) changes.
3. **Diff documented endpoints (the live API docs above) vs. what we implement**:
   `grep -rn 'c\.Get\|c\.GetWithVersion' internal/cli` against this matrix.
4. **Run `zotio schema drift`** against live Zotero to catch new/removed item
   types and fields (the realistic between-version delta). `--deep` for per-type.
5. **For genuinely new endpoints**: implement a hand-written command (the generator
   was retired on 2026-07-08 and there is no regeneration path) and update the
   matrix above. Add a `which` index entry if it's a hero feature.
6. **Update this doc**: the matrix + the "Last reviewed" line below.

## Last reviewed

- **2026-12-25** — ran every `--via local` command against Zotero 10.0.10 with a
  throwaway profile and no network. File uploads, group libraries and versions
  after a sync were only read in the source.
- **2026-09-24** — against the running Zotero 7 desktop on macOS. Confirmed
  that a read-only descriptor's F_GETLK on `.parentlock` reports the Zotero PID
  while it runs, recorded the lock/WAL/connector start order under Invariants,
  and added `desktop status` and `desktop wait` on those signals.
- **2026-08-17** — against the live Zotero 7 desktop connector. Established that
  `POST /connector/saveAttachment` cannot target an existing library item
  (session-local ids only; `500` live, `400 SESSION_NOT_FOUND` otherwise) and that
  it rejects an empty `url` with an opaque `500` after creating the parent. Both
  are recorded under Invariants above. Consequently stored uploads that would
  silently land in Zotero's cloud storage are now refused when the desktop keeps
  files elsewhere, and `import apply --attach-mode stored --via connector`
  supplies a `file://` fallback so it works for locally scanned PDFs.
- **2026-06-17** — against Zotero 9.0.5 (stable) and 10.0-beta; Local API doc dated
  2026-06-07. No new REST endpoints since `/fulltext` (Jan 2025). Web API v3 stable.
  Verified local API is GET-only (writes 400/501). Added this session: `schema drift`
  (with `Zotero-Schema-Version` fast path), `items file`, fixed the generated
  `schema *` commands' library-prefix 404, a read-only write guard, and **hybrid write
  routing** (writes auto-route to the Web API when a key is set; reads stay local).
  Remaining: My Publications (niche) and `/items/new` (not served by the local API).
