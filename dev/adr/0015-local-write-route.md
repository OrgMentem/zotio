# ADR 0015 — `--via local`: edits through the Zotero 10 local API

**Status:** Accepted (2026-12-25). Changes the routing contract behind ADR 0007,
0008 and 0013 for runs that use the new route. The default route is unchanged.

## Context

Every edit needed a zotero.org key and went through api.zotero.org, while reads
came from the desktop. Zotero 10 accepts writes on its local API. Measured on
Zotero 10.0.10 with a throwaway profile, no network and synthetic items:

- `POST /api/local/authorize` shows a dialog. "Always Allow" returns a key with
  `remember: true` that is stored in the Zotero profile and still works after a
  restart. "Allow" returns a key for one write. "Deny" is a 403.
- Every write, the authorize request included, needs the `Zotero-Server-ID`
  header (428 without it). The ID names one Zotero database. Another ID is a
  **412**, the status of a version conflict. Zotero 9 and older send no ID.
- `If-Unmodified-Since-Version`, `Zotero-Write-Token` and batches with one
  version per object behave as on the Web API. Object versions are a counter of
  that database, unrelated to Web API versions.
- `/items?itemKey=…&includeTrashed=1` leaves out items in the trash and adds the
  children of the named items, which can push named items off the page.

Read in the source, not exercised: a sync raises the version of every object it
changes, so versions stay monotonic but do change after a sync. A file upload
stores the bytes but does not set the attachment's sync state, so the new file
of an attachment that is already in sync may never reach WebDAV or Zotero
storage.

## Decision

- `--via local` is opt-in. `auto` never selects it, and it never falls back to
  the Web API.
- `zotio auth local` is the only command that opens the dialog. It stores the
  key only for "Always Allow". Keys are kept by server ID in
  `local-write-keys.toml`, not in `credentials.toml`, which an older zotio
  rewrites without the fields it does not know.
- Only commands that were run against Zotero 10 accept the flag
  (`localWriteCommands`). Any other library write refuses it: ignoring it would
  send the edit to the cloud. Stored uploads are not on the list.
- `client.LocalWrite` keeps reads and writes on one base URL, so a version
  precondition always comes from the plane that is written. The cloud key never
  goes to the desktop. A wrong server ID and a rejected key have their own error
  type, so no caller reports them as a version conflict. The client also
  completes the keyed list.
- The journal identity of a local run is `local:<server ID>/users/0` (or
  `/groups/<id>`). An undo needs the route that the run used. Older zotio
  versions refuse such a run, because the identity matches no Web library.
- A local write leaves no field marker in `pending_writes`: sync reads the plane
  that was written, so a marker could only overrule a later edit in Zotero. If an
  earlier Web API write left a marker on the item, the local change is added to
  it.
- A local permanent delete reaps the mirrored rows and leaves no deletion marker
  for the deleted key. The desktop has erased the item when it answers, so no
  later listing that sync reads can name it. The marker of ADR 0007 would only
  hide an item that the user keeps in a later sync conflict. A repeat of the
  delete reports "not found", not "already deleted". The reap follows mirrored
  parent links, which a move in Zotero since the last sync leaves stale. Each
  item below the deleted one therefore gets a cascade marker that says the
  desktop applied the delete. It is no evidence of a deletion. The next sync
  reads those keys: it stores an item that exists and drops the marker of one
  that is gone.
- The desktop's reads prove less than the Web API's. Its trash listing names the
  unflagged children of trashed items, so `items trash empty` plans only rows
  that carry the trash flag. Its `meta.numChildren` leaves out trashed children
  and is 0 for every attachment, so no child check trusts a zero. An
  attachment's annotations appear in the keyed list, not under `/children`. The
  keyed list leaves out an attachment under a trashed item, so undo then reads
  it and its annotations from the trash listing.
- A typed `--profile` that stores `via=local` is refused for `workflow run` and
  for `watch` or `tail` with `--workflow`: steps inherit neither `--profile` nor
  `--via`, and would write to zotero.org. `ZOTERO_PROFILE` reaches the steps.

## Consequences

- Edits work offline and without a zotero.org key, and a read sees them at once.
- They reach zotero.org when Zotero syncs. A conflict with an edit made elsewhere
  is then resolved in Zotero, not reported by zotio.
- To add a command: run it against Zotero 10, then add it to
  `localWriteCommands`. Making `auto` select this route is a separate decision.
