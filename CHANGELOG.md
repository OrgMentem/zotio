# Changelog

Notable changes to zotio. Format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions follow [SemVer](https://semver.org/).

## [Unreleased]

### Added

- Set `push_renderer = "markdown"` under `[vault]` to keep bold, emphasis, lists, quotes, code and links when you push a note back to Zotero. The default still sends literal text.

### Changed — breaking

- A base URL that ends in `/groups/<id>` selects the group's mirror and journal even without `--group`. Run `zotio sync` to fill that mirror. `journal list` still finds earlier runs that identify the group.
- When the connector creates an item but cannot confirm its filing, the run reports `ok: false` and exits 13. This includes `import pdf` and the `recognize` and stored entries of `import apply`. Check the item in Zotero. Do not create it again.
- `collections delete` checks the whole subtree even when Zotero reports no children. It stops on inconsistent listings. The preview warns when the count is a minimum, including when Zotero desktop hides subcollections in the trash.

## [0.37.1] — 2026-12-30

### Fixed

- A permanently deleted item stays out of the mirror if Zotero desktop moves it to or from the trash before it receives the deletion.
- After an interruption during `sync --full`, the next ordinary sync reads unchanged items again if they lost their versions.
- With file syncing off, `attachments add --via connector` now checks the desktop checksum before it adds another copy. It stops if the two APIs disagree about a matching attachment.

## [0.37.0] — 2026-12-30

### Added

- `attachments restore <attachment-key> <backup-file>` checks a local copy against Zotero's checksum. Add `--yes` to restore the missing file without a download.
- `import reconcile <manifest>` checks the items and files of an interrupted `import apply --attach-mode stored` against Zotero desktop. It never creates a copy. The MCP server offers it too.
- `items audit --verify-files` also reports a local file that is not a readable PDF.

### Changed — breaking

These cases used to exit 0 with a partial or empty answer. Scripts that ignored the exit code can now stop.

- Commands that read several pages fail on a repeated, incomplete or changed page.
- `sync` exits 13 if the `items-top` pass fails, or if it cannot settle a pending edit against both item listings.
- `search`, the MCP `search` tool and `tags prune` exit 9 when the mirror has no completed items sync. `annotations search` does the same for a tag, collection or query scope.
- Duplicate resolution, attachment moves and `items trash empty --via local` (exit 9) stop on a trash flag that they cannot read. `items trash empty --older-than` refuses an age that is too large with exit 2.
- `import apply` reports the keys of an identical earlier stored import and stops. Add `--reimport` to create another copy.

### Fixed

- PDF imports recognize a file that the matching item already stores. After a partial import, `import reconcile` can confirm individual deliveries without lifting the retry guard.
- Connector imports with `--to` refuse a collection when its full path is unclear: a parent is missing from the library's collection list or from Zotero's list of save targets, or the parents form a loop. Attachment moves stop if the file changed or went to the trash.
- `tags prune` requires a completed items sync. Local search and the MCP `search` tool no longer report zero matches from an incomplete first sync.
- Duplicate resolution and attachment moves read every form of the trash flag and refuse an unknown one. `items trash empty --via local` also refuses an unknown one. Metadata lookups reject records with a conflicting DOI.
- Snapshot recovery checks the data against its manifest before publication. RIS snapshots end every record with a line break. JSON exports preserve large integers.
- Workflow cancellation stops later steps. The journal keeps earlier writes when operation IDs repeat.
- Copied vault notes keep separate conflict records. A late field update no longer restores a permanently deleted item in local search.
- Full-text sync no longer treats a copy from another source as proof that a missing document is available. Annotation reads reject null items instead of reporting missing annotations.
- `desktop wait` preserves a timeout or interruption during a connector check. The MCP `sql` tool rejects unsupported arguments instead of ignoring them.
- Lists that span several pages refuse repeated, incomplete or changed pages instead of returning a partial result. This covers `--group all`, `items recent`, annotations, `items bibliography` and collection exports.
- `sync` no longer reports success after an incomplete pass. A failed `items-top` pass now exits 13. A change of library during a sync stops all cleanup.
- After you restore an older Zotero database, `sync` reads the live items and the trash whole in one run. Before, an item could stay missing from the mirror, and a library of more than 10,000 items could not finish.
- `sync --full` keeps a pending edit of an item that moved to the trash. It reports the edit in `deleted_upstream` if the item is gone, and exits 13 if it cannot remove the pending record.
- `tail` no longer reports a restored item as deleted. It keeps its position when a page or a deletion list is incomplete.
- `items trash empty --older-than` refuses an age that is too large, which could select the whole trash. It deletes nothing when the trash list is incomplete.
- `collections delete` stops when the library changes while it lists the subcollections. Commands that file items refuse a collection below a trashed one.
- Batch writes check that each answer from Zotero belongs to the item that was sent, and record unchanged items as unchanged.
- `items bibcheck` reads citations after TeX spaces and escaped commands, and reports Zotero citations in Word files that are cut off. An empty CrossRef answer no longer counts as "not retracted".
- `items children` and annotation commands no longer show files of other items when Zotero no longer has the parent.
- `items file` tries the next PDF when the first one is missing. `items summarize` leaves out trashed items and names a text that it cannot read.
- `schema drift --deep` compares the live schema even when the cached version number is the same.
- `annotations search` gives an exit 9 with advice to sync when a tag, collection or query scope needs a mirror that is not complete.
- `doctor` judges the Web API key only from an authenticated request.
- `--deliver` accepts long file names. Profile names and output formats combine as documented. Tables align text with combining accents.
- `library stats`, `analytics`, `items stale` and similar commands stop at once when you interrupt them.

## [0.36.0] — 2026-12-26

### Added

- **`--via local` edits the library through Zotero 10**, without a zotero.org key and
  also offline. Run `zotio auth local` once and choose "Always Allow" in Zotero. It
  covers `items create|new|update|move|add-to-collection|delete|restore`, `items trash
  empty`, `items tags`, `collections create|update|move|delete`, `tags`, `creators`,
  `reading-list` and `journal undo`. Every other library write refuses the flag, and
  nothing falls back to zotero.org. `journal undo` needs the route of the run it undoes.

- **`tail items` reports an item that moves to the trash** as a `trash` event. Before,
  it stayed live for a consumer until the trash was emptied. A workflow that `tail`
  starts gets the key in `trash_keys`. Zotero desktop can leave trashed items out of its
  answer; use the Web API for these events.

- **`watch --workflow-on-change` also runs for changes that another zotio process
  synced** between two cycles: a manual `zotio sync`, an MCP client or `workflow archive`.

- **`library health --fail-on-new` notices a known group that grows.** A duplicate or
  tag-drift group that gains a member, such as a third copy of a paper, is new again.
  `watch --health` does the same. A baseline file from an older version keeps the old
  rule until `--write-baseline` rewrites it, so review the findings before that.

- **`schema drift --fail-on-drift`** exits 11 when the schema drifted, and 9 when drift
  cannot be ruled out: no baseline, or a changed or unknown schema version without
  `--deep`. The JSON has `baseline_schema_version` and `compared` (`global` or `deep`).

- **`items trash empty` names what it destroys.** The plan gives each item's title, type,
  modification date and number of child items, and counts children outside the selection.

- **`items duplicates resolve` names what a merge leaves behind**: the duplicate's title,
  short title, abstract and Extra lines where the kept item has a different value.

- **`vault audit` reports notes with damaged annotation markers**, which `vault sync`
  skips, as `damaged_annotations`, with the repair step.

- **Totals beside limited results.** `reading-list` has `total` beside `count`, and its
  table says "20 of 200 items". `collections gaps` has `summary.items_total`.
  `annotations export` has `truncated` and `total` in `meta`, and says on stderr when
  `--limit` cut the result.

### Changed — breaking

- **One exit code for Ctrl-C, a missing input file and an unreachable provider.** A run
  that Ctrl-C, SIGTERM or SIGHUP stops exits 130 with the JSON kind `interrupted`; it
  was 0, 1, 5, 9 or 11. A write that landed in part still exits 13. A missing input file
  or vault directory exits 2; it was 1 in `items bibcheck`, `export snapshot verify`,
  `workflow run` and most `vault` commands. `import doi|pmid|arxiv|isbn` exit 5 when the
  provider cannot answer; it was 1.

- **Every refused write exits with its HTTP class.** When nothing applied and every
  failure has the same class, the write commands exit 2 (rejected value), 3, 4, 5 or 7
  and print the refusal with its hint. `items move`, `items tags`, `tags delete`, `tags
  rename` and others exited 1 with "mutation incomplete". A version conflict exits 1; it
  was 5 in `items delete|restore|add-to-collection`, `items trash empty` and
  `collections delete|move|update`. Only a `--batch` request that Zotero refuses as a
  whole for its version still exits 5. `import file` exits 13 only when some records
  were created.

- **Creates through Zotero desktop check more before they write.** `items create` refuses
  a field that the item type does not have (exit 2); the desktop moved it into Extra.
  `--via connector` with Zotero closed exits 9; it was 1. `attachments add --via
  connector` without any write access exits 9 before it stores the file.

- **`items create` and `items new` can use the local route by themselves.** This happens
  only after `zotio auth local`, and only for items with manual tags. The result then says
  `"via": "local"`, and `journal undo` of that run needs `--via local`.

- **Demo mode stays inside the sample library.** With `ZOTIO_DEMO` set, `--data-source
  auto` means local, so an open Zotero no longer answers. `--data-source live`, `sync`,
  `watch`, `tail` and applied library writes exit 9 and name `ZOTIO_DEMO`.

- **`sync` refuses to mix two libraries in one mirror** (exit 9). When Zotero desktop is
  open with another account or profile, or one `--db` file serves two libraries, `sync`
  names both and changes nothing. Use `--db` for a second mirror, or `zotio sync --full
  --max-pages 0` to replace this one. A mirror that already mixes them keeps syncing,
  with a warning.

- **`workflow run` refuses unknown keys in a workflow file.** With a misspelled key, such
  as `if` instead of `when`, the step ran unconditionally. `description`, `$comment` and
  `$schema` are accepted as notes. `--resume` of an approved run only warns. `watch
  --workflow` and `tail --workflow` do the same.

- **`workflow run` refuses global flags that its steps do not get**, such as
  `--data-source` and `--via` (exit 2); it ignored them. Put the flag in the `args` of
  the step. `watch --workflow` and `tail --workflow` do the same, but accept `--timeout`
  and `--rate-limit` for their own requests.

- **A `workflow run` preview does not deliver step output.** A step's `--deliver` file or
  webhook runs only with `--yes`, and the step report says so. A scheduled `watch
  --workflow` or `tail --workflow` that posts reports needs `--yes`.

### Changed

- **Highlights are in reading order.** `annotations export` lists each paper's highlights
  by position and not by date added. `vault sync`, `items note-template`, `items
  summarize` and `collections bundle` use the same order, so roman page numbers sort
  correctly. Use `annotations timeline` for order by date.

- **Vault notes list all authors.** The `authors` property of `vault sync` and `items
  note-template` stopped at three names. It lists up to 50, and a longer list ends in
  `et al.`. This and the reading order change existing notes once, at the next `vault
  sync`; `--max-changes` counts them.

- **`library wrapped` counts in your time zone.** Years, months, weekdays and streaks
  followed UTC. `annotations timeline --since` also reads a bare date as local midnight.
  Set `TZ=UTC` for the old, fixed result (not on Windows, which ignores `TZ`).

- **A `--batch` run that applied in part exits 13**, as documented, and not with the
  class of the failed request (`items tags`, `tags delete`, `tags prune`,
  `items enrich`, `journal undo`). A script that waits and retries on exit 7 must also
  handle 13.

- **`tags rename` reports `tag_not_found`**, not `already_renamed`, when items carry only
  another spelling of the tag.

- **`items create --via connector` with collections in the input is a usage error**
  (exit 2, was 1), also in the preview.

- **`sync` refuses `--full` with `--latest-only`** (exit 2). It read one page of each
  resource and exited 0. With `--since-version`, which overrides `--latest-only`, the
  pair still works.

- **MCP tools refuse argument names they do not read.** `command_run`,
  `workflow_submit` and `search` ignored them: a misplaced `dry-run` applied the
  workflow, and a misplaced scope widened a command to the library.

- **`zotio-mcp` refuses a surplus argument** (exit 2). `--allow-unauthenticated false`
  turned authentication off.

- **`doctor` refuses `--fail-on` with `--ensure-live` or `--launch`** (exit 2), which
  skipped the gate without a message.

- **Mutation and workflow JSON prints the outcome first.** `error`, `warnings`,
  `journal` and `result` come before `plan`, and a workflow report prints its
  outcome before the steps. Names and values are unchanged.

- **`--quiet` prints nothing on stdout in every command**, as documented. `doctor`,
  `workflow run`, `feedback`, `profile`, `demo` and piped exports ignored it.
  `init --quiet` asks nothing.

- **`tail` refuses a second resource** (exit 2); it was ignored.

### Deprecated

- **`--idempotent` has no effect** and prints a warning on stderr. It is hidden from help
  and `agent-context`. Remove it from scripts: a later release will reject it.

### Fixed

- **`sync` and `tail` see local changes that Zotero 7 to 9 have not uploaded.** Those
  versions leave such changes out of an incremental listing, so `sync` reads all items,
  trash, collections and saved searches from them on every run, about one local request
  per 100 objects. Zotero 10 and the Web API still answer incrementally.

- **`sync --full` removes deleted collections and saved searches** from libraries with
  100 or more of them.

- **A create that Zotero refused in full can be repeated at once**, for example after the
  missing collection reached zotero.org. zotio refused the repeat for up to 12 hours as
  possibly committed. This covers `items create`, `items new` and the imports that create
  items through the Web API.

- **`annotations search` and `items annotations` refuse an unknown `--color`** (exit 2)
  and list the colors, instead of an empty result.

- **zotio warns when it ignores the key in a `--config` file.** An `api_key` there loses
  to `credentials.toml`, and the next config save removes it.

- **`items bibliography` names the way around its size limit**: export with `--format
  csljson` and render with Pandoc. The CI guide shows the commands.

- **Withdrawn and removed papers count as retracted.** CrossRef withdrawal and
  removal notices were read as corrections, so `items bibcheck` and `library
  health` passed them; a partial retraction now counts as an expression of
  concern. A `--fail-on` gate that passed before can fail for this reason.
  `items bibcheck` reports one finding per cited item, at its most severe
  notice.

- **`items bibcheck --check-retractions` does not pass over a citation key that
  several items hold.** The key is listed under `skipped`, and `--fail-on`
  exits 9. The text output counts a DOI unknown to CrossRef as not checked.

- **`items preprint-check` selects the right items.** It no longer reports
  attachments, items already fixed, or items that only mention another arXiv
  paper, and it finds arXiv records stored under other item types. On the Web
  API it can still miss an item that names arXiv only in its URL or Extra.

- **`library health --fail-on-new` compares findings more precisely.** A
  retraction that follows an expression of concern is new, and title-duplicate
  groups of different item types are separate findings. A change of case, of the
  most frequent tag spelling, or of the data directory no longer makes a known
  finding new. Old baseline files still work, but they cannot tell a concern
  from a retraction, or the item type of a title group. The first
  `--write-baseline` records both, so review the findings before you rewrite.

- **A health baseline no longer resolves what a run did not check.** A narrower
  `--for` or another `--scope` counted unchecked findings as resolved. A
  baseline now records its scope, a mismatch prints a warning, and a rewrite in
  another scope starts fresh for that scope.

- **A health badge no longer looks clean when a check was skipped.** It is grey
  and shows the number of skipped checks instead of a green `healthy` or `no new
  findings`. A refused `--badge` run prints a badge (`setup required` or `empty
  scope`) instead of an error object.

- **`library health` reports are more accurate.** A paper with several
  retraction notices counts once, a scoped run reports `tag_drift` as not
  applicable, an item just trashed through zotio is not counted, and a clean
  report has `"findings": []` instead of `null`. The recommended commands now
  work for title duplicates, incomplete citations, group libraries read over
  MCP, and items in several deleted collections.

- **`zotero://freshness` reports how many rows the mirror holds.** It showed the
  size of the last sync, so a full mirror read as empty after a sync without
  changes.

- **Cancelling an MCP health or related-items read stops its queries.** The
  `zotero://health/` and `zotero://items/{key}/related` resources passed the
  request's cancellation only as far as opening the store; the audit and
  relation queries then ran to completion on a large mirror. They now stop
  when the request is cancelled or times out. `library health`, `items audit`,
  `items enrich`, `items duplicates` and `library prisma` stop the same way on
  Ctrl-C.

- **A cancelled `items enrich` run reports `enrich_interrupted`.** A run
  stopped before anything applied exits 1 with `error.code`
  `enrich_interrupted` in the JSON result. Before, a cancellation that cut
  short the work-queue read or the lookups was reported as
  `enrich_lookup_failed`.

- **Writes follow a group library base URL.** With a local
  `ZOTERO_BASE_URL` that names `/groups/<id>`, reads came from the group and
  writes went to the personal library. Both now use the group.

- **Demo mode never writes to your real library.** With `ZOTIO_DEMO=1`, a create
  with `--yes` was saved through the desktop connector when Zotero was open. It
  is now refused with exit 9.

- **Filing a child note or attachment no longer detaches it.** Zotero makes a
  child standalone when a write files it into a collection. `items move`, `items
  add-to-collection` and `items update --collections` refuse, and `journal undo`
  reports a conflict.

- **`items trash empty` refuses an empty `--older-than` or `--keys-from`.** An
  unset shell variable selected the whole trash.

- **Permanent deletes are safer.** `items delete --permanent` and `items trash
  empty` remove selected children before their parents, so a run no longer stops
  on a 404. The `items delete --permanent` preview counts every descendant that
  it destroys, and the `collections delete` preview counts all nested
  subcollections. `items delete`, `items restore` and `items trash empty` keep
  exit 13 for a partial run.

- **`items restore` leaves an item alone that is not in the trash.** It reports
  `not_trashed`. Before, `journal undo` of such a run trashed the item.

- **`items update` detects an edit made after its plan.** It sends the version
  that the plan read, so an edit in between is a conflict instead of an
  overwrite. It refuses field flags together with `--stdin`, and an empty
  `--tags` or `--collections`; pass `[]` to clear a list.

- **Refused writes exit with their HTTP class.** `items update`, `collections
  move` and `collections update` exited 1 with the raw server response. They now
  exit 3, 4, 5 or 7 with a hint, as `collections delete` does. A conflict still
  exits 1.

- **`items create` reports only what it created.** After Zotero refused a save,
  an unrelated recent item could be reported as the new one.
  `--connector-target` is refused when the create goes through the Web API.

- **`attachments add` does not upload into another client's attachment.** A
  same-named attachment without a file yet counted as an unfinished upload of
  zotio. It is now a conflict, unless its title and content type match this
  upload. `--via connector` refuses a group base URL and `--connector-target`.

- **Collections by name are resolved safely.** `items add-to-collection` matches
  only top-level collections, refuses an ambiguous name, reads the list
  uncached, and reports an unconfirmed create as unknown.

- **Collection writes refuse what Zotero would misread.** `collections move` and
  `collections update --parent-collection` refuse a move under the collection's
  own subtree. `collections create --stdin` refuses a body that would change an
  existing collection. `collections update --stdin` with `parentCollection: null`
  moves to the top level; it reported success and changed nothing.

- **Tag names are trimmed as Zotero does.** `tags rename --to`, `items tags add`,
  `items update` and `items create` refuse a blank name; renaming a tag to a
  blank name deleted it. `tags rename` keeps a merged tag manual if either tag
  was, and undo restores both types.

- **`journal undo` is more careful.** It keeps a created item when you annotated
  its PDF, trashes a created item whose later attachment step failed, reverses
  two writes to one item last to first, reverses only what `items move` changed,
  and reports an item that is already in the trash as a no-op.

- **The local mirror keeps later writes** that zotio has not synced yet, behind
  creator renames and repeated undos.

- **`items duplicates` gives complete advice.** `resolve` names the relations
  that stay with the duplicate and refuses a run with every matcher off, and
  title groups recommend `resolve --title`.

- **Listings are complete.** `items children` and `collections subcollections`
  return every page, and `items trash` no longer lists items that were restored
  or purged in Zotero since the last sync.

- **Smaller fixes.** `items file` returns usable paths on Windows. `items open
  --launch --dry-run` and `doctor --ensure-live --launch --dry-run` launch
  nothing. `items similar`, `items tags list` and `journal list` honour
  `--quiet`, and `items similar` honours `--csv` and `--plain`.

- **Highlights of trashed items no longer appear in item bundles.** `items
  summarize`, note templates, vault sync, `collections bundle` and the MCP item
  bundle still printed highlights whose annotation, PDF or item was in the
  trash. The same outputs now include the highlights of a standalone PDF.

- **Renaming a creator keeps the surname split.** `creators rename` and
  `creators audit fix` split the new name at its last space, so "John van der
  Berg" became first name "John van der", and an institution stored as a
  surname only was cut in two. The split now comes from the stored records.
  `--to "Last, First"` sets it explicitly. Renaming a name to itself changes
  nothing.

- **`creators audit` proposes fewer wrong merges.** It no longer prefers a name
  in capitals as the canonical spelling, except for one-word names such as
  UNESCO. It no longer reads a one-character Chinese, Japanese or Korean given
  name as an initial, and no longer merges institutions whose names only start
  alike. With `--orcid`, a group is promoted only when every alias shares an
  ORCID with the canonical name.

- **`creators audit fix --map` replaces an automatic rename of the same alias**
  instead of refusing. A circular set of mappings is a usage error.

- **Items just trashed through zotio leave the creator audit and the item
  graph.** Until the next sync, `creators audit`, `items related` and the MCP
  graph resources still counted them. `items related` on a trashed item exits 1
  with "item is in trash", also after a sync, where it exited 3. The MCP
  children, attachments and context resources refuse a trashed item.

- **A write is no longer repeated automatically.** After a dropped connection or
  a server error, zotio sent some writes again, also with a write token. Zotero
  stores the token only after the whole request, so the repeat could create
  duplicates. The command now reports an unknown outcome. Reads and rate-limited
  requests are still retried.

- **`--idempotent` no longer reports a locked library as success.** Zotero
  answers HTTP 409 for a locked library or a missing collection or parent, never
  for an object that exists. Creates and deletes that never happened exited 0.
  The flag is still accepted and has no effect.

- **Demo mode never changes your real API key or configuration.** With
  `ZOTIO_DEMO` set, `init`, `auth set-token` and `auth logout` refuse with exit
  10. Before, they replaced the stored key.

- **Workflow steps use the named configuration.** `workflow run`, `watch
  --workflow` and `tail --workflow` pass `--config` to the steps, which used the
  default configuration and so possibly another library. `--max-changes` caps
  every step. Resume requires the same `--config`.

- **A workflow reports steps that ran nothing.** A step with a mistyped
  subcommand or a bare command group fails; it was reported as ok. Resume
  decides a `when` skip again if the step it names runs again, and does not
  repeat a create whose outcome is unknown. `workflow archive --dry-run` is
  refused before the writer lock is taken (exit 2, not 9).

- **MCP calls are safer to read and repeat.** An unclosed quote in `args` is
  refused; "Alzheimer's" named another tag. A truncated write result keeps its
  outcome and run ID, and no longer tells the agent to run the command again.
  `sql` refuses repeated column names, which lost values. Prompts name commands
  that exist on the default surface.

- **`--deliver` handles failed commands.** A delivery that fails after a failed
  command prints a warning, and a command that refuses to start no longer
  replaces the previously delivered file.

- **`doctor` does not call a blocked API healthy.** A bot-wall page is an error,
  and a cached response no longer counts as reachable.

- **Flags and configuration files behave as documented.** An unknown `--select`
  field beside a list exits 2, `workflow status` honours the output flags, `items
  bibliography --data-source live` skips the response cache, values stored in a
  profile beside `agent` are kept, and config files with a UTF-8 byte order mark
  load.

- **`init` stops at a prompt on Ctrl-C.** The process stayed, and the next Enter
  answered yes and saved the setting or the pasted key.

- **`doctor` judges only its checks.** A home folder or configuration path with a
  word such as "error" or "missing" no longer makes a healthy setup exit 11. The
  sync hints of a `--group` run name that group.

- **A workflow step with its own `--profile` uses the group stored in it.** It
  wrote to the personal library. Resume refuses if that profile now selects
  another group.

- **MCP `workflow_submit` leaves no checkpoint behind** in the temporary directory
  after a failed group run.

- **Library text cannot reorder or drive the terminal.** C1 control characters and
  bidirectional overrides are replaced, also in the `workflow run` report and
  grouped analytics. CSV and plain output keep bidirectional marks.

- **A symlinked configuration file keeps its link.** A save replaced the link with a
  file. `auth logout` now clears the key in the linked file too, and fails with the
  file's name when it cannot.

- **`--deliver file:` publishes only a finished export.** A failure keeps the
  previous file, and an empty result writes an empty file. A `ZOTERO_PROFILE` with a
  stored `deliver=file:` no longer makes every workflow step exit 9.

- **`doctor` judges the mirror correctly.** The cursor of `tail` no longer makes the
  cache stale for good, a mirror from a newer zotio is an error, and with a local
  base URL it says that the key was not checked.

- **MCP answers say when they are incomplete.** `zotero://status` and the collection
  and item resources answer `synced: false` until an items sync has completed. A
  `sql` result that lost rows to the size limit says `truncated: true`. `search`
  refuses a non-boolean `fulltext`, and `"C:\papers\a.pdf"` in `args` keeps its
  backslashes.

- **The guides say what works without an API key.** The README, the guides and the
  Claude Desktop bundle now say that reads and new items through the desktop app
  need no key, that edits and group writes do, and that reading while Zotero is
  closed also needs `ZOTERO_BASE_URL`.

- **The update check no longer offers an older release** to a build from source,
  and names `brew upgrade` only for a Homebrew install.

- **`import file` reads BibTeX without losing or corrupting fields.** It expands
  `@string` macros and `#`, decodes LaTeX, reads entries in parentheses, names
  with particles, suffixes and braces, `crossref` and `xdata`, and maps many more
  fields and entry types. A parenthesis in a value no longer cuts the title, and
  a missing comma is refused with its line.

- **`import file` keeps the full RIS record**: volume, issue, pages, ISSN/ISBN,
  publisher, editors, keywords, notes and full dates. Wrapped text such as
  "Er-doped" is no longer read as a tag, and one warning names the fields that
  are not imported.

- **`import file` checks the encoding.** It refuses a BibTeX or RIS file that is
  not UTF-8, and reads CSL JSON with a byte order mark.

- **`import url` reads more pages correctly**: titles with `>` in attributes,
  legacy character sets, JSON-LD with escaped quotes, organisation authors, and
  pages over 1 MiB.

- **DOI metadata is more complete.** Organisation authors and book editors are
  kept, XML entities are decoded, the publisher of a dataset, software, thesis or
  report goes to the field of its type, and a chapter gets its volume as book
  title with the series in its own field. `import doi` accepts the `doi:` and URL
  forms.

- **`import pmid` and `import arxiv` refuse an answer about another article.** An
  invalid arXiv ID no longer previews an item titled "Error". `import pmid` reads
  names with three initials, suffixes and study groups.

- **`import resolve` proposes one item for several PDFs of one DOI**, and marks a
  discovered work that the library already holds as a duplicate. `import apply`
  refuses a manifest entry with an unknown action; it was skipped without a
  message.

- **`import <resource>` reports what it does.** It refuses `--via connector` and
  `--connector-target`, accepts a byte order mark, counts unreadable lines as
  invalid in its preview, and reports an unchanged upsert as `no_op`.

- **`import discover` and `collections gaps` accept an unknown DOI.** A DOI that a
  registry does not hold has no references; it no longer counts as a failed
  source. `candidates` counts what `--limit` left out.

- **`items enrich` fills only fields that are still blank on the live item.** It
  could replace an abstract or an author list added since the last sync. A
  repeated `--missing-pdf` run with linked files reports `no_op`.

- **`items enrich --missing-doi` matches authors and titles more strictly.** It no
  longer accepts another author's work when the family name is Du, Le, Da or Al,
  or when two organisations share their last word. Titles match regardless of
  markup, entities and Unicode form, and OpenAlex searches with a comma find
  their work. Two rate-limit answers for one wait no longer drop a provider.

- **`items find` finds more exact matches.** `--isbn` matches any hyphenation,
  ISBN-10 and ISBN-13, and fields with several ISBNs. `--doi` and the import
  duplicate check read a `DOI:` line in Extra.

- **Items just moved to the trash leave the work queues.** `items enrich`, `items
  missing-pdf`, `items find`, `import discover` and the citation key checks no
  longer include them, so near-title rows no longer have a `trashed` field.

- **`desktop status --quiet` and `desktop wait --quiet` print nothing.**

- **An author with one name no longer fails the import.** Zotero refuses a creator
  that has only a last name, so a record by "Plato" was not created. Every import
  source now writes one name as a single name, and a RIS name without a comma
  stays whole.

- **DOIs are read out of web addresses.** A resolver URL in a `doi` field and a
  publisher PDF link with a query, a version or `.pdf` after the DOI now give the
  DOI itself.

- **A small crafted file or page can no longer stall an import.** Macros, shared
  fields and nested or unclosed markup have limits.

- **An audit refuses a library that is only partly synced.** `items audit`, `items
  duplicates`, `items authors`, `items bibcheck`, `items retract-check`, `items
  venues`, `items stale`, `items citekey-conflicts`, `items missing-pdf`, `items
  unfiled`, `items related`, `tags audit`, `tags inventory`, `creators audit`,
  `library wrapped` and their fix commands exit 9 when the first items sync has not
  finished. They reported zeros, or part of the library, with exit 0. `library
  health` warns there and never writes a baseline from it, and `zotero://health`
  answers `synced: false`.

- **Manuscript citations are read more completely.** `items bibcheck` and `items
  bibliography --manuscript` read the natbib, biblatex, csquotes, REVTeX and
  apacite commands, and Pandoc keys with accents and `@{...}`. They no longer read
  Quarto and pandoc-crossref labels, URLs, HTML comments, `\verb` text or macro
  parameters as citations. A `%` inside `\url{}` no longer hides the rest of the
  line. A `--fail-on` gate can therefore report more or fewer findings.

- **An empty `--keys-from` no longer widens `tags audit fix`** to the whole
  library. It is refused with exit 2.

- **Suggested commands name their group.** Commands from `creators audit`, `items
  audit`, `items bibcheck`, `items preprint-check` and `collections gaps` carry
  `--group` when the run did.

- **`creators audit` and `creators rename` handle more names.** A one-word name is
  written in the single field; Zotero refused it before. A comma means "Last,
  First" unless a suffix such as Jr. or Ph.D. follows. Variants are found whatever
  the item order, and `--orcid` no longer exits 13 for a DOI that CrossRef does not
  hold.

- **`collections gaps` and `import discover` read Semantic Scholar references
  again.** Every answer with a CorpusId failed to decode.

- **`items preprint-check` says when `--limit` left preprints unchecked**, and
  preprints of other servers no longer use up the limit of `fix`.

- **`library health --badge` prints a badge for every refused run.**

- **Smaller audit fixes.** `collections stats --csv` and `--plain` are refused,
  because they printed the venues only. `library stats` counts "1498-1501" as 1498.
  `schema new-item-template --item-type note` works. Audits remove control
  characters from library text and offer no command to copy for such a name.

- **The citation check fits each item type.** `missing_citation` no longer flags
  complete cases, statutes, emails, patents and podcasts, and does not require an
  author on legal sources. It now requires a book title on book sections. A
  `library health` gate can change for these reasons.

- **Items just trashed through zotio leave the audits.** `items audit`, `tags
  audit` and its fixer, `tags inventory`, `items authors`, `library stats`,
  `collections stats`, `collections gaps` and `library prisma` still counted them
  until the next sync.

- **`tags audit` keeps the clean spelling on a tie** and counts an item once.
  `tags inventory` has a stable order and lists the tags of unfiled items. `items
  authors --collection` with an unknown key exits 3.

- **`items audit --verify-files` runs alone.** Other checks named beside it were
  dropped without a message; the combination is now a usage error. It honours
  piped JSON, `--csv`, `--plain` and `--quiet`.

- **Statistics read free-form dates and conference names.** `library stats` and
  `collections stats` find the year in dates such as "19 March 1998" and count
  conferences as venues. Both, and `collections gaps`, exit 9 on a mirror whose
  first items sync has not finished.

- **`collections gaps` treats a DOI in Extra as held**, and warns when `--limit`
  left items unscanned.

- **`schema drift` says what it compared.** It no longer reports "unchanged" when
  the schema version changed, and `--update` keeps a deep baseline deep.

- **PDF imports use the paper's own DOI.** `import scan`, `import resolve` and
  `import pdf` read it from the first page. A paper without a DOI is no longer
  taken for the first work that it cites.

- **Connector creates go to the right place.** An item goes into the collection
  named in its own body, also without `--to`, and a create that Zotero saved
  despite an error is still filed. With a group library selected in Zotero,
  creates go to the personal library, and `import file` asks you to select My
  Library. A group collection with the same path no longer makes `--to`
  ambiguous. `attachments add --via connector` creates its temporary parent in
  the personal library.

- **A create never reports an older item as the new one.** An existing item with
  the same title could be taken for the create, and `journal undo` then trashed
  it.

- **Connector flags are refused where they have no effect.** `--connector-target`
  is refused when a create goes through the Web API. `import apply` refuses `--via
  connector` for creates that only the Web API makes, and `--fetch-pdf` with
  `--attach-mode linked-file`.

- **Deleting a failed manifest entry no longer duplicates the entries after it.**
  A rerun of `import apply` created them a second time. Upgrade note: before you
  apply a manifest again that an older version applied, run `zotio sync` and
  `import resolve` on it.

- **A file name can no longer run a command.** The resume command that `import
  apply` prints quotes the path for the shell. A name with `$(...)` in it ran as a
  command when the text was pasted.

- **`items enrich` does not write another work's metadata.** It stops with
  `identity_changed` when the live item has another DOI, PMID or title than the
  synced copy. A refused create no longer deletes a PDF that was there before, a
  rerun with `--attach-mode linked-file` no longer attaches the file twice, and a
  landing page is not attached as a PDF. `--repair-pdf` with a `library health`
  report repairs only the findings that recommend it; it attached a second PDF to
  every other item in the report. `--keys ""` is refused; it worked on the whole
  library.

- **An unconfirmed import is not repeated on another route.** When Zotero desktop
  never confirmed an `import file` or `import apply`, a rerun through the Web API
  created every record again. It is now refused; `--reimport` overrides it. A
  rerun of `import url` after midnight no longer creates the item a second time.

- **`import pdf` settles its destination before it saves.** `--to` and an existing
  `--collection-name` need no Web API key. An ambiguous name, a file that is not a
  PDF, an unknown `--connector-target` and a selected group library are refused
  first. Two files of one DOI create one item; `--on-duplicate create` makes both.

- **`import scan` reads PDFs safely.** Crafted files no longer crash or stall it.
  DOIs with escaped characters or in the old SICI form are read whole or not at
  all, and an arXiv PDF finds its arXiv item in the library.

- **`import apply` says what it leaves out.** Creates without metadata are named in
  a warning. A manifest that is not UTF-8 is refused. Created items reach the
  local mirror at once, and a linked file must exist before its item is created.

- **A mirror without a complete items sync is not an empty library.** `import
  discover`, `import monitor`, `import pdf` and `items find` no longer take every
  work for new. `import monitor` keeps a work that shares its title with another
  one as a `skip` entry, and says when OpenAlex ended a search early.

- **Provider metadata is stored as Zotero takes it.** `import url` uses DataCite
  for datasets, software and preprints, and software creators have the right role.
  Titles keep their subtitle and lose escaped or MathML markup. "Kurt Vonnegut,
  Jr." has the family name Vonnegut. An old arXiv ID is stored without its subject
  class.

- **`import file --via connector` refuses a broken or non-UTF-8 file**, which
  Zotero read partly or with replacement characters.

- **`items find --isbn` refuses a malformed ISBN** and accepts any kind of dash.
  Hints keep `--group`.

- **`items enrich --validate` and `items retract-check` cover a DOI in Extra.**
  `items enrich` warns when `--limit` left items out, and matches titles with or
  without a subtitle.

- **`--fetch-pdf` is refused before the item exists.** `import url`, `import isbn`,
  `import pmid` and `import arxiv` created the item through the Web API, then failed
  and advised a rerun that made a second item.

- **The missing-PDF check is fast on a large library.** `items missing-pdf`, `items
  enrich --missing-pdf` and `library health` read every attachment for every item.

- **`items enrich --validate` refuses a `--missing-*` mode beside it**; it ignored
  the mode.

- **`items related` honours its source and output flags.** It refuses
  `--data-source live`, which silently read the mirror, and `--csv`, `--plain`
  and `--quiet` no longer print the table.

- **`vault resolve` acts on the right note.** The command that `vault push` and
  `vault pull` print names the item key, so it works when notes have no citation
  key or share one. `vault resolve` refuses an empty or ambiguous target and
  accepts a file name.

- **`vault pull` keeps code as you typed it.** Code spans and fenced blocks no
  longer show `&lt;`. Upgrade note: if an older `vault pull` left `&lt;` or `&amp;`
  inside code in a note, correct it before the next push, because `vault push` now
  sends code exactly as written.

- **`vault sync` writes safer notes.** Titles such as `1984` or `true` stay text, a
  title with a line break stays on one line, and a lone carriage return in an
  abstract or annotation is a line break. A push no longer mixes line endings in a
  CRLF note.

- **Control characters in library text do not reach the terminal** from vault
  reports, `export snapshot verify`, `library wrapped`, `items cite`, `items
  bibliography` and `items summarize`, and no longer break the wrapped card.

- **`export snapshot --data-source local` leaves out items just moved to the
  trash**, and `items summarize` keeps a title with a line break on its heading
  line.

- **An offline search finds what you typed.** A search for "item" or "collection" no
  longer returns every item or collection. Collections, saved searches and tags are
  found by name, `(cats OR dogs) behavior` works, `--limit 0` returns every match, and
  `--json` honours `--select`. Upgrade note: run `zotio sync --full` once so that a
  mirror from an older version finds collections, searches and tags by name.

- **A local list says when it is incomplete.** Item, children, collection member and
  tag lists exit 9 until a first sync has run, and warn while it is unfinished. A live
  read through another Zotero API, or in demo mode, no longer changes the mirror.

- **`sync` and `tail` refuse a name they do not know** (exit 2). `tail` accepts only
  collections, items, searches and tags, because it cannot report deletions for other
  resources. Each failed resource has exactly one `sync_error` event.

- **`sync` keeps the mirror complete in more cases.** `--full` removes erased saved
  searches also in a library with 100 or more, and a note or PDF of a trashed item that
  an interrupted `--full` lost comes back with the next sync.

- **`watch --health-check-preprints` reports a published preprint once**, also on the
  first cycle, with `--once` and after a restart. With a webhook it repeats until a 2xx
  answer.

- **`sync --quiet` and `watch --quiet` print nothing on success.** Errors and warnings
  still reach stderr.

- **Schema commands and item templates work offline** from the mirrored schema; an
  unknown item type exits 3.

- **`searches materialize` does not detach an item** that has got a parent since the
  search ran.

- **`--db` leaves the mode of a foreign folder alone**, and new database files are
  private from the start.

- **Smaller sync and read fixes.** Sync advice in a `--group` run names the group.
  `--group all --json` prints JSON also when every library fails. Ctrl-C ends
  `--keys-from -` while it waits for input. Looking up an item's annotations no longer
  reads all annotations of the library.

- **`import scan`, `import resolve` and `import pdf` recognise a PDF that the library
  already stores** by its content. A second pass over a folder imported every book and
  scan without a DOI again.

- **`import url` and `import doi` store the right names and titles.** A Wikipedia
  article keeps its own title, authors of PubMed pages and Chinese and Japanese names
  are no longer reversed, and "World Health Organization" is one name. Books, chapters
  and proceedings papers keep their publisher and ISBN.

- **`import file` reads Mendeley and EndNote BibTeX.** Braced escapes in URLs and DOIs,
  several URLs in one field and one keyword to a line are read correctly. `--yes`
  without a Web API key exits 9, as documented, not 13.

- **A large stored import is much faster.** `import apply --attach-mode stored` read
  the new items again for every entry.

- **`import <resource> --input` refuses a file that is not UTF-8**, which it stored with
  replacement characters, and reads lines longer than 1 MiB.

- **`items enrich --batch` continues after an error in every category**, as its help
  says, and `items find --arxiv` also finds an item that holds only the arXiv DOI.

- **Annotation commands find every annotation.** `items annotations` lists the
  highlights of a paper, not only those of an attachment key. Scoped `annotations
  export`, `timeline` and `search` no longer skip papers with an outdated child count
  or standalone PDFs, accept `query:` scopes that match collections, attachments or
  notes, name the owner of every live result, and report an unknown item or
  collection (exit 3). A Word file or web link no longer stops them on the Web API.

- **One annotation answer has one source.** A run no longer mixes live and local data
  when Zotero closes in the middle, and `items note-template` does not either.

- **`annotations export --agent` and `--compact` keep the annotations**; the rows came
  out empty. Markdown shows image and ink annotations and the page of comments.
  `--color` knows magenta and gray. `timeline` and `search` honour `--csv` and
  `--plain`; `annotations export` refuses them (exit 2).

- **`reading-list` reads the whole queue** with `--limit 0` or a limit above 100, and
  `journal undo` restores an automatic queue tag as automatic. A tag with a leading
  hyphen is read literally there and in annotation scopes.

- **`library wrapped` counts the right items.** It leaves out trashed items, counts
  book, proceedings and publisher venues like `library stats`, and is much faster on a
  large library.

- **A `--data-source` that a command cannot honour is refused** (exit 2) instead of
  ignored: `local` by `items cite` and `items bibliography`, `live` by `vault sync`,
  `vault audit` and `items summarize`.

- **`vault conflicts` forgets solved conflicts**, and `vault audit` recommends `vault
  pull` for a changed child note.

- **`export tags` works on the Web API.** `items summarize` refuses an item key
  together with a scope, and `items summarize` and `vault sync` refuse an unknown
  `--collection` key.

- **`items similar` and `items summarize` exit 9 on an unfinished mirror**, instead of
  answering from a part of the library.

- **`library stats` counts PDF coverage in a fraction of a second** on a large library.
  It read every attachment once per item.

- **`items fulltext` accepts an attachment key** on the live API too.

- **`export snapshot verify` works for a snapshot made with `--limit`.** It always said
  that the library changed during the read. An item in the trash counts as removed.

- **`vault conflicts` drops the record of a settled note** also when you re-created the
  note or its citation key changed.

- **A change that was made is reported as made.** `workflow run --yes`, `profile save`,
  `auth`, `feedback`, `import` and `import snapshot` exited 2 after the change when
  `--select` matched nothing in the result. They now print the whole result.

- **The command line beats a profile.** `--json`, `--csv`, `--plain` or `--agent` wins
  over a stored format, and a stored `--timeout` no longer limits `desktop wait`. A
  symlinked `profiles.json` keeps its link.

- **Zotero's switched-off local API is named as such** instead of asking for an API key.
  `doctor --ensure-live` exits 9 for it and for a Web API base URL, and `init` fails
  when Zotero refuses the items read. `init --json` asks its questions on stderr.

- **`doctor` judges the cache age only by what a plain `zotio sync` refreshes.**

- **Configuration values survive a missing shell.** `ZOTERO_CONFIG` and
  `--deliver file:` expand `~`. The Zotero environment variables and MCP tokens lose
  stray whitespace, and token input a byte order mark.

- **`groups list`, `import targets` and `profile list` print real CSV and plain rows.**
  Terminal cards show the fields of each item, also below a note.

- **`analytics` counts an item once per creator** and leaves out just-trashed items.

- **MCP `search` reports an unfinished mirror** instead of zero matches, and one long
  row no longer empties a result list.

- **Smaller command fixes.** A 404 hint names the group's own list command. Cache
  invalidation waits up to 2 seconds for a slow disk.

- **`items enrich` takes a named cohort whole.** The default limit of 25 items per
  category applies only to a run over the whole library, as documented; it also cut
  `--scope`, `--collection`, `--keys` and `--keys-from`.

- **A base URL that zotio cannot use is a configuration error** (exit 10), for example
  `http://api.zotero.org` or a desktop on another host. zotio read the personal library
  of the local desktop instead, and `sync --group` stored it in the mirror of the group.

- **`journal undo` does not strand items that Zotero has not synced yet.** It refuses
  before its first write, and `--continue-on-error` undoes the rest. An item erased since
  the run is a no-op instead of a failure that closes the run.

- **`items create` checks `--connector-target` before it saves**, files into the personal
  library when a group is selected in Zotero, and no longer reports an earlier item of
  the same title as the new one.

- **Trashed items and collections stay out of more commands.** `items stale`,
  `items unfiled`, `items venues` and `tags prune` skip items trashed since the last
  sync, `items duplicates` and `library health` report live items only, and
  `items file` by collection name ignores trashed collections.

- **More commands refuse an unfinished or empty mirror** (exit 9): item counts in
  `analytics`, and `tags prune`. Audits refuse a mirror that holds only the Zotero
  schema; an empty library that was synced stays valid.

- **Request bodies must be UTF-8.** `--stdin` and `--items` input in another encoding is
  a usage error, and `collections create` refuses more than 50 collections in one input.

- **An export that stopped halfway is not posted** to a `--deliver webhook:` sink.

- **`items recent` uses one source for the whole result**, `items similar` refuses
  `--data-source live`, and `items new` exits 4, 7 or 5 when the template request is
  refused, limited or fails.

- **`import pdf --on-duplicate attach` refusals name commands that work**, and an
  attachment title with outer white space no longer breaks a retry.

- **`profile save` works while `ZOTERO_PROFILE` names a profile that does not exist
  yet**, and the error names the variable.

- **Smaller command fixes.** `items stale` is fast on a large library. `items venues`
  groups names that differ only in outer white space. `which` no longer answers "delete
  a tag" with `items delete`. Ctrl-C ends a `--stdin` read. The desktop preview of a
  permanent delete says that it does not count annotations.

- **`vault sync` refuses a blank selector** (exit 2). A blank `--collection`, `--tag`,
  `--item-type` or `--scope` synced the whole library.

- **`vault sync` and `collections bundle` refuse an unfinished mirror** (exit 9) instead
  of writing notes or a package with items missing.

- **A finished export or vault write is reported as finished**, also when `--select`
  matches nothing in the report. It exited 2 before.

- **Manuscript checks follow merged items.** `items bibcheck` and
  `items bibliography --manuscript` find the item that replaced a merged one in Word and
  LibreOffice files, and count a citation in a Word text box once.

- **Full-text search finds a PDF without a parent item**, in `search --fulltext`, the MCP
  search and `items summarize --focus`.

- **Cases, statutes, emails and patents show their title and year** in vault notes,
  citations, annotation exports, the reading list, snapshot reports and
  `library wrapped`.

- **Vault notes and citations name authors only.** Without an author they name the main
  role of the item, then the editors, but never the recipient of a letter or an
  interviewer. The next `vault sync` updates the metadata lines of existing notes.

- **Smaller export fixes.** `collections bundle` lists only works in
  `bibliography.json`. The `library wrapped` card keeps long names clear of the coverage
  bar. Advice to run `zotio sync` names the selected group.

- **On the desktop API, `sync` reads all tags every time.** A tag added or removed after
  the first sync never reached the mirror.

- **Libraries with more than 10,000 tags sync with the default `--max-pages`.** Every
  sync and `watch` cycle failed before.

- **`sync` exits 4 when Zotero refuses access to the items.** It exited 0 with an old
  mirror, so a scheduled job did not notice.

- **`sync --full` keeps items that move while it runs.** On Zotero 7 and 9, an edit during
  the sync could drop an item from the mirror.

- **`tail` refuses what it cannot do.** `--dry-run` exits 2, because it delivered and used
  up the events. `tail tags` on the desktop exits 9. `tail --follow=false` exits with the
  code of the API failure.

- **`tail` starts again when the library version goes back**, for example after the
  upgrade to Zotero 10, and prints a warning. It stayed silent for good before.

- **`watch` and `tail` show the steps and plans of a workflow preview.**

- **A local `search` shows a full-text match as item key, attachment key, title and
  passage** instead of the whole document text. `--json` honours `--compact`, and so
  `--agent`.

- **A saved search evaluated offline leaves out trashed items.**

- **`library health --group all --fail-on` lists the findings of the libraries that
  failed the gate** at the top level.

- **A later edit of a tag or collection list is not hidden in the mirror.** After
  `items update --tags` or `--collections`, it could stay hidden for up to 7 days.

- **`sync` works in every time zone.** Where the zone has no name of its own, for example
  in Nepal, Iran, Afghanistan and Myanmar, every sync after the first one failed,
  because the stored sync time could not be read back. Existing mirrors work again.

- **An answer that is not what was asked for is refused**, also with status 200.
  `sync --fulltext` stored a proxy page as the text of a PDF, `sync` could store an error
  object as an item, and `tail` took one for "no deletions". If a PDF text is wrong from
  before, run `zotio sync --full --fulltext` once.

- **The preview line of `watch` and `tail` lists only items that would change.**

- **`items create` and `items new` keep child items under their parent.** Zotero's
  connector drops the parent, attachments, annotations and relations, so these now go
  through the Web API; with `--via connector` or `--connector-target` they are a usage
  error. `items create` refuses an object without `itemType`, which became an empty web
  page.

- **Nothing is filed under a parent in the trash.** `items create`, `attachments add`,
  `import apply`, `import pdf`, `vault resolve --recreate` and `collections create`,
  `move` and `update` refuse it, because the new object would go with the parent when the
  trash is emptied. `vault push` skips such a note and says how to restore the item.

- **An empty selector does not change what a write means** (exit 2): `--to` or `--from`
  of `items move`, `--to` of `items new`, `--parent-collection` of `collections create`.

- **`attachments add` stores an EPUB as an EPUB**, shows Zotero's reason for a rejected
  linked file, and refuses a linked file in a group library before the preview.

- **`items file` finds the PDF of a regular item again.**

- **`tags delete` and `tags rename` refuse a name that contains ` || `**, which Zotero's
  search reads as OR.

- **`tags audit` suggests no rename that always fails** for a name with ` || `; it names
  `tags audit fix` for it.

- **`items delete --permanent` refuses an API key without notes access** (exit 9).
  Zotero hides notes from such a key, so the preview did not count the child notes that
  the delete destroys.

- **`journal undo` recognizes an unsynced create without a mirror too**, and reports it
  as a conflict instead of a deleted item.

- **`attachments add` stores web pages and text files with the bare content type**, so
  Zotero opens them in its reader.

- **`--db` refuses a database that another application created**, such as Zotero's own
  `zotero.sqlite`. `sync`, `tail` and `workflow archive` wrote zotio's tables into it.

- **`items retract-check` and `items missing-pdf` refuse an unknown `--collection`**
  (exit 3). A mistyped or deleted key gave an empty result with exit 0, which read as
  "nothing retracted" and "no PDF missing". A script that passed before can fail for this
  reason.

- **A scoped `--verify-files` check covers the PDFs that the scope selects themselves**,
  in `library health` and `items audit`. A PDF without a parent item was left out, so the
  gate passed over its missing file. A `--fail-on` gate that passed before can fail, and
  `--fail-on-new` can report such a PDF as new once.

- **`items create` over Zotero desktop finds the keys of all items of a large batch.**
  Items past the 50 newest waited 30 seconds each and got no key.

- **`items restore` and `journal undo` warn when a restored item still lies under a
  parent in the trash**, because emptying the trash destroys it.

- **The preprint checks use only an item's own arXiv ID**, not one that Extra mentions in
  a sentence. This holds for `items preprint-check`, its `fix` and the preprint watch.

- **An API key that cannot read notes no longer hides them silently.** `tags rename` and
  `tags delete` warn, `journal undo` leaves created items in place, and
  `items trash empty` refuses (exit 9).

- **Nothing is filed into a collection in the trash.** `items move`, `items create`,
  `items new`, `items update`, `searches materialize` and the import commands refuse it.
  `items update` also refuses a parent in the trash.

- **`items duplicates resolve` keeps a tag manual** when either copy had it as a manual
  tag.

- **A write that changed nothing says so.** For one item, `tags rename`,
  `creators rename` and `tags audit fix` say when nothing was renamed, and `items move`
  says when the item was not in the `--from` collection. `journal undo` names a field or
  tag that it left because someone changed it since the run, and says plainly that a
  merge that stopped part way cannot be undone.

- **Creates keep manual tags.** Zotero's connector stores them as automatic tags or drops
  them. After `zotio auth local`, `items create` and `items new` send items with manual
  tags through the Zotero 10 local API instead; undo such a run with `--via local`. In the
  other cases, `import apply` included, a warning says what happened to the tags.

- **`attachments add --via connector` leaves no stray file without a key.** It stored the
  file under a temporary item and only then found that it could not move it. It now exits 9
  before anything is sent, or uses the permission from `zotio auth local`.

- **`import file --via connector` waits for large files.** zotio gave up after 30 seconds,
  which is about 450 records, and reported every record as unknown while Zotero went on
  importing. The limit now grows with the number of records, also for `items create` and
  `import apply`, unless you set `--timeout`.

- **Creates through Zotero desktop find items with decomposed accents.** Zotero stores a
  title from a PDF or a macOS file name in composed form, so zotio waited 30 seconds and
  gave no key for `journal undo`.

- **`items create` refuses a field that the item type does not have** (exit 2). Zotero
  desktop moved it into Extra and zotio reported success.

- **`--via connector` with Zotero closed exits 9**, as `--via local` does; it was 1. A
  value that Zotero rejects under `--via local` exits 2 and no longer asks for an API key.

- **Smaller fixes.** `tags audit fix` plans with one read of the mirror.
  `creators rename` and `creators audit fix` accept a scope of more than 32,766 items.
  The MCP collection manifest shows titles for cases, statutes, emails and notes. A
  stored-upload refusal no longer suggests a linked file for a group library.

- **`sync --full` keeps a deleted collection until its items are read.** If the items
  pass failed, items in the mirror kept the name of a collection that no later sync
  repaired.

- **`sync` and `tail` accept only a list as a listing.** A proxy page such as
  `{"status":502,"data":[]}` with status 200 could count as an empty library. `tail`
  exits 5 on it and holds its cursor.

- **An old title, tag or collection list no longer returns to the mirror** after
  `journal undo` and a second change of the same field, while Zotero still syncs.

- **The sync age is correct after a change of time zone.** Commands could name a newer
  resource as the oldest one.

- **A write waits for another zotio process.** A sync, a cache write or a
  permanent delete that overlapped another process's write failed at once with
  "database is locked". It now waits for the other writer.

- **A data directory path may contain `?`, `#` or `%`.** Writes went to a
  different file than reads when the path contained `?`.

- **`sync` no longer misses objects that move while it reads.** An unchanged item
  could be skipped for good when items were deleted and added during a large
  listing. The skipped objects are now fetched, or the checkpoint stays. `sync
  --since-version` above the stored version no longer skips the changes between
  the two.

- **A first sync of a large library completes.** A first items sync that stops at
  `--max-pages` (above 10,000 items) continues where it stopped. Before, each
  rerun started over and never finished.

- **Erased and moved items are mirrored correctly.** Emptying the Zotero trash no
  longer brings the notes, attachments and full text of the erased items back
  into search and local lists. `sync --full` removes the full text of erased
  attachments. A note or attachment that moved before its old parent was deleted
  for good is no longer hidden. On the desktop API, items of an erased collection
  are repaired also when they have children or sit in the trash.

- **`sync --fulltext` sees text that Zotero indexed again locally**, and keeps the
  stored copy when Zotero has lost its own.

- **An unconfirmed local write that expires takes Zotero's current copy.** After 7
  days the marker went away, but the old local value stayed.

- **Local lists sort like Zotero.** With `--data-source local`, and with `auto`
  when Zotero is closed, `date` sorts newest first and as dates, `--direction`
  works without `--sort`, and institutional authors sort by name. A sort that the
  mirror cannot reproduce (`addedBy`, `numItems`) exits 9.

- **Local lists filter and search like Zotero.** `--item-type` and `--tag` accept
  `-x`, `a || b` and `\-x`, and tags match without regard to case and accents.
  `--query` searches the title, creators and year of top-level items. `collections
  items` and `collections tags` include child notes and attachments, and `items
  get` and `items children` work for items in the trash. `items get --format
  bibtex` and other rendered formats exit 9 offline instead of printing item JSON,
  and `collections top` exits 9 offline (it was 5).

- **Rendered lists are complete.** `items list`, `items top` and `collections
  items` with a format such as `bibtex`, `ris` or `csljson` returned only the
  first 25 records from the Web API. They now return all of them. A format that is
  one document is refused above 100 records.

- **Saved-search results are read as one state.** `searches materialize --prune`
  and `saved-search:` scopes start over when the result changes while it is read,
  and exit 9 if it keeps changing. Offline, a search over a collection leaves out
  subcollections in the trash.

- **`--scope collection:KEY` refuses an unknown key.** It exits 3, or 9 if
  collections were never synced, instead of reporting an empty, clean result.
  `query:` scopes count items only, and items just moved to the trash are left
  out.

- **`watch` and `tail` stop cleanly.** They exit 0 on Ctrl-C or SIGTERM also in the
  middle of a cycle; `--once` and `--follow=false` still fail when interrupted.
  `watch --health` no longer blocks other zotio commands while it looks up
  retractions and preprints.

- **`--keys-from` accepts a file with a byte order mark**, as Windows PowerShell
  writes it.

- **Unconfirmed local writes expire after 7 days in every time zone.** The age
  check was off by the UTC offset.

- **`vault sync` keeps your own properties and notes.** It could delete
  frontmatter properties whose names have a space, a dot or a non-ASCII letter,
  and comments. A note with damaged annotation markers could lose its Notes
  section on the second sync; such a note is now skipped with a message.

- **`vault sync` handles more note files.** It recognises a note that starts
  with a byte order mark, or whose empty Logseq property lost its trailing
  space, and keeps CRLF line endings. Citation keys that differ only in case get
  separate notes, and the run continues when one note cannot be written. Values
  from Zotero can no longer break note properties or imitate the markers that
  zotio writes.

- **`vault push` never overwrites a child note that it cannot prove it wrote.**
  It reports a conflict instead. `vault resolve --recreate` refuses while the
  bound note still exists. A push keeps indentation and repeated spaces, so
  nested lists and code survive a pull, and a note with Windows line endings no
  longer causes a rewrite of the Zotero note.

- **`vault pull` and `vault resolve --keep-remote` read notes edited in
  Zotero.** Formatting becomes Markdown. A note with content that Markdown cannot
  hold (tables, images, alignment) is refused. A pull no longer reports a
  conflict for a tag-only change, turns quotes, callouts and `&` into HTML
  entities, or drops paragraphs that look like the note header.

- **Note links point to the item's own library.** Links in vault notes and
  `items note-template` open the group library also without `--group`. The
  template also uses the citation key field and keeps a multi-line abstract in
  its Logseq block.

- **`vault audit` text output says when the audit is incomplete.**

- **The MCP HTTP transport refuses every oversized POST with 413.** A body
  over 4 MiB sent chunked, without a `Content-Length`, got a 400 JSON-RPC
  parse error; it now gets the same 413 as a body that declares its length.
  The 413 goes out as soon as the body passes the limit, also when the
  client then stops sending.

- **`export snapshot --format bibtex` keeps citation keys unique.** Two works
  with the same generated key were written as two entries with one key, which
  BibTeX and biber reject. The later entry now gets a suffix (`key-1`), and a
  resumed run writes the same bytes as an uninterrupted one.

- **`items bibliography --format bib` returns one sorted bibliography.** Above
  50 entries it joined blocks that were sorted and numbered separately. Up to
  150 entries of a library, collection, tag or query scope now come from one
  request. Larger selections, and manuscripts that cite more than 50 works, are
  refused with exit 2; use another `--format` for those.

- **`items bibliography` reports what it could not include.** It fails when
  Zotero omits a selected item, `count` counts only entries, and a tag scope
  such as `tag:-draft` matches that tag literally.

- **BibTeX exports keep entry keys unique** across batches and after a `%` in a
  URL. A manuscript export refuses to rename a key that the manuscript cites.

- **`collections export` is complete and consistent.** An item filed in several
  collections appears once. The export fails if the library changes while it
  runs, and never mixes live and mirror pages. CSL-JSON also works from the Web
  API and no longer holds records for notes and attachments.

- **More manuscript citations are read correctly.** Citations in Strict Open XML
  `.docx` files are found, and deleted citations in `.odt` tracked changes are
  ignored.

- **`items summarize` gives the same text for one item and for a collection.**
  It falls back to EPUB and snapshot text, empty annotations do not use up
  `--max-annotations`, and a partly indexed document is marked as truncated.
  `--quiet` prints nothing, and an empty cohort gives `"items": []`.

- **Live `items fulltext` tries every PDF of the item**, and `items cite --style
  csljson` obeys `--quiet`.

- **`--deliver file:` refuses the command's own output file** for every output
  flag, as a usage error. A webhook URL no longer appears in an error message.

- **`export` refuses extra arguments**, and `import url` and `import translators`
  stop a redirect loop after ten hops.

- **`export snapshot verify` refuses a file that is not an intact manifest.**
  Any JSON object, and a manifest with item entries removed or edited, passed
  `--fail-on-drift`. The item count and digest must now match the item list.
  Manifests written before v0.5.0 hold no item digests and are refused too;
  before, verify reported every item in them as changed.

- **`export snapshot --dry-run` refuses the paths the real run refuses.** The
  preview listed a symlink or a directory as a file it would replace and
  exited 0.

- **The zotio logo is legible in dark mode.** The favicon's dark ring almost
  disappeared on a dark browser tab; the mark now sits on a paper-colored
  tile. The z in the dark README and docs wordmark is a lighter indigo. New
  brand files: `logo-tile.svg` for any background, `logo-dark.svg` for dark
  ones.

### Security

- **Errors of `--keys-from` no longer repeat the input.** A wrong path could show a line
  of a credentials file, also in the result of an MCP call. The error names the line or
  entry and the rule.

- **Release checksums cover the MCPB bundles.** `checksums.txt`, the file that
  cosign signs, now lists the `.mcpb` files too.

- **`mark3labs/mcp-go` is v1.10.0** (GO-2026-6911: SSRF and credential leak
  through unvalidated redirects and the SSE endpoint origin). zotio did not
  call the affected client code.

## [0.35.0] — 2026-12-11

### Added

- **`items enrich --batch` sends up to 50 field fills per request.** DOI,
  abstract and citation fills (and the `--provenance extra` line) go in one
  Zotero write per 50 items instead of one per item: 115 citation fills took
  15 s. Each item keeps its own version guard and reports its own conflict.
  As with the other `--batch` writes, the run continues past a failure, and
  `--max-failures` and `--continue-on-error=false` are refused. The preview,
  the journal and undo are the same as without `--batch`. PDF attachments,
  tags and `--strip-provenance` still write one item at a time.

- **`library health` reports items filed in trashed or unknown collections.**
  The new `item_in_deleted_collection` check (info, in `--for all`) lists items
  whose memberships no collection list shows: collections in the Zotero trash,
  or keys the mirror does not know. Writes that name such a collection fail
  with HTTP 409. The finding suggests a preview-first
  `zotio items move <item> --from <collection>`, or restoring the collection
  in Zotero.

- **`attachments strip-write-markers` removes the `#zotio-write-…` markers
  that older versions left in attachment URLs.** It scans the library that
  receives the change, the trash included, and removes only the marker. It
  previews by default, applies with `--yes`, and `journal undo` restores the
  old URLs.

- **`export snapshot` archives collections and saved searches, and names its
  source.** The manifest is now version 3: it records the source library by
  its numeric identity, the plane the data came from (Web API, Zotero desktop,
  or the local mirror) and the library version or sync time, and it embeds the
  collections and saved searches with their own count and digest. An archive
  now describes a library, not only its items. Version-2 manifests still
  verify.

- **`export snapshot` works offline.** `--data-source local` reads the synced
  mirror, and the default falls back to it, with a note, when Zotero is not
  reachable. A mirror that has not completed a sync is refused (exit 9). The
  BibTeX and CSL-JSON formats still need Zotero to render them.

- **`export snapshot verify` checks collections and saved searches.** It
  reports their drift next to the items, and it refuses a manifest that names
  another library (exit 2).

- **`import snapshot` restores or copies a library from a snapshot.**
  `zotio import snapshot <archive.jsonl>` is the inverse of `export snapshot`.
  It reconciles a library with an archive by key over the Web API. An object
  that is absent is created under its archived key: collections with parents
  first, then items, child items and saved searches, at most 50 objects per
  request. An object that differs is updated field by field, only with
  `--allow-destructive`. An object that exists only in the target is never
  touched. A copy into another library (another account, or a group) keeps
  merge links (`dc:replaces`) and rewrites related-item links. Attachments
  arrive as metadata without file bytes (`--attachments skip` leaves them
  out), and a group target skips linked files. The command previews first;
  `--yes` applies and `--max-changes` bounds the run.

- **`items enrich` caches provider answers.** The cache is under the data
  directory and is keyed by the query sent: 30 days for an answer that carries
  the field asked for, 7 days for one without it. A plain preview fills the
  cache, so the apply run asks nothing new; an explicit `--dry-run` reads it
  but writes nothing. `--refresh` asks again and the global `--no-cache` skips
  the cache.

- **`items enrich --providers`** limits a run to the named providers, so a run
  without API keys can still get a definite answer from every provider it
  consults.

- **API keys for OpenAlex and Semantic Scholar.** Set `OPENALEX_API_KEY` to
  draw on your own OpenAlex budget; when the shared keyless budget is spent,
  the warning says when it resets. Set `SEMANTIC_SCHOLAR_API_KEY` for full
  retries; without it Semantic Scholar is tried once per item and skipped
  after three refusals in a row.

- **`items enrich --strip-provenance`** removes the provenance lines that
  earlier versions appended to Extra, and nothing else. It asks no provider,
  previews first, applies with `--yes`, and `journal undo` puts the lines back.

### Changed — breaking

- **`items duplicates resolve` performs a full merge.** For each duplicate it
  fills the kept item's empty fields, adds the duplicate's collections, tags
  and relations, records the duplicate's URI under `dc:replaces` so that
  citations of the merged item keep resolving, moves the duplicate's notes and
  attachments to the kept item, and trashes the duplicate last. The preview
  lists every fill, move and link for each pair. A stored attachment stays
  with the duplicate only when the kept item holds the same file (equal MD5)
  and neither the mirror nor the Web API shows a note or an annotation under
  it. A merge needs a Zotero library ID and an API key that can read notes.

- **`items enrich` no longer writes a provenance line into Extra.** Zotero
  exports such a line as the `note` field of BibTeX, BibLaTeX and CSL JSON, so
  it reached reference lists. The run journal now records, for each item, the
  fields written, the provider and the date (`zotio journal show <run>`). Pass
  `--provenance extra` to keep the old line.

- **`sync --since-version` needs a completed sync first.** On a resource that
  never finished a plain sync, it now exits 9 before any request or mirror
  change. It used to store only the recent objects and mark the mirror as
  complete, and every offline command then trusted that mirror.

- **`library health` on a Web-only setup no longer exits 9 for the
  broken-attachment check.** That check reads local files, so without Zotero
  desktop it is reported `not_applicable` and the gate is decided by the
  findings (exit 0 or 11).

- **`items create` sends keyed objects with `version: 0`.** A key that
  already exists is now a per-object conflict (exit 1), not an update.
  Journal entries record the library, and `journal undo` refuses another
  library (exit 2).

### Changed

- **`journal undo --batch` trashes or restores up to 50 items per request.**
  An undo of 120 created items took 91 s; with `--batch` it takes about 11 s.
  Each item still reports its own status and conflict, and a created item that
  has children the run did not create stays live. As with
  `items tags add --batch`, the undo continues past a failure, and
  `--max-failures` and `--continue-on-error=false` are refused.

- **`import <resource>` sends up to 50 records per request and reads what
  `export` writes.** 77 collections take a few requests instead of 77; each
  level of nesting adds one. An exported record (`{key, version, ..., data}`)
  is sent as its `data`. A keyed record with no version or version 0 is
  created under its key; a keyed record with a non-zero version updates the
  object at that version, as before. If that key is not in the library, the
  error names `zotio import snapshot`, which copies a library or restores an
  archive into another library.

- **Large Web libraries read about three times faster.** `sync`, `export
  snapshot`, list reads of every page and the `import snapshot` preview read
  later pages ahead once the first page is accepted. On a 5,000-item library,
  `sync --full` took 35 s instead of 97 s and an `import snapshot` preview 34 s
  instead of 123 s. If the library changes during the read, zotio drops those
  pages and continues one page at a time. The desktop API and tag listings
  stay sequential.

- **At most four requests at a time.** One zotio session keeps no more than
  four requests open at once, as Zotero asks.

### Fixed

- **`items create` creates more than 50 items in one run.** It sent every
  object in a single request, and Zotero refuses more than 50: a run with 1271
  items previewed as fine and then created none. Web API creates now go in
  requests of at most 50, in input order, and each item reports its own
  outcome with its position in the input.

- **`items create` keeps a `key` you supply, and never updates an existing
  item.** An object that carried a `key` passed the preview and was then
  rejected by Zotero, because a keyed write needs a version. Such an object is
  now created under that key (`version: 0`), on the Web API route, because the
  desktop connector cannot keep a caller's key. A key that already exists is a
  conflict that names it and leaves the item unchanged, also when the same
  input is run twice. Input that could only be an update is refused before any
  request (exit 2): a non-zero or non-numeric `version`, a `version` without a
  `key`, an API envelope whose `key` disagrees with its `data`, a non-object
  entry, or an empty array. An exported envelope is unwrapped to its `data`.

- **`items create` exits 13 only when part of the run applied.** A run in
  which Zotero rejected every item exited 13; it now exits 1, or the code of
  the request failure. A request that Zotero refused with a rate limit and that
  was then cancelled reports its items as failed, not as never sent.

- **`--agent` and `--compact` keep a text answer.** Compaction removed the
  `content` field from every single-object response, so `items cite`,
  `items note-template`, `annotations export --format markdown` and
  `collections export` printed only `{"format": ...}` with exit 0, also through
  MCP `command_run`. A `{"format", "content"}` result now passes through
  `--compact` unchanged; item records keep the old compaction.

- **Tag commands work against the Zotero Web API.** The Web API reports a
  total of 0 for every tag listing, so `sync` failed on tags, `tags list`
  exited 5, and the mirror tag commands had no data. zotio now reads the tag
  listing to its confirmed end at one library version, and `sync` stores it as
  one snapshot: a renamed or removed tag leaves the mirror on the next sync.
  An empty listing replaces a non-empty mirror only when the items confirm it.
  `sync --latest-only` keeps the previous tags and says so when the listing
  does not fit one page.

- **`collections tags` returns a collection's tags on the Web API.** It used a
  route that answers an empty list there: a collection with 217 tags printed
  none, with exit 0.

- **`sync` names every resource that failed.** When items and tags both
  failed, the error named only one of them.

- **A collection snapshot holds the same items on every plane.** The Web API,
  Zotero desktop and the mirror each returned a different set for
  `collection:KEY`; all three now return the members and their direct children.

- **`export snapshot` reads one library version.** Collections and saved
  searches are read at the version of the item walk, a change during the run
  stops it (exit 9), and a checkpoint from another scope, format, plane or
  library is not resumed into a mixed archive.

- **`export snapshot` refuses a tag scope that Zotero reads as a search
  expression.** A tag that starts with `-` or contains `||` selected other
  items; it is now a usage error (exit 2).

- **`journal undo` checks the exact Zotero library.** A journal entry named
  its library by label (`personal`), so a run recorded for one account could
  be undone against another account that holds items with the same keys, for
  example a restored copy. Each entry now records the numeric library of the
  write requests that were sent. Undo refuses a different library (exit 2) and
  a library it cannot confirm (exit 9). An entry written by an older version
  keeps the label check and prints a warning. zotio also refuses an HTTP
  redirect that would move a request to another library.

- **`journal undo` keeps a created item that has children the run did not
  create.** Undoing a create trashed the item together with every note or
  attachment that was added or moved under it later. Undo now reads the
  children first and reports a conflict that names them; the item stays.

- **A merge no longer sends a duplicate's notes, attachments and highlights
  to the trash.** `items duplicates resolve` united collections and tags on
  one item and trashed the others, which hid their child items with them and
  dropped the fields only they had filled. Children now move first, each write
  is guarded by the library version, and the trash is the last step: it is
  refused when a child appears that was not moved, or when the mirror and the
  Web API disagree about a duplicate's children.

- **`items enrich` keeps the answers it got when providers refuse it.** A run
  that met rate limits exited 5 and printed no plan. Each provider is now
  paced for the whole run and slows down after every 429 or 503 (CrossRef at
  half its advertised rate, with at most its advertised number of requests in
  flight); a provider that would make the run wait too long is skipped and
  named once. An item that one provider answered while another could not be
  consulted is reported as `incomplete`, apart from `not_found` and
  `lookup_failed`. The run exits 13 when some items are incomplete or failed
  and others were answered (with `--yes` the resolved items are still
  applied), and 7 when rate limits blocked every lookup; a failed apply keeps
  its own exit code. Errors no longer quote request URLs, so the `--email`
  address stays out of the output.

- **`items enrich --missing-doi` no longer gives a preprint the DOI of its
  published version.** A title match must also agree on the first creator's
  family name, the year (within one) and the work type; a preprint takes a DOI
  only when the candidate is shown to be a preprint. A refused candidate is
  reported as `guarded` with its DOI and is not applied, even when another
  provider returns the same DOI. `--match title` restores the title-only rule.

- **`collections gaps` and the enrich DOI-registration check work again.**
  OpenCitations moved its API to another host, and zotio refuses a redirect to
  another host, so every request failed.

- **Incremental `sync` against api.zotero.org removes objects deleted
  elsewhere.** Items, saved searches and collections that another client
  deleted permanently stayed in the mirror until `sync --full`, and offline
  commands kept returning them. Sync now reads the Web API deletion feed and
  confirms each key before it removes the object with its full text, so an
  object restored under its old key stays. If the feed cannot be read, the run
  exits 13 and the next sync reads the same window. A local write that Zotero
  had not confirmed for a deleted object is reported as `deleted_upstream`.
  Objects deleted before this version first synced a mirror leave it on one
  `zotio sync --full`.

- **Local search and item lists no longer return items in the trash.** Local
  search, MCP search, `--scope query:`, item lists and children lists returned
  trashed items, the notes and attachments of a trashed parent, and items just
  trashed through zotio. Local results now match live.

- **Pending writes for deleted or trashed items clear.** A confirmed create
  kept its pending write until the 7-day limit when the item was in the trash,
  and a confirmation could drop a later update that Zotero had not shown yet.
  `sync --full` drops pending writes for items that are no longer in the
  library.

- **Health baselines, workflow checkpoints and import manifests record the
  library they belong to.** `library health`, `workflow run` and
  `import apply` refuse another library's file (exit 2) only when both
  libraries are known and different, so `--fail-on-new` can no longer pass on
  a baseline of another library. When the library is unknown, they proceed
  with a warning on stderr. Each group keeps its own workflow checkpoint,
  follow-up commands repeat `--group` as typed, and `workflow run` refuses a
  `--group` that is not a positive group ID.

- **`import apply` checks a manifest's Web API writes against the library its
  write client writes to, before the first write.** Duplicate decisions are
  checked against the library the command reads. Saves through the Zotero
  desktop connector are not checked.

- **`import resolve` no longer keeps a manifest's library binding when a
  refresh reads another library or cannot tell which one it reads.** Another
  known library is refused. An unknown library leaves the manifest unbound,
  with a warning.

- **`library health` stops with exit 9 if the local mirror changes library
  during a run.** Run `zotio sync` and retry.

- **`library health` gates work on Web-only setups.** When zotio talks to
  api.zotero.org and not to Zotero desktop (every CI runner), the
  broken-attachment check of `--for quick` and `--for systematic-review` is
  reported as `not_applicable` with a reason, not skipped. `--fail-on` and
  `--fail-on-new` then pass or fail on the findings (exit 0 or 11); before,
  they always exited 9. With Zotero desktop configured, a check that cannot
  run still exits 9, and `--verify-files` on the Web API still exits 9.

- **Vault notes are bound to their library as well as their item key.** When
  a personal library and a group shared a vault and a collection, a group
  sync overwrote the personal notes of items with the same key. Sync, push,
  pull, audit and resolve now use only the active library's notes. The active
  library is the one whose data the command reads (`--group`, a Web base URL,
  or the local mirror), not the API key's owner. Group IDs match with or
  without leading zeros. Older notes are matched by their `zotero://select`
  link. A note that names no library is used only when the whole vault,
  subfolders included, holds one library; otherwise it is reported (sync shows
  `skipped`, audit shows `unscoped_library`). Add `zotero_library` to the note
  to bind it.

- **Vault conflict records are named for their library and show resolve
  commands for that library.** Group records include `--group`. Resolving a
  conflict in one library no longer deletes another library's record. When an
  older record's library is unclear, resolve keeps it and prints the command
  that removes it.

- **Vault audit no longer reports another library's notes as orphaned.** It
  counts them as `foreign` within `managed` and also reads Logseq notes.

- **Links to an item in another library keep that library.** `items related`
  (CLI and MCP) shows such a relation with its library (`target_library`,
  `cross_library`, LIBRARY column) and no longer matches it to an item with the
  same key in this library. Vault notes keep it as the exact Zotero URI;
  duplicate merges and snapshot imports keep it unchanged. `bibcheck` treats a
  zero-padded `--group` as the same group.

- **A create in one Zotero group no longer blocks the same create in another
  library.** Creating the same item in the personal library and then in a
  group failed with HTTP 412 ("Write token already used"). zotio's
  duplicate-protection tokens now differ for each group, and a group ID
  written with leading zeros counts as the same group. Group write tokens
  change with this version: do not retry a group create that an older version
  left unfinished before you check in Zotero whether it exists.

- **Stored PDF imports no longer add a `#zotio-write-…` marker to the
  attachment URL.** A run finds its own attachment through the exact source
  URL, the file's content hash, and the items that existed before its save, so
  an earlier identical import is never taken for the new one, and two
  identical entries in one manifest each keep their own item. If zotio cannot
  read the library's recent items before the save, it refuses that entry and
  writes nothing. The JSON and journal field `attachment_marker` is now
  `attachment_url`.

- **`items fulltext` no longer says an existing item does not exist.** When
  the item and its PDF exist but Zotero has not indexed the PDF's text, the
  error says so and explains how to get the text indexed (open the PDF in
  Zotero, or Reindex Item; a scanned PDF needs OCR first). A missing key still
  reports that the item does not exist. The exit code is still 3.

- **`doctor` no longer calls a broken Web base "reachable".** It probes
  `/items?limit=1` instead of `/` and reports a 404 as an error.

- **The writer-lock refusal is one clear sentence.** It names the lock file
  and tells you to retry after the other zotio process exits.

- **The `journal undo` preview names foreign children.** When it finds
  children the run did not create, it lists them; it says "cannot verify" only
  when it could not read them.

- **`searches run` against the Web API reports `unsupported_on_web_api`, not
  `api_unreachable`.** The API is reachable; Zotero evaluates saved searches
  only on the desktop local API, which the result now names as the
  alternative.

- **`import collections` and `import items` no longer fail when a child comes
  before its parent.** Parents are sent first, wherever they appear in the
  file. A record in a parent cycle, or the child of a rejected parent, fails
  with a reason, and the other records continue. A keyed create also failed
  with HTTP 428 because no version was sent; keyed creates now send
  `version: 0`.

- **Duplicate merges show in the local mirror at once.** After each merge,
  `items duplicates resolve` reads the merged item, the trashed duplicate and
  the moved children back from the Web API and updates the local mirror. A
  new preview no longer lists the merged pairs, and local reads show the
  duplicates in the trash and their children under the kept items. If that
  read fails, or the mirror holds another library, the mirror stays as it was
  and the run prints a warning to run `zotio sync`.

- **A rate limit pauses the whole session.** When Zotero answers 429 or sends
  `Backoff`, every zotio request waits until that time ends, including the
  next hop of a redirect, even when the request that got the 429 is not
  retried or is cancelled. A retry waits only until the `Retry-After` time,
  not that delay again after a slow response.

- **`--rate-limit` holds when many requests are waiting.** A request takes
  its rate-limit turn just before it is sent, so requests that waited for a
  free slot no longer go out together.

## [0.34.0] — 2026-12-06

### Changed

- **`import apply --via connector --attach-mode stored` files unfiled items
  into the library root.** Without `--to`, a manifest default, or
  `--connector-target`, Zotero desktop filed every created item into whatever
  collection it had selected. The preview now names each create's destination
  for the route that saves it: the collection, `(library root)`, the connector
  target, or `(collection selected in Zotero desktop)` for `--fetch-pdf`.

- **Reads from Zotero desktop and reads with `--data-source live` skip the
  response cache.** A write goes to the Web API and reaches desktop only after
  its next sync; a read in that window cached the old item for five minutes,
  even after desktop had caught up. The write-route notice now says that reads
  lag until desktop syncs.

### Fixed

- **`import scan` and `import resolve` pick the PDF's own DOI.** They took the
  first DOI in the file, which was often a cited work's link, a landing-page
  URL with `/full` left on, or a DOI with a PDF operator such as `)Tj` attached.
  They now prefer the Info or XMP DOI, then a labelled DOI in the text, and use
  reference links last. Text split across a `TJ` array is joined, and Springer
  `BF########.pdf` filenames map to their `10.1007` DOI.

- **Re-resolving a manifest checks its create entries for duplicates.** An
  entry whose edited DOI the library already holds becomes a duplicate or
  attach entry, matched without regard to case. Metadata that no longer
  matches the entry's DOI is resolved again; the entry stays unresolved until
  that succeeds, and the item's collections and tags are kept. A pasted
  resolver URL is written back as the DOI.

- **DOI source URLs keep reserved characters.** A DOI containing `#`, `?` or
  `%` is percent-encoded in its `https://doi.org/` attachment source URL
  instead of being cut at the fragment.

- **Provider reads retry HTTP 429.** CrossRef and DataCite reads wait out
  `Retry-After` (capped at 60 seconds) and retry up to three times.

## [0.33.0] — 2026-12-03

### Changed — breaking

- **`tail` exits with an error on endpoints without a library version.** The
  default Zotero desktop items endpoint sends no `Last-Modified-Version`, so
  `tail` re-sent its whole baseline on every poll and never delivered a change.
  It now stops on the first such page, keeps its cursor, and names the fix: set
  `base_url` or `ZOTERO_BASE_URL` to a Web API library URL and supply an API key.

- **Zotio refuses to write any output or config file whose name ends in
  `.lock`.** That suffix is the writer-lock namespace; writing there could
  replace another writer's live lock. `auth set-token` and `auth logout` refuse
  such a config path before touching credentials and say what to rename.

- **Workflow steps inherit the outer `--group`.** Before, a step without its own
  `--group` wrote to the personal library. `workflow run --resume` now requires
  the same outer group as the original run, and refuses an unfinished
  checkpoint written by an older zotio (reconcile its writes, then delete it).
  A completed older checkpoint is acknowledged without rerunning steps.

### Fixed

- **`vault push` writes only notes that passed planning and the change cap.**
  A note whose planning read failed could be PATCHed on apply, even with
  `--max-changes=0`.

- **Write previews no longer fail on a missing version.** `items update`,
  `items delete` and `collections delete` show a plan with an unresolved
  version under `--dry-run` or without `--yes`; apply still reads the live
  version and guards the write. `items trash empty` lists the trash uncached
  from the write plane and never falls back to the mirror. Ambiguous creates
  (including `import apply`) and deletes keep `outcome: "unknown"` in the
  result and journal when a retry or reconciliation read cannot settle them.

- **Sync no longer loses live items.** A full sync reaps rows only after it
  proves one complete snapshot or a verified key listing. Switching read planes
  invalidates both item checkpoints before either feed runs. Permanent deletes
  remove the attachment's PDF text from the mirror, and a stale live read no
  longer overwrites a confirmed local edit. Pending-write bookkeeping honors
  cancellation.

- **Workflows keep their effects.** Resume does not replay a step that already
  created items (including `import pdf`), and a resumed tail/watch run writes
  its completion record. `desktop wait --watch-stdin` stops its stdin reader
  before it returns.

- **MCP binds one library at startup.** A `ZOTERO_PROFILE` group no longer
  leaks into concurrent native reads, `demo` no longer switches the process to
  the sandbox, request cancellation reaches command discovery, and the item
  health resource reports a missing item. `library health --badge` is red when
  an absolute gate fails.

- **Output and lock safety.** Snapshot and bundle commands lock every file they
  publish, `--deliver` refuses their member paths, and symlinks are resolved
  before `..`. After an API-key rotation, Web requests ignore a cached account
  ID from the old key. Cancelling a rate-limited request no longer frees an
  issued slot.

- **MCP mirror refuses a non-boolean value for a boolean flag.** A string such
  as `"true --deliver …"` became extra argv tokens, so an agent could inject
  `--deliver`, `--config`, `--group` or `--profile`. Each value now goes out as
  one `--flag=value` token after a type check, an explicit empty string reaches
  the command, and integer flags advertise an `integer` schema.

- **A JSON `null` page is an error, not the end of a list.** Children, trash,
  tag, collection, export-verify, reap and vault-push walkers stopped early on a
  `null` body, which could truncate output, under-delete, or create duplicates.
  `--limit 0` on live list reads now pages through every row instead of the
  API's first 25. `items file`/`items fulltext` find a PDF past the first
  children page, and `tags rename`/`tags delete` escape a leading `-`.

- **`collections move` and `collections update` use PATCH.** The PUT body held
  only changed fields, so a move dropped the name and a rename reset the parent.
  `collections tags --query` now filters on the live plane too.

- **`import file` maps container, volume, issue and pages per item type.**
  Chapters, conference papers and books no longer get `publicationTitle`; RIS
  lines outside a TY…ER record are ignored. Malformed 2xx import responses are
  reported as committed-but-unknown instead of applied or failed.

- **Client and store hardening.** A refused first dial is a definite write
  failure; the response cache is invalidated before a mutation is sent;
  `CloneForRead` refuses writes; `--quiet` silences retry notices;
  `ZOTERO_BASE_URL` is no longer saved into `config.toml`; read-only store paths
  containing `#` or `%` open the right file; the read-only SQL gate refuses
  writing `WITH` and `PRAGMA` statements. `mark3labs/mcp-go` is v1.2.1
  (GHSA-xf6j-693p-wqxx).

- **`--quiet` silences notes** from `agent-context`, `capabilities`,
  `annotations export`, `auth set-token`, `export --output`, provenance lines
  and the local-mirror fallback. Exit 15 is labeled `stuck` in JSON errors.

- **A completed workflow is no longer rerun after a crash.** `workflow run`,
  `tail --workflow`, and `watch --workflow-on-change` deleted the checkpoint
  before their own acknowledgement was durable, so a kill in that window made
  the next invocation start the workflow from step one. A successful run now
  records completion in its checkpoint first. A retried `workflow run` reports
  `workflow run already completed` and runs nothing, and tail and watch clear
  their owed marker instead of replaying the run.

- **Durable writes report a failed directory sync.** `AtomicWriteDurableFile`
  ignored a real directory-sync error and returned success. `--deliver file:`
  now syncs the data and the directory before it reports the delivery, and
  `items enrich` syncs the directory after it publishes a PDF.

- **`--deliver file:` and vault writes no longer replace a symlink.** The
  rename replaced the link itself with a regular file. Both now refuse a
  symlinked target, as `export --output` does.

- **Webhook deliveries carry an `Idempotency-Key`.** The key is a hash of the
  payload, so a retried delivery of the same output names the same delivery and
  a receiver that honors the header processes it once.

- **`items enrich` refuses PDFs hosted in 100.64.0.0/10.** The PDF download guard
  allowed carrier-grade NAT and Tailscale addresses that the `--deliver` and
  import guards already blocked.

- **A failed repair of a torn tail delivery file or journal no longer leaks a
  sidecar.** A failed quarantine left a `.torn-*` copy behind on every retry.
  The copy now stays only once the file is truncated.

- **A journaled undo records what it changed.** An undo that skipped a change
  because the item no longer held it journaled the full plan, so undoing that
  undo re-applied the skipped change over a manual edit. The journal now records
  the changes that landed.

- **Snapshot exports refuse a change in the reported result count.** Without a
  library version, a deletion between pages could make the export skip a record
  without repeating any key. A changed count now stops fresh and resumed exports
  before they replace the previous snapshot.

- **`groups inspect` rejects a signed or zero-padded group ID.** `+12345` and
  `012345` were accepted but matched no group. They now exit 2 with a usage
  error. A group listing that advertised a total on its first page but omitted
  it on a later page could also end short without an error; the advertised
  total now holds for the whole listing.

- **Long tables suggest `--limit` only where the command accepts it.**
  `items children`, `items annotations`, `items tags list`, and the
  `collections` lists ended a long table with a hint to add `--limit`, which
  they reject. They now suggest `--json --select <fields>` instead.

- **Imports tell throttling, a lost lookup, and cancellation apart.** A PubMed
  rate-limit answer exits 7 (rate limited) instead of 5. A URL import that falls
  back to the page's embedded metadata after a failed CrossRef lookup reports
  `embedded metadata (CrossRef lookup failed)`. Cancelling `import discover`
  during a source lookup returns the cancellation instead of a provider outage,
  and a connector import cancelled before its request is sent no longer leaves
  a replay guard behind.

- **Sync keeps a deleted collection until its members are repaired.** When the
  probe of a member shared by two collections failed, or an item's deletion
  marker could not be read, sync removed the collection anyway and could leave
  it in the member's collection list. The collection row now stays and the next
  sync retries the repair.

- **A write run stops when the journal cannot record a write that landed.**
  Each landed write is journaled as it lands, so a run killed mid-flight stays
  undoable, but a failed record was ignored and the run kept writing. When that
  record fails and writes remain, the run now stops before the next write and
  exits 9, even when an earlier write in the same run failed with its own
  error; the envelope lists the writes that landed. A permanent delete still
  gets its deletion marker first. When the unrecorded write was the run's last,
  nothing is stopped: the failure is a warning, and the run's final journal
  entry records the write.

- **A write run cancelled before any write was confirmed no longer exits 13.**
  Ctrl-C or SIGTERM before any write was confirmed exited 13 ("partial") with
  "mutation incomplete". It now exits 1. If no write had been sent, the error
  says that no write landed. If a write was in flight, its outcome is unknown:
  the error still says "mutation incomplete", and the envelope marks that write
  `committed` with outcome `unknown`, so check it before you retry. A cancelled
  run that did land a write still exits 13.

- **`watch --workflow-on-change` no longer runs its workflow after a cycle that
  changed nothing.** Sync runs its resource workers in parallel, and they share
  item rows, so one worker's change count could include another worker's
  write. Each counted page write and the reads around it now hold the local
  database's write lock together.

## [0.32.0] — 2026-11-05

### Changed — breaking

- **`zotio-mcp --allow-unauthenticated` refuses an address other hosts can
  reach.** With `--transport http`, unauthenticated serving on `0.0.0.0`, `:PORT`
  or any non-loopback address now exits 2 before it listens; before, it only
  printed a warning and served read and write tools to the network. Loopback
  binds are unchanged. To serve other hosts, keep the bearer token
  (`ZOTIO_MCP_TOKEN` or `--mcp-auth-token-file`); a reverse proxy can send it.

- **`tail --workflow` advances its cursor when the workflow fails.** A script
  that restarted `tail` to get a failed window delivered again no longer gets
  it: the events are delivered once, and only the workflow is retried, from a
  `<db>.tail-trigger-*.json` record next to the local database. The
  held-retry stderr line has new text. See the first Fixed entry below.

### Fixed

- **`tail --workflow` no longer re-sends delivered events when its workflow
  fails.** A failing trigger used to hold the cursor, so every poll sent the
  whole, growing window to stdout, the webhook and the file sink again. Events
  are now delivered once and the cursor advances. The events the workflow has
  not run for are recorded next to the local database, one record for each
  API source and workflow spec, and each later poll retries only the
  workflow, with any newer events. The latest event for a record wins, so a
  tag deleted and then recreated is owed as an upsert, and a first-poll
  listing never absorbs real changes. The stderr line says what was delivered
  and what is still owed. This replaces the 0.29.0 behaviour of keeping the
  cursor behind a failed triggered workflow.

- **A `tail` `file:` sink no longer joins an event to a broken last line.** A
  killed append, or a rollback that failed, could leave the file without a
  final newline, and the redelivered batch then glued its first event to the
  fragment. Before each append, tail now moves such a line to a
  `<file>.torn-*` sidecar, so every event starts on its own line.

## [0.31.0] — 2026-10-29

### Added

- **`import apply --reimport` permits another stored connector create after an
  interrupted run.** Reconcile existing items and attachment markers first.

- **`tail --workflow` accepts `--allow-destructive`.** Passing
  `--allow-destructive` without `--workflow` exits 2.

- **`tags delete` and `tags prune` finish the tag hygiene loop.** `zotio tags
  delete <name>... [--automatic-only] [--batch]` removes a tag from every item
  that carries it, walking all `/items?tag=` pages and writing one
  version-guarded `tag_remove` per carrier exactly like `items tags remove`
  (preview by default, `--yes`, `--max-changes`, `--batch`, journaled, undone
  with `journal undo`, mirror updated). A tag no item carries reports a clear
  no-carriers reason instead of an empty plan. `zotio tags prune --automatic
  [--min-items N]` (default 2) lists automatic tags carried by fewer than N
  items from the local mirror alone, with no network request; with `--yes` it
  removes them through the same path. Neither command calls Zotero's
  `DELETE /tags`, which bypasses versions, the journal, and the mirror.

- **`items trash empty [--older-than DUR] [--keys-from F]` empties the trash
  by policy.** It pages the whole live trash, keeps entries whose
  `dateModified` is older than the age (`30d`, `720h`; an entry with no
  readable date is never selected), and plans one permanent `item_delete` per
  entry with the version read from the listing. It is destructive: both the
  preview and the apply need `--allow-destructive`, the apply needs `--yes`,
  and each delete leaves the ADR-0007 deletion marker. `--keys-from` limits it
  to listed keys; a key not in the trash is a usage error.

- **`library health --for all` reports DOI-field problems.** Two `info`
  findings, so a `--fail-on high` gate does not change. `doi_invalid` names
  each item whose DOI field holds text that is not a DOI (an item type, a
  date); `missing_doi` skips such an item because the field is not empty, so
  no check reported it before. `doi_title_mismatch` names each DOI carried by
  items whose titles differ, with every item's key, type, and title. `items
  duplicates --by doi|all` lists the same DOIs under a new
  `doi_title_mismatches` key beside `groups`.

### Changed — breaking

- **Duplicate detection no longer groups items on DOI-field text that is not a
  DOI.** Items whose DOI field held the same non-DOI text, such as an item type
  (`Article`) written there by an import, or a date (`10/10/2020`), formed a
  "duplicate DOI" group. `items duplicates resolve` then planned to trash all
  but one of those unrelated works, `library health` reported them as an
  autofixable `duplicate_candidates` finding, and `library prisma` counted them
  as removed duplicates. A DOI group now forms only when the shared value has
  the form `10.<registrant>/<suffix>`, the same check `import doi` applies to
  its argument. Breaking for scripted consumers of affected libraries: `items
  duplicates` returns fewer groups, `library health` reports fewer
  `duplicate_candidates` findings (a gate on them can now pass), and `library
  prisma` reports fewer duplicate records removed. Reported by @prismatic7
  (#61).

- **A shared DOI merges only when the items agree on title.** `items
  duplicates resolve --doi` used to merge every item carrying one DOI, so a
  chapter that inherited its book's DOI planned to trash the book. A DOI now
  forms a duplicate group only when every item carrying it has the same title,
  ignoring case, spacing, a trailing stop, and dash or quote form. Otherwise
  the DOI forms no group and is reported as `doi_title_mismatch` instead. The
  same rule applies to `items duplicates`, `duplicate_candidates`, and
  `library prisma`, which count fewer duplicates for such DOIs. Policy
  proposed by @prismatic7 (#61).

- **DOI groups compare the DOI, not the stored text.** `10.1162/LMJ.…`,
  `https://doi.org/10.1162/lmj.…`, and `doi.org/10.1162/lmj.…` now form one
  group, and the group's `value` is the bare lowercase DOI. Before, each
  spelling was its own group, so the copies were never reported. A DOI
  stored as `doi.org/…` without a scheme, under `www.doi.org`, or as a
  resolver URL rewritten by a library proxy
  (`http://dx.doi.org.ezproxy.example.edu/10.…`) is now read as a DOI
  everywhere zotio normalizes one, including `import doi`.

- **`sync` exits 13 when `items` or `items-trash` fails.** These resources
  are critical even without `--strict`; a successful pass for another resource
  no longer makes the run succeed. Human output says `Sync incomplete` when
  a resource fails instead of claiming `Sync complete`.

- **Partial provider results no longer pass as complete.** `import discover`
  exits 13 when source lookups fail, while still writing the partial manifest
  unless `--dry-run` applies. Its report names failed sources and marks the
  counts as incomplete. `creators audit --orcid` also exits 13 for failed
  CrossRef lookups and stops on cancellation instead of reporting success.
  `library health --fail-on-new` exits 9 when it skips a check relevant to
  the gate, and keeps retractions it confirmed before another lookup failed.

- **A Web API apply without a key exits 9 with authentication guidance.**
  The precondition names `ZOTERO_API_KEY` and `auth set-token --stdin`,
  replacing generic write-route failures and their inconsistent exit codes.
  Keyless previews can still use local reads, and no-op applies need no key.
  Connector routes and separate read prerequisites keep their existing rules.

- **Readers reject a missing explicit `--config` file with exit 10.**
  This now includes `auth status`, `doctor`, `desktop status`, `vault audit`,
  and journal/profile listings, which previously ignored the missing file.
  Help, version, and shell completion remain configuration-independent.
  `init`, `auth set-token`, and `auth logout` retain their configuration-writer
  exception.

- **Invalid mutation limits and conflicting output paths exit 2.**
  `--max-changes` below `-1` and negative `--max-failures` are usage errors.
  `--max-changes -1` still selects the default cap; `0` refuses all writes.
  `--max-failures 0` still means unlimited. `--output` and `--deliver file:`
  cannot name the same canonical file; this now reports a usage error rather
  than a misleading writer-lock refusal.

- **Usage errors take precedence over missing runtime prerequisites.**
  Invalid flag values and missing required arguments now exit 2 before
  checking the mirror or desktop. An empty or whitespace-only `search` query
  is a usage error instead of a SQLite error. `items enrich --missing-pdf`
  and `--repair-pdf` require `--email` or `UNPAYWALL_EMAIL` up front instead
  of succeeding with every candidate skipped.

- **Local reads refuse requests the mirror cannot answer.** Item listings
  with `--since-version` or `--format` exit 9 under local reads or fallback
  instead of returning an unfiltered mirror dump. Unsynced tags and trash
  now exit 9 rather than 5. `library prisma` requires a completed items pass,
  and `search --fulltext` requires a completed full-text pass (exit 9);
  partially stored text from an interrupted first pass is not a ready index.
  The MCP search tool enforces the same full-text prerequisite.

- **Freshness reflects completed passes, not page progress.**
  `last_synced_at` advances only when a resource pass finishes. A failed or
  interrupted incremental pass keeps the previous completion time.
  `library health --require-fresh` treats a timestamp more than five minutes
  in the future as stale (exit 12), and `doctor` reports the clock problem
  instead of calling the mirror fresh.

- **Destructive workflow steps require approval on the invocation.**
  A step's `--allow-destructive` no longer grants consent by itself.
  `workflow run --yes` also needs `--allow-destructive` when a step declares
  it; otherwise the runner exits 9 before running any step. MCP
  `workflow_submit` needs top-level `allow-destructive: true` alongside
  `yes`. Triggered workflows require the same consent on `watch` or `tail`.
  Previews identify destructive steps and show their plans.

- **`journal undo` refuses a second undo of the same run.** The journal
  records which run an undo reverses before its first write. A later attempt
  exits 9, including after an interrupted undo; inspect that undo run before
  recovery. This prevents a repeated undo from overwriting later changes.

- **Import and vault JSON reports have corrected contracts.**
  `import <resource>` applies now use the standard mutation envelope,
  including `journal.run_id`, instead of the separate
  `{mode,succeeded,failed,skipped,failures}` object. Vault sync/push/pull
  reports retain their own shape but add `preview`: it is true whenever the
  command previews. `dry_run` is true only for an explicit `--dry-run`,
  not merely because `--yes` is absent.

- **The demo uses valid Zotero keys.** Item and collection keys now follow
  the same eight-character alphabet as real libraries, so key-taking commands
  accept them. Scripts that name old demo keys must use the new keys;
  recreate an existing demo with `demo --reset`.

- **`--quiet` suppresses output on more commands.** This includes `search`,
  `items top`, `auth status`, `auth logout` previews and applies, `version`,
  and `profile list`, including JSON output when piped. Exit status still
  reports failure. Scripts that need the result must omit `--quiet`.

### Changed

- **`items delete` and `items restore` take many keys.** Both accept
  `<itemKey>...` or `--keys-from <file|->` (lines or JSON). Each key is its own
  version-guarded op inside one plan and one journal run, so `--max-changes`
  caps the run and `journal undo` of a bulk trash restores every item. Positional
  keys and `--keys-from` cannot be mixed and an empty list is a usage error,
  replacing the old exactly-one-key rule. `--permanent` is unchanged. Version
  reads stay one GET per key; `--batch` is not offered.

- **`journal undo` reverses `items delete` (trash) and `items restore`.**
  A trash run is undone by a version-guarded restore, and a restore run by a
  trash. An item already restored or gone is a no-op with a reason. Permanent
  deletes and merges are still refused. Older journal entries become undoable.

- **`watch` and `tail --follow` release the writer lock between cycles.**
  A running watcher no longer blocks unrelated syncs and applies while idle.
  Each cycle or poll still holds the installation lock while it writes.
  `tail --follow` reports a failed poll, delivery, or workflow and retries
  on a later poll without advancing the cursor; one-shot `tail` still fails.

- **Mutation previews show what an overwrite or deletion affects.**
  `items update --tags/--collections` shows the previous lists and their
  replacements, and records both in the journal. These whole-list replacements
  remain non-undoable. Permanent item deletion previews include the title and
  child count. Collection deletion previews
  include the name, item count, and subcollection count.

### Fixed

- **The online command reference shows every command again.** A help-text
  placeholder such as `<output>` was copied into the page raw, and the site
  read it as an HTML tag that never closed. Everything after `zotio export`
  (20 of 34 command groups, including `vault`) lost its headings and links.
  Placeholders in descriptions and flag text are now escaped.

- **Full fulltext sync resets its checkpoint after a library restore.**
  Successful `sync --full --fulltext` accepts lower or zero source versions;
  failed or cancelled passes retain the previous checkpoint.
  Internal `fulltext-versions` resume metadata no longer appears in public
  store status, analytics, doctor, or MCP resource counts.

- **Uncertain batch writes retain retry guidance in human output.** Failed
  rows warn that the request was already sent and must be checked before retrying.
  Structured results retain `committed: true` and `outcome: unknown`.

- **Stored `import apply` runs retain replay guards until completion.** Cleanup
  requires successful output, an uncancelled context, and a journal `run_id`.

- **`creators rename` reports an unmatched `--from` as a no-op.** The reason
  code is `creator_not_found`, and the report includes a warning.

- **Resumed and full syncs keep the mirror consistent with a moving library.**
  Incremental resume no longer reuses an offset against a listing that may
  have shrunk. A full sync checks listing stability before sweeping missing
  rows, so an edit during the walk cannot make it reap a live item and its
  pending-write marker. A completed full pass can reset a checkpoint when
  the desktop's library version moves backward. Live read caching also
  honors permanent-deletion markers instead of resurrecting deleted items.

- **Full-text sync saves progress in bounded chunks.** `sync --fulltext`
  persists fetched documents in chunks of up to 50 instead of buffering the
  entire corpus. It keeps successful fetches across cancellation or failures.
  An incremental retry skips documents already stored at the listed version
  from the same source; `--full` still fetches every document. The pass
  checkpoint advances only after completion, including a successful empty
  pass.

- **Creates and imports preserve evidence across lost responses and retries.**
  Single-item Web creates use stable write tokens. Unknown Web and connector
  outcomes retain their evidence in the journal instead of looking like
  clean failures that are safe to repeat. Connector file imports keep their
  replay guard until journal publication and output finish, and stored
  connector imports save intent before creating parents. PDF imports and
  failed stored uploads retain uncertain or committed outcomes and recovery
  guidance. A completing attachment retry also reaps abandoned temporary
  parents from earlier attempts.

- **Batch cancellation keeps the outcomes of writes already sent.**
  Tag batches, collection creates, and file imports record confirmed and
  uncertain outcomes for dispatched records instead of relabeling them
  `not_attempted`. Unknown PATCH and batch outcomes remain in the journal,
  and undo reports uncertainty instead of silently omitting those writes.
  Web file imports record real Zotero keys, enabling mirror updates and undo.
  Connector creates invalidate the response cache so subsequent live reads
  can see the new items.

- **Vault round-trips preserve concurrent edits and recover their own writes.**
  `vault pull` checks the file again after network reads and refuses to
  overwrite a changed notes region. `vault push` finds an existing managed
  child after a lost binding instead of creating another one. Saved write
  intent lets a later push recognize its own completed PATCH after a lost
  baseline, without treating it as an unrelated remote conflict.

- **Workflow checkpoints and tail delivery survive interrupted writes.**
  Workflow checkpoints sync the containing directory after publishing the
  file where the platform supports it. File delivery in `tail` syncs appended
  data before advancing the cursor and rolls back a partial append before
  retry. `watch --workflow-on-change` reports a failed pre-cycle marker write
  instead of silently skipping the sync.

- **Authentication reports name the actual credential source.**
  `auth status` and `doctor` identify `credentials.toml` when it supplies
  the key rather than pointing at `config.toml`. Changing or clearing a key
  clears the cached user ID, so later writes cannot target the previous
  account. Malformed legacy configuration now raises an error instead of
  falling back to defaults that a later save could make permanent.

- **Provider failures no longer turn into empty or fabricated metadata.**
  Citation discovery and `collections gaps` retain a COCI error when the
  fallback provider returns no DOI references. `import url` rejects HTTP
  failures even with a non-HTML response and preserves DNS timeout errors
  instead of creating a bare fallback webpage. PDF enrichment also preserves
  URL-validation failures.

- **MCP workflow submission preserves temporary paths.** Paths with spaces
  or Windows backslashes no longer pass through shell-style argument
  splitting. Web bibliography and styled citation reads honor command
  cancellation and deadlines. The MCP HTTP bearer check rejects an empty
  configured token.

- **Command diagnostics keep useful details without corrupting output.**
  `attachments add --mode` sends its deprecation notice to stderr, honors
  `--quiet`, and leaves JSON results and error envelopes intact. Key errors
  explain the valid alphabet and length; file import errors name an unknown
  extension. Error redaction preserves `itemKey` query values while still
  hiding credentials. `creators rename` explains an unmatched source name,
  and repeated preprint fixes do not append the same Extra provenance line.

- **Guides and generated references describe the current command contracts.**
  Capability tables include route-specific prerequisites, including the
  Web API key required by connector attachment uploads. The guides correct
  preview exceptions, report shapes, credential storage, bibliography and
  item-template authentication, stored-upload gates, and delivery during
  dry runs. They also document MCP HTTP authentication and resource
  templates, citation discovery and monitoring, `vault audit`, and current
  deletion-marker and batch-write decisions.

## [0.30.0] — 2026-10-22

### Added

- **`vault sync` projects Zotero tags, venue, and related items into notes.**
  Obsidian frontmatter gains `zotero_tags` (manual and automatic tags,
  de-duplicated, sorted, YAML-quoted so `2020` or `true` stay strings),
  `venue` (`publicationTitle`, else `bookTitle`, else `proceedingsTitle`;
  omitted, and removed from an existing note, when the item has none), and
  `related` (`dc:relation` neighbours in both directions, de-duplicated and
  sorted: a `[[note name]]` wikilink when the neighbour has a note in the same
  run, a `zotero://select/...` link otherwise). Logseq notes get
  `zotero-tags::`, `venue::`, and `related::`. The user-facing `tags` key is
  never touched. The first sync after upgrading updates existing notes once.
- **`import url` resolves a DOI found in page metadata through CrossRef.**
  When the URL itself has no DOI, `citation_doi`, a DOI-shaped
  `dc.identifier`, `prism.doi`, or the DOI that the page's own JSON-LD
  article states (`identifier`, doi.org `@id`/`sameAs`) fetches the full
  CrossRef record exactly as a URL DOI does; `citation_doi` wins over a
  different JSON-LD DOI, and DOIs of cited or related works nested in the
  JSON-LD are never used. Page metadata stays the fallback when CrossRef
  misses. Volume, issue, pages, or abstract that the record leaves empty
  fill from the page's citation tags, or from its JSON-LD article when that
  article states the same DOI, never overwriting a provider value.
  JSON-LD `ScholarlyArticle`/`Article`/`Book`/`Chapter` blocks now feed
  title, authors, publication date, container, and page ranges, and
  `citation_firstpage`/`lastpage` plus `prism.startingPage`/`endingPage`
  fill `pages`.
- **`import doi` and `import url` carry the CrossRef volume, issue, and
  pages.** They land only on fields the Zotero schema defines for the item
  type: journal, magazine, and newspaper articles and conference papers take
  all three, book sections take volume and pages, books take volume, reports
  take pages, and preprints, theses, and documents take none.
- **`import url` refuses bot-challenge pages instead of importing their
  placeholder title.** Cloudflare ("Just a moment", "Attention Required",
  Turnstile/challenge-platform paired with challenge wording), Fastly client
  challenge, AWS WAF (state blob, vendor text, 202, header action), Anubis,
  PerimeterX/DataDome, and proof-of-work interstitials return an error naming
  the vendor, also when the wall answers 403 or 503. Vendor scripts on normal
  pages (comment widgets, injected detection scripts, an article that only
  names the vendor) do not trigger it.

- **`journal undo` reverses an `import apply` run.** Each item the run created
  is moved to Zotero's reversible trash with a version-guarded PATCH, never
  deleted permanently; a resolver PDF from `--fetch-pdf` goes with its parent.
  Web creates now journal their real Zotero key, so undo can find them. A
  create whose key was never confirmed is still refused, with its evidence.

### Changed — breaking

#### Keys and not-found

- **Unknown keys exit 3 instead of returning library-wide data.** The local API
  answers `/collections/<bad>/items` and similar paths with the whole library.
  `collections items|export|subcollections|tags` now check the collection first
  (`GET /collections/<key>`, or the mirror under `--data-source local`).
  `collections stats|gaps|bundle` exit 3 when the key is not in the mirror.
  `searches materialize` checks its target collection, and a 404 on the saved
  search is not found (exit 3), not "Zotero not running" (exit 9).
  `items related|similar|summarize` and the MCP graph resources exit 3 for an
  unknown item (they printed `{"error":"not found"}` or prose with exit 0) and
  exit 9 on an unsynced store. `items fulltext|file|children|annotations`
  verify the parent item (exit 3), and `fulltext`/`file` use only attachments
  whose `parentItem` is the requested key.

- **Key-valued flags are validated and exit 2 when malformed.** Applies to
  `items enrich --collection`, `searches materialize --to`/`<searchKey>`,
  `items move --to/--from`, `items missing-pdf --keys`, `--parent-collection`,
  and the `--scope` keys of `items bibliography` and `export snapshot`. An
  `attachments add` parent key error now reads `invalid Zotero item key "…"`
  (still exit 2).

- **`--data-source auto` falls back to the mirror when the local API is
  unreachable or answers `No endpoint found`.** It prints one stderr note. When
  live access fails, a key absent from a synced mirror exits 3 (was 5); an
  unavailable or unsynced mirror exits 9.
  `--data-source live` is a usage error (exit 2) on the mirror-only commands
  `items stale|unfiled|venues|authors|missing-pdf|retract-check|find|audit|duplicates|citekey-conflicts`
  and `collections stats|gaps|bundle`. `groups list` and `groups inspect`
  reject `--data-source local` (exit 2; group discovery is Web API only).

- **Mirror readers exit 9 with the `synced_store` precondition envelope on an
  unsynced library** (they printed prose and exited 0). Covers `items
  retract-check|stale|venues|authors|unfiled|find|audit|duplicates|citekey-conflicts|missing-pdf|enrich|bibcheck`,
  `collections stats|gaps|bundle`, `library wrapped`, and `import apply --to`
  with an intersection scope. `import apply --to` naming a collection absent
  from the store exits 3 (was 2).

#### `--dry-run` and previews

- **Mutation previews run the same reads and gates as apply.** `items tags
  add|remove`, `reading-list add|start|done`, `items update|delete|restore|move`
  read each target through the write plane, so a preview reports real no-ops,
  plans the real `expected_version` (never `0`), and exits 3 for a missing key.
  A preview no longer prints the `→ writing via Zotero Web API` notice or saves
  config. `items update` reads the version even when the body carries
  `version`. For `items delete`, the planning read decides `--ignore-missing`,
  already-trashed and already-purged outcomes (`no_op`).

- **Previews evaluate `--max-changes`, `--allow-destructive`, and invalid local
  input.** A preview that apply would refuse prints `ok:false` with
  `error:{code,message}` and exits with apply's code. A preview of a destructive
  operation without `--allow-destructive` is `ok:false` with
  `destructive_opt_in_required` and a non-zero exit; the plan still prints.
  Covers `collections delete`, `creators rename`, `creators audit fix`,
  `vault resolve --keep-vault|--keep-remote`, and the vault commands below.
  `import url` with an unparsable URL and `import pdf` with a missing file
  report `invalid` in the preview and exit 2.

- **`--dry-run` does less or errors in several places.** `sync`, `watch`, and
  `init` reject `--dry-run` (exit 2). `feedback --dry-run` records and POSTs
  nothing. `items bibcheck --dry-run` runs the check (it exited 0 without
  checking). `collections export --output`, `annotations export --output`,
  `library wrapped --card`, and `creators audit --orcid` write no file, lock,
  or `creator_orcids` row under `--dry-run`. `workflow run` previews pass
  `--dry-run` to steps that write local files or declare their own
  `--dry-run`. `--dry-run` reads no longer write the local mirror, and
  `items trash --dry-run` no longer stores its live result in it.

- **`auth logout` and `profile delete` preview by default** (exit 0) and apply
  only with `--yes`. `profile delete` no longer exits 1 with "confirmation
  required". `auth set-token` and `profile save` still apply directly.

- **`--deliver` is output routing and `--dry-run` does not suppress it.**
  Like a shell redirect, it still delivers the command's own preview output.

#### Errors and exit codes

- **Typed errors under `--json`/`--agent` (or piped stdout) print one flat
  error object on stdout:** `{kind, code, message, hint?}`. Precondition
  envelopes gain `code` and `message`. `profile not found` is one object with
  `kind:"profile_not_found"`, `profile`, `available_profiles`, `code`, `message`.
  Mutation failures keep their mutation envelope (`ok:false` plus `error`). A
  `which` miss prints `{"matches":[]}` and exits 2.

- **Exit 13 means part of a write applied and part failed for a non-conflict
  reason, or part of a read was unreadable.** A conflict exits 1 everywhere (ADR-0008), in preview and apply. A
  run where nothing applied exits 1 (or its specific typed code), including
  conflict-only runs and a rejected `collections create` batch (was 13). A journal write
  failure after a fully successful apply is a stderr warning with exit 0 (was
  13). Mutation warnings print to stderr under `--json` too.

- **More usage errors exit 2 instead of 1, 4 or 5.** A non-auth HTTP 400 exits
  2 (was 5). `items get --format bogus` exits 2. `collections export --format
  bogus`, `items add-to-collection` without `--collection-name`, `items note-template --format bogus`,
  `items open --target bogus`, and `auth set-token` without `--stdin` (was 4)
  exit 2. `which` exits 2 on a miss in every output mode; under
  `--json`/`--agent` it prints `{"matches":[]}` (it exited 0). Negative
  `--limit` exits 2 on live and local list reads, `items list|top`,
  `searches list`, `search`, `collections list|top|items|tags`, `export`,
  `export snapshot`, `items enrich`, `items preprint-check fix`,
  `items recent|trash|stale`, `reading-list`, `journal list`, and
  `vault sync`.

- **`--select` naming no field in the output exits 2; `--quiet` prints nothing.**
  `date_added` and `dateAdded` are interchangeable. `--quiet` is honored on
  every command that uses the shared output path, including `items find` and
  the collection read commands.

- **Specific failure changes.** `doctor --fail-on` is validated first (exit 2);
  a tripped gate exits 11 (error) or 12 (stale), and doctor JSON gains a
  top-level `status`. `library health --verify-files` and `--fail-on-new` with a
  missing `--baseline` exit 9. `items cite` with Zotero not running exits 9
  with a "start Zotero" hint. `items retract-check` exits 13 (report still
  printed) when a CrossRef lookup failed. `items enrich` with a failed
  provider lookup or unreadable local row is `ok:false` with
  `enrich_lookup_failed` and exits 5 (13 when part of the plan applied); only
  benign skips remain in `journal.skipped`. `auth status` with no API key and a
  local API base URL exits 0 (`api_key: not set (optional for the local API)`,
  was 4). `import doi|arxiv|isbn|pmid` with a malformed identifier exits 2
  before any request; an identifier the upstream does not know exits 3 (was 1).
  `vault resolve` exits 2 on opposite or missing direction flags and 3 when no
  note matches; `vault sync` exits 2 on a bad `--format`, `--collection` key,
  or missing vault directory (all were 1). `items move` with neither `--to` nor
  `--from`, bad `--tags`/`--collections`/stdin JSON for `items update`, bad
  `--items`/stdin JSON for `items create`, bad `--strategy` for `items
  duplicates resolve`, missing `--tag` for `items tags add|remove`, bad
  `--keys-from`, and `--max-failures`/`--continue-on-error=false` with
  `--batch` exit 2 (were 1). `items duplicates --by bogus` and `items find`
  with no selector or a bad `--arxiv`/`--openalex` exit 2. Invalid `library
  health --prefer|--years|--added-by`, bad enum values for `import`
  (`--attach-mode`, `--on-duplicate`, file `--format`), and a missing input
  to `import file|apply|resolve|scan` exit 2. `collections create|update|move`
  check flags before the preview branch: `create` without `--name`, `update`
  with nothing to change, `move` without `--to`, an empty `--name`, `--stdin`
  with `--name`/`--parent-collection`, a nameless stdin collection, and a
  malformed key exit 2 with or without `--dry-run`. `schema item-type-fields`,
  `item-type-creator-types`, and `new-item-template` check `--item-type` first
  (exit 2). `items list --sort/--direction/--format` and `items top --sort`
  reject values outside Zotero's documented set (exit 2).

#### Mutation envelope and output shapes

- **`collections create|update|delete|move` and `items add-to-collection` print
  the standard mutation envelope** (`ok`, `mode`, `plan`, `result`) in preview
  and apply. The legacy `{action, status, success, dry_run, ...}` preview and
  `{action:"post"|"put", status, data}` apply objects are gone. A created
  collection's key is in `result.items[].key`. Gate failures and failed writes
  render the envelope instead of a bare error. `items add-to-collection` is one
  mutation (`operation: items.add-to-collection`, one journal entry) with an
  optional collection create plus the membership change, and its preview
  reports an already-member item as `no_op`. `import doi` and JSONL `import`
  gate failures print the envelope with `ok:false`; `items create` prints
  `error.code max_changes_exceeded`.

- **Some outputs moved into the `{meta, results}` envelope or renamed keys.**
  `items authors`, `tags inventory`, `searches run`, `annotations export
  --format json` (was a bare array), and `reading-list` (rows moved from
  `items` to `results`; `queue_tag`, `count`, `oldest` are top-level siblings).
  `collections gaps` returns `results` (was `rows`). `import targets` returns
  `results` (was `targets`). `schema drift --json` key `schema_version` is now
  `zotero_schema_version`. `groups inspect` `num_items` is an integer.
  `vault sync --json` reports `counts{}` instead of bare
  `created`/`updated`/`unchanged`. `vault resolve --json` returns
  `{dry_run, out, counts, results[]}` with one result row (was a single object
  with `direction`/`vault_changed`/`zotero_changed`). `import discover` and
  `import monitor` report `output` (was `out`).
  `--group all` on `items audit`, `tags audit`, and `items duplicates` puts
  each library's whole report under `results[i]` and concatenates `findings`.

- **Text-returning commands wrap their text under `--json`/`--agent`.**
  `items cite` (including `--style csljson`) and `items note-template` return
  `{"format","content"}`; `collections export` bibtex/ris and `annotations
  export --format markdown` do the same. Raw text is unchanged otherwise.
  `annotations export` defaults to JSON under `--json`/`--agent` and on piped
  stdout, and to markdown on a terminal.

- **Piped output equals `--json` and tabular flags are refused on reports.**
  `items duplicates`, `items citekey-conflicts`, and `items audit` piped output
  matches `--json`. Reports (`library stats|prisma|health|wrapped`, `tags
  audit`, `creators audit`, `collections gaps|bundle`) print JSON when piped.
  These commands and `items audit` summary, `items retract-check`, `items
  bibcheck`, `vault audit|conflicts`, and `import scan|resolve|discover|monitor`
  exit 2 on `--plain`/`--csv`. Elsewhere `--csv` shares the `--plain` renderer:
  envelopes unwrap, nested values are JSON-encoded, empty results print nothing.

- **`export --format jsonl` writes one compact JSON object per line** on every
  path. It passed the pretty-printed API records through before.

- **Vault status words are snake_case.** Previews report `would_create`,
  `would_update`, `would_conflict`, `would_pull`, `would_resolve`;
  `vault sync --dry-run` reports these instead of `created`/`updated`; the
  failure word is `failed` (was `error`). `counts` keys use the same words. A
  preview that finds conflicts counts them as issues and exits 1, like apply.

#### Flag renames and limit semantics

- **Flags renamed.**

  | Command | Old | New |
  | --- | --- | --- |
  | `items list`, `sync` | `--since` | `--since-version` |
  | `items stale` | `--days` | `--older-than-days` |
  | `items recent\|unfiled\|venues\|missing-pdf`, `analytics` | `--type` (item type) | `--item-type` |
  | `items authors` | `--type` | `--creator-type` |
  | `items authors\|venues` | `--top` | `--limit` |
  | `items annotations` | `--type` | `--annotation-type` |
  | `items open` | `--type` | `--target` |
  | `items new` | `--collection` | `--to` |
  | `import doi\|arxiv\|isbn\|pmid\|url\|file\|apply` | `--collection` | `--to` |
  | `import discover` | `--collection` | `--to` |
  | `attachments add` | `--mode` (still accepted, deprecated) | `--attach-mode` |
  | `import discover\|monitor` | `--out` | `--output`/`-o` |
  | `collections bundle` | `--out` | `--output-dir` |
  | `collections export`, `tags rename` | `--limit` | `--page-size` |
  | `vault push\|pull\|sync\|resolve\|audit\|conflicts` | `--out` | `--vault` |

  `import pdf` takes `--to <key>` and a separate `--collection-name <name>`
  (created if absent); the two are mutually exclusive. `analytics --type` now
  means the mirrored resource kind only. `search --type` and the unused
  `import --batch-size` are removed. `collections export --output` gains `-o`.
  A negative `--older-than-days` or `sync --since-version` exits 2.
  `attachments add --mode` keeps working with a deprecation note on stderr,
  because released papio versions pass it; passing both names exits 2.

- **`--limit 0` and `--top 0` mean no limit; negatives exit 2.** Applies to
  `items similar`, `items authors|venues`, `analytics --limit`, `library stats
  --top` and `--years`, `collections stats|gaps --top`, `annotations search|timeline`,
  `import discover|monitor`, and `journal list`. `import resolve --limit`
  defaults to 0 (was 200); a truncating limit sets top-level `truncated: true`
  and prints a stderr note. `annotations export --limit` caps annotations, not
  parent items scanned (default 50). `journal list` gains `--limit` (default 50)
  and `--compact` strips `ops` from each run. `sync --since-version` is the
  Zotero library version cursor.

- **Scope flags.** `items authors|missing-pdf|retract-check` accept `--scope`
  (`--collection` lowers into it). `annotations export`, `timeline` and
  `search` accept `--scope`. `annotations export` also takes `--collection`
  and `--tag`, and `timeline` takes `--collection` and `--item`; they lower into
  `--scope` and intersect (`annotations export --collection` with `--tag` no
  longer exits 2). An unknown collection or item exits 3. `export snapshot` uses the
  shared grammar: `library`, `collection:KEY`, `tag:NAME`, and
  `collection:KEY AND tag:NAME`; `item:`, `query:`, `saved-search:` and repeated
  arms exit 2; `--page-size` outside 1-100 exits 2. `annotations export`,
  `timeline` and `search` agree that `--item`, `--collection`, `--tag` and
  `--scope` name top-level items and annotations come through their
  attachments (`timeline --item` compared against the attachment key before).

- **`annotations search` stays local-first under `--data-source auto`.** It
  reads the full-text index (stemming, AND/OR/NOT, ranking) and goes live only
  with no synced mirror. `annotations timeline` and `export` read live first and
  fall back to the mirror. `meta.source` and `meta.reason` (`local_first`,
  `no_local_store`, `user_requested`) say which path answered. `--refresh` means
  live only. `item_key`/`item_title` are set whenever the owning item is known;
  an empty local result prints a stderr note. Both read paths page through
  attachment children and annotations (Zotero returns 25 per request without a
  limit).

#### Data safety

- **`export snapshot` publishes staged files and keeps the previous snapshot on
  failure.** It stages `<output>.partial` and `<output>.manifest.json.partial`,
  then publishes data followed by manifest; translator formats stage the same
  way. After a crash between renames, `--resume` finishes publishing without
  refetching; without `--resume` the run exits 9. Staging symlinks or
  non-regular files are refused. A checkpoint from an older zotio cannot be
  resumed: rerun without `--resume`. The result reports `replaced`, and a
  symlink, directory, or device at the output or manifest path is refused.

- **File outputs write atomically and report `replaced`.** `annotations export
  --output` uses mode 0600, takes `-o`, reports `{output, format, items,
  annotations, replaced}`, and honors `--dry-run`. `collections export
  --output` reports `replaced` like `export -o` and, under `--dry-run`, prints
  `Dry run: would write N bytes ...; nothing was written` (`--json` result has
  `dry_run:true`). `collections bundle` refuses a missing collection before it
  creates `<output-dir>.lock`.

- **Destructive operations need `--allow-destructive`.** `creators rename`,
  `creators audit fix`, and `vault resolve --keep-vault|--keep-remote` need it
  to apply. They are registry-destructive: a change `journal undo` cannot
  reverse.

- **Other local-state changes.** `demo.db` lives in the resolved data directory
  (`ZOTERO_DATA_DIR`, `ZOTERO_HOME`, XDG apply). The `schema drift` default
  baseline lives in the zotio data directory, honoring `ZOTIO_DATA_HOME` and
  `XDG_DATA_HOME`.

#### Incomplete results, ambiguous writes, and new fields

- **`sync` and `init` treat an unfinished first items sync as incomplete.** A
  first sync that stopped at `--max-pages` (default 100 pages) or was killed
  stamped "last synced" on every page, so gated and badge `library health`
  runs, `--require-fresh`, and `init` treated the prefix as the whole library.
  `sync` now prints "Sync incomplete" and exits 13 when an incremental pass
  stops on the page cap or a repeated cursor (`--latest-only` keeps its one
  requested page), and the saved cursor resumes it. The `sync_summary` event
  gains an `incomplete` count. Gated, badge, and `--require-fresh` `library
  health` runs exit 9 until the first items pass finishes; an ungated run
  warns on stderr. `init` offers the first sync again and its first sync has
  no page cap.

- **`library health` refuses a scope that resolves to nothing.** A gated or
  badge run whose scope matches no mirrored item exits 9 with `zotio sync`
  guidance (the badge reads `empty scope`), and an unknown item key exits 3.

- **`search` exits 9 when nothing was searched.** With the API unreachable (or
  `--data-source local`) and no synced mirror, `search` names `zotio sync`
  with the live error attached, instead of printing an empty result set with
  exit 0. An empty answer from a mirror that never completed an items sync is
  refused the same way. Under `--group all` the unsynced library is reported
  failed and the run exits 13.

- **`groups inspect` rejects a group name or URL.** A non-numeric ID is a
  usage error (exit 2) with a hint to run `groups list`. `found:false` with
  exit 0 stays for a well-formed ID that the key cannot reach.

- **`items enrich --validate` reports unanswered checks as incomplete.** A
  provider lookup that got no answer was counted as "no discrepancy", so an
  outage printed a clean report with exit 0. The report now lists each such
  check in `incomplete` (`key`, `doi`, `provider`, `error`) and leaves the item
  out of `validated`. The command exits 13 while any check is incomplete;
  answered findings stay in the report.

- **`collections gaps` marks a partial scan incomplete.** The report carries
  `sources[]` with provider errors, `items_failed`, `sources_truncated` and
  `incomplete`, prints an INCOMPLETE section, and exits 13. `items_scanned`
  counts only items whose references were read.

- **A write that was sent but never answered exits 5 with a "check before
  re-running" hint.** `classifyAPIError` recognizes an ambiguous write before
  it treats the error as a network failure, so a "retry" hint no longer
  invites a blind repeat of a write that may have landed. A local-desktop
  transport error keeps its "start Zotero" precondition.

- **Saved-search scopes evaluated over the mirror say so.** When Zotero did
  not run the search, `library health` (`scope`), `library prisma`, `creators
  audit` (`summary`) and `import discover` report `local_evaluation` (which
  search, mirror age, why live was skipped). `creators rename` and `creators
  audit fix` add it as an envelope warning. The stderr notice now goes to the
  command's own stderr writer, so MCP results include it.

- **`auth set-token` JSON gains `credentials_path`.** It is omitted for an
  agentcookie-managed store, which keeps the key in `config_path`. `config_path`
  stays in both envelopes.

- **The journal holds op-level records.** Each landed write appends a record
  with the run's `run_id`, and the final entry reuses it, so a run leaves N+1
  records and `JournalEntry` gains a `partial` boolean. `journal list`, `show`
  and `undo` fold them. An older binary reads the op-level records as extra
  runs.

#### MCP and agent-context

- **`agent-context` `schema_version` is `4`.** The `zotio:supports-dry-run`,
  `zotio:destructive`, `zotio:requires-allow-destructive`, and
  `zotio:default-max-changes` annotations come from the capability registry for
  every write command (literals on 17 commands, absent on 28).
  `zotio:default-max-changes` stays `500`; new `zotio:default-max-changes-agent`
  is `50`. Command flags list only command-local flags; global flags appear once
  in `global_flags`.

- **MCP mirror hints follow the registry.** `annotations search` is a mirrored
  tool (framework commands match by full path). `destructiveHint` is `true` only
  for registry-destructive commands and local file writers; additive writes
  report `false`. Commands that read only the mirror report
  `openWorldHint:false`. Every `mcp:writes-files` command exposes `--dry-run`.
  The `command_run` description says read-only file writers expose dry-run and
  `yes` means "Apply writes (otherwise preview only)".

### Changed

- **`capabilities` and `agent-context` carry more metadata.** Every
  `mcp:writes-files` command reports `write_target: "local_file"` (its
  `operation` is unchanged). `agent-context` gains `annotation_semantics`,
  `exit_codes`, `global_flags` (with `applies_to`), per-command
  `typed_exit_codes`, a derived `mcp:effect` annotation
  (`read|write|local-file|local-state|other`), and per-flag `shorthand` and
  `required`.

- **Help text is corrected.** `--limit` says `(0 = no limit)`; `items list
  --query` says to quote multi-word queries; `groups inspect` documents that
  exit 0 with `found:false` means no access; `which --help`, `items create`,
  `items duplicates resolve` (now with `--allow-destructive`), `tail`, and
  `profile save` use real examples; collections help uses real key shapes.
  `tail` with no resource exits 2. Empty-state messages for `journal list`,
  `feedback list`, and `profile list` read `No <things> found.` Per-command
  `zotio:*` annotation literals are removed; the registry is the only source.

### Fixed

- **A second write to an item no longer rolls back the first in the mirror
  while the desktop catches up.** The pending-write marker used to hold only
  the newest write, so a `sync` before Zotero synced down replayed just that
  change onto the stale read-plane row and the earlier write vanished from
  offline reads and search, with `pending_writes` still reading 1. The marker
  now accumulates the item's unconfirmed writes; a later change supersedes
  earlier entries for the same field, or for the same tag or collection.
  A field the desktop later reports with a value you changed after the write
  is no longer replayed over it. A tag or collection you removed or added
  yourself after a write, before the desktop synced, can still be put back in
  the mirror until the desktop reports it. `journal undo` is the exception: it
  records exactly what the undo sent, so a field you corrected after the run is
  not replayed over your edit.

- **`export snapshot verify` no longer misreports a limited or orphaned
  snapshot as drift.** A snapshot taken with `--limit` that hit its cap now
  records `"truncated": true` in its manifest, and verify checks only the
  recorded keys (`added_detection: skipped`) instead of listing every other
  item in the scope as `added`, which made `--fail-on-drift` exit 11 on an
  unchanged library. Manifests written before this change do not carry the
  flag; take a new snapshot to get the behavior. Verify of a `collection:KEY`
  scope also checks that the collection still exists and exits 3 when it was
  deleted, because the local API answers a missing collection's items with the
  whole library.

- **Failed or partial runs no longer corrupt data or report success.**
  A failed `export snapshot` keeps the previous data file and manifest, and
  `export snapshot "collection:KEY AND tag:NAME"` no longer exports an unscoped
  set. `items preprint-check fix` keeps the applied run's `journal.run_id`.
  `items tags add|remove --batch` prints no second JSON object after an
  API failure.

- **Reads return the right data.** `annotations export` finds annotations that
  Zotero stores under attachments (it returned `[]` for collections and the
  whole library on the mirror). `tags list --query` sends the query to the
  server (`q`/`qmode`) and also filters client-side, honoring `--query-mode`
  (`contains` or `startsWith`), so the local API matches the Web API.
  `library health` reports `baseline: not found`. `--group all` of
  `items duplicates` keeps sibling keys such as `near_title_groups`.
  `items get`, `children`, `annotations`, `collections-of` apply
  `--select`/`--compact` through the shared handler, and `--compact` keeps the
  `keys` field. Unknown tag names and `collections/<key>/collections` with a bad
  key exit 3 without three 5xx retries.

- **Messages and ranking.** The terminal sanitizer keeps newlines in zotio's own
  hints; library and remote data stay strictly sanitized. 404 hints name the
  right noun and a real `list` command; 401/403 hints separate missing key,
  rejected key, and missing permission. `which` ranks alias hits once per
  command, and `items move` and `items add-to-collection` have distinct aliases.
  `items bibliography` prints its Web API key precondition envelope once, with
  `code`, `message` and `capability`. `items bibcheck --fail-on` accepts
  `critical`, `high`, `info`, `any`, and `none`.

- **`tail` no longer skips changed objects past the first page.** Each poll
  read one response and saved its Last-Modified-Version, so against the Web
  API every changed object past the first page was lost for good. A poll now
  pages with `limit`/`start`, ends on `Total-Results`, requires every page at
  one library version (it re-reads a window the library moved under, then
  fails with the cursor held), and delivers and saves the cursor only after
  the whole window arrived.

- **`sync --full` no longer deletes mirror rows on a partial listing.** A
  short page was read as the end of the listing and everything it omitted was
  swept. Each page is now checked against `Total-Results`: a malformed
  header, a total that changes between pages, a page past the total, or a
  pass that ends short of the total fails the resource before any sweep or
  checkpoint. The sweep is skipped with a warning when a page lacks the
  header. An incremental pass no longer checkpoints past a contradicted page.
  `groups` reads share the same header parser and refuse a malformed one.

- **A resumed incremental `sync` no longer checkpoints past edits to pages it
  had already read.** The resume cursor now carries the library version of the
  pass's first response, and the resumed pass checkpoints that version. A
  resume cursor written by an earlier release has no version and is
  discarded; that pass restarts from the committed checkpoint.

- **`sync` no longer caches a `null` per-item-type schema response as
  current.** The dependent schema rows (`schema-item-type-fields`,
  `schema-item-type-creator-types`) must be arrays of objects before they are
  stored or the schema version is stamped. The next ordinary sync refetches a
  row that an earlier release poisoned, and `schema drift --deep` refuses a
  cached or live `null` instead of reading it as an empty schema.

- **`sync --fulltext` rejects a `null` fulltext index.** `null` was read as
  "nothing changed" and the checkpoint advanced past documents that were
  never fetched. It now fails with the checkpoint unchanged.

- **An incremental `sync` keeps an erased collection's mirror row until its
  members are repaired.** Erasing a collection does not bump member versions,
  so the row is the only record that their `data.collections` needs repair.
  It was reaped first, so a crash or a failed member refetch left members
  naming a deleted collection until `--full`. The row is now reaped only
  after every member refresh succeeds; otherwise it is kept with a warning
  and the next `zotio sync` retries. `sync --resources collections` without
  `items` keeps the row and warns.

- **`export snapshot` no longer replaces a good backup when a page is JSON
  `null`, and refuses a library that changes while it is read.** A `null`
  page was read as the end of the library, so an empty or truncated snapshot
  and manifest replaced the previous ones with exit 0. A page must now be an
  array; `[]` still ends an empty library. Pages are fetched by offset, so an
  edit between pages (or between an interrupted run and `--resume`) repeated
  one record and dropped another. Every page now reports its
  `Last-Modified-Version`, the checkpoint records it, and a change exits 9
  before anything is published ("rerun without --resume"). The manifest
  builder also rejects a repeated key.

- **New export and card files respect your umask.** An atomically published
  new file (for example the `library wrapped` card) was created 0644 even
  under `umask 077`. It now gets the mode a direct write would. Existing
  files keep their own mode.

- **A stale re-send no longer deletes a newer live item from the mirror.**
  When the version guard discarded an offered payload, the item lifecycle
  check still compared that payload's version against the opposite canonical
  state. A stale `items/K` at v5 beside a stored `items/K` at v10 and
  `items-trash/K` at v7 deleted the newer live row and its full-text
  document. The persisted row is now read back and arbitrated instead.

- **A permanent delete now removes the item's children and annotations from
  the mirror.** The server's erase destroys child notes, attachments and the
  annotations of those attachments, but the reap removed only the deleted
  key. The children stayed in offline reads, search, annotation exports and
  counts until `sync --full`. The reap now walks every mirrored descendant
  (live and trashed) and removes and marks each one the same way.

- **Local search treats a `NOT` with no left operand as a word.** A leading
  `NOT`, or one after `(` or `OR`, was an FTS5 syntax error. It is now
  searched as the literal word.

- **A cache entry stamped in the future counts as expired.** After the wall
  clock stepped back, the HTTP response cache, the provider cache and the
  update-check cache served such entries until the clock caught up.

- **Transport retries respect `--timeout` and back off.** Retries ran back to
  back, so a server that accepted the connection and never answered held every
  read for 4x `--timeout`. A timed-out attempt is now final, a refused
  connection is not repeated (so the `--data-source auto` mirror fallback is
  not delayed), and other transport errors back off 1, 2 and 4 seconds like a
  5xx.

- **The client honors the Web API `Backoff` header and `Retry-After`.** A
  `Backoff` header on any response, including a 2xx, sets a deadline that every
  later request in the session waits out, including a request already queued
  on the rate limiter. A success under backoff no longer speeds the limiter
  up, and a retried 5xx waits the server's `Retry-After` instead of the fixed
  schedule. Both waits are capped at 60 seconds.

- **`--rate-limit` is a maximum, not a starting floor.** The adaptive limiter
  ramped 1.25x every 10 successes with no ceiling until a 429, so
  `--rate-limit 2` reached about 170 requests per second after 200 requests.
  The ramp now stops at the configured rate; a 429 still halves below it and
  recovery climbs back toward it.

- **A 5xx on a version-guarded `PATCH`, `PUT` or `DELETE` is an ambiguous
  write.** Such a write has no write token and is never retried, so a 5xx
  that followed a commit was reported as a failed write without a read-back.
  The guard helpers now reconcile against the write plane. A 501 stays a
  definite failure.

- **`doctor` no longer reports healthy on rejected credentials or an expired
  update answer.** It treated any HTTP answer at `/` as reachable. It now
  sends one cache-bypassing `GET /items?limit=1` and reports a 401/403 as an
  error, so `--fail-on error` trips on a revoked key or a desktop with "Allow
  other applications" off. When a failed update refresh falls back to an
  expired cached release, the row shows the last-known release and its check
  date instead of "current". `doctor --ensure-live --launch` also runs each
  readiness probe under its 15 second deadline, so a desktop that stalls can
  no longer hold the command or report a late "reachable".

- **`auth logout` finishes the job and says so truthfully.** It syncs the
  credentials directory after removing `credentials.toml`, so a reported
  logout survives power loss. It scrubs the pre-relocation legacy config even
  when an interrupted logout had already published the scrubbed primary
  config, and it deletes leftover `.credentials.toml.*.tmp` and
  `.config.toml.*.tmp` files that an interrupted save leaves with a full copy
  of the key. A legacy config that cannot be read, parsed or rewritten now
  fails the logout with its path instead of reporting success; the
  credentials file is still removed.

- **`auth set-token --stdin` stops waiting when cancelled.** It held the
  installation writer lock inside a read that ignored the command context, so
  a stalled token producer wedged every other writer after Ctrl-C or SIGTERM,
  and a token that arrived after cancellation was still saved. The read now
  returns when the context is done, and the context is checked again before
  the token is persisted.

- **`auth set-token` names the file that receives the key.** Help, the
  `--dry-run` preview and the success message name the credentials file, not
  the config file.

- **`library health` publishes its baseline and report last.** The
  `--write-baseline` file is written after the report and badge, and only when
  `--fail-on-new` did not trip. A check that was skipped keeps its prior
  finding identities and does not count them as resolved. `--limit` only
  caps the findings listed; the retraction and attachment live checks cover
  the whole cohort.

- **`searches run` returns every hit of a large saved search.** It read only
  the first 25-row page; it now walks every page and counts them all.

- **`searches materialize --prune` no longer plans from a cached page.**
  Saved-search and collection membership are read uncached, so an apply after
  a preview cannot remove an item that has since started matching.

- **`--group all` and `groups list` see every group.** The group listing is
  read to completion (`limit=100`, `start`, `Total-Results`), so accounts with
  more than 25 groups are no longer truncated, and a listing that disagrees
  with `Total-Results` is refused.

- **`import file` reads BibTeX the way BibTeX does.** A double quote inside
  braces is a literal, so a `.bib` file with an inch mark no longer fails or
  merges entries. `@comment`, `@string` and `@preamble` blocks, and `@word{`
  text inside field values, no longer become empty items or inflate the
  connector record count. A brace-protected corporate author such as
  `{{Food and Agriculture Organization}}` becomes one single-field creator,
  and `and` splits names only outside braces.

- **`import pmid` no longer reports an NCBI throttle as "not found".** An
  error in an HTTP 200 eSummary body now exits 5, and "cannot get document
  summary" exits 3. A record with no title is refused instead of creating a
  blank article.

- **`import url` refuses to create a bare webpage when a lookup failed.** A
  CrossRef failure other than 404/410, or a landing-page transport error, 5xx,
  429, 401, 403 or 408, now gives an API error (exit 5) that names the cause.
  The bare webpage item is kept for real absence only: CrossRef 404/410, an
  empty CrossRef answer, or a page with no metadata.

- **`import resolve` reports an unreadable PDF.** The manifest entry is
  `unreadable`/`skip` with the read error as its note, and the run exits
  non-zero. It no longer proposes Zotero recognition. Running `import
  resolve` again on the directory reclassifies a repaired file.

- **`import <resource>` rejects a JSONL `null` line.** The line counts as a
  parse failure instead of planning an empty create.

- **`import pdf` no longer reports a clean failure after Zotero saved the
  PDF.** A recognizer error, timeout or Ctrl-C returns a `recognition_unknown`
  committed conflict with the session and any resolved keys, and the run is
  journaled, so a retry does not import the PDF twice.

- **`import apply --attach-mode stored --via web` no longer duplicates
  parents after a lost response.** The parent is sent under the manifest
  entry's deterministic write token. A lost response or a replay is a
  committed conflict and never binds the attachment to a replacement parent.

- **`import file --via connector` refuses to replay an import whose outcome
  was never confirmed.** An intent record is written before dispatch. A
  dropped response or a 5xx reports every record as a committed conflict
  (journaled), and importing the same bytes again is refused until
  `--reimport` is passed.

- **`import discover` emits no manifest when canceled.** Cancellation during
  metadata lookup no longer creates a new target or replaces a reviewed
  manifest under `--overwrite`.

- **`import apply` linked-file attachments are idempotent.** Attach entries
  and linked-file creates reuse an existing child with the same path (reported
  as a no-op), send a deterministic write token, and reconcile ambiguous
  answers. The WebDAV refusal no longer recommends `--via connector` for
  attach entries; it names `zotio attachments add <existing-key> <file> --via
  connector`. Incompatible connector flags (`--max-failures`,
  `--continue-on-error=false`) are refused before the destination
  collection lookup, so the refusal sends no request.

- **`items create` reports every member of a sent batch after `--max-failures`
  or cancellation.** A batch goes out in one request (Web) or one save session
  (connector), but members after the stop were reported `not_attempted`. That
  dropped their real keys from the result and the journal and invited a
  duplicate retry. Dispatched members now report their own outcome.

- **A `--quiet` workflow create step no longer replays on `--resume`.** The
  runner decided from the step's stdout whether a failed `items create`,
  `import file` or `import apply` had applied items. `--quiet` empties stdout,
  so the step was checkpointed `failed` and the whole create ran again. The
  decision now comes from the mutation engine's result.

- **A killed bulk run keeps its journal and deletion markers.** Each landed
  write appends an op-level journal record, and each purged item gets its
  mirror reap and deletion marker as the delete lands. `journal list`, `show`
  and `undo` fold these records: a finished run shows its final entry, and a
  run killed midway shows a `partial` entry holding the writes that landed,
  which `journal undo` reverses. SIGHUP now cancels like SIGTERM.

- **`items update` clears fields with an empty value.** `--title ''`,
  `--abstract-note ''` and `--extra ''` are sent as empty strings instead of
  being dropped while the command reported success.

- **`journal undo` of a tag rename keeps a target tag the item already had.**
  `tags rename` and `tags audit fix` recorded no revert, so undo re-added the
  alias and removed the target even when the item carried the target before
  the run. The run now records whether the rename created the target, and undo
  removes it only then. A rename journaled before this change is refused
  rather than guessed.

- **`items enrich` guards subject-tag writes with the version they were
  derived from.** The write re-read the item and used the newer version as its
  precondition, so a tag or Extra edit made between the two reads was
  overwritten. A concurrent edit now conflicts.

- **Repeating `items enrich --missing-pdf` before a sync no longer adds a
  second open-access PDF link.** The attach (missing and repair) reads the
  item's live children from the Web API, reports `no_op` when the link
  exists, and sends a write token derived from the parent and the URL. A lost
  or 412 response is reconciled against the live children.

- **`items preprint-check fix` derives the fix from the write plane when it
  applies.** The plan came from the read plane, which lags the Web API, so
  apply deleted a citation-key line or note written on the Web since the last
  sync and replaced a published DOI added there. Apply now reads the item once
  from the write plane, re-evaluates the DOI rule, appends provenance to the
  live Extra, and guards the `PATCH` with the version of that read. A DOI
  conflict found at apply time is reported as skipped.

- **An empty arXiv feed is a failed `items preprint-check` lookup.** A 2xx
  feed with no entry read as "no external DOI", so a published preprint was
  dropped from the findings, and `watch` cached "still a preprint" for the
  whole recheck horizon. It is now an error: `watch` counts the failure,
  leaves the cache alone, retries next cycle and names it in the skip.

- **`items bibcheck` and `items bibliography --manuscript` skip TeX comments
  and literal environments.** A commented-out or `verbatim`, `lstlisting`,
  `minted` or `comment` `\cite{...}` counted as a real citation, so
  `--fail-on-unknown` tripped on dead keys and the bibliography pulled in
  comment-only items. Line numbers stay correct.

- **`items bibcheck` and `items bibliography` read Zotero citations stored as
  bookmarks in a `.docx`.** A manuscript saved with "Store citations as:
  Bookmarks" reported zero citations and passed every gate. A `ZOTERO_BREF_`
  bookmark with no stored code counts as an unreadable citation.

- **`items fulltext` keeps its content under `--agent`.** `--agent` turns on
  compaction, which stripped the `content` field, so an agent got a successful
  exit with only indexing counters and could not tell matching text from no
  match. The command now renders without the compact default; `--select` still
  applies.

- **`items list --quiet` prints nothing.** It printed the full result set,
  unlike `items get` and `items find`.

- **`attachments add --via connector` no longer says its temporary parent is
  safe to delete.** The marker now says not to delete it while it holds an
  attachment. A parent that carries the old text is still recognized. Resume
  and the reaper also find stranded parents beyond the newest 500 top-level
  items, so a delayed retry no longer uploads the bytes again.

- **`attachments add` keeps the committed child in the journal when a stored
  upload fails after it.** A lost registration response is reconciled against
  the server instead of being reported as "not registered", and a quota
  refusal no longer erases the created child from `journal`.

- **Large stored uploads are no longer cut off by `--timeout`.** An upload is
  abandoned only when no data moves for `--timeout`; the error names the flag.
  The terminal preview of `attachments add` now shows the file, size, md5,
  mode, route, and the temporary parent that the connector route creates and
  trashes.

- **`collections create` no longer duplicates collections after a lost
  response.** The `POST` carries a write token. An unanswered write or a
  token replay is reported as a committed conflict naming the collections and
  the token.

- **Re-creating a deleted note, attachment or collection works again.** Write
  tokens came from content alone, and Zotero answers any reuse of a token
  with 412 even when the object is gone, so `vault resolve --recreate`,
  `attachments add` and `items add-to-collection --create` were refused as
  "may have committed" after you deleted what zotio created. `--recreate`
  binds the token to the deleted note's key; the other two move to the next
  token when a replayed token has no live object to adopt.

- **`watch --workflow-on-change` no longer loses its trigger across a partial
  cycle, `--once`, or a restart.** The owed workflow is recorded beside the
  mirror before a cycle can commit rows and cleared only after the workflow
  succeeds. A watcher killed midway makes the next run owe the workflow.

- **MCP mirrored commands no longer read the JSON-RPC transport as stdin.**
  `command_run`, the mirror tools, and `workflow_submit` steps without
  `stdin_from` now get an empty input. Under `zotio-mcp`, `os.Stdin` is the
  protocol stream, so `items create` with `stdin: true` blocked forever on an
  uncancellable read, held the single command slot and consumed protocol
  bytes. It now fails at once with a JSON parse error.

- **The MCP `sql` tool rejects stacked statements hidden behind `[bracket]`
  and `` `backtick` `` identifiers.** A quote inside such an identifier opened
  a fake string literal, so `SELECT 1 AS [']; VACUUM INTO '/tmp/x'` passed the
  single-statement gate. The scanner now follows all four SQLite quoting
  forms.

- **`creators audit --orcid --dry-run` takes no writer lock.** It fetches
  ORCID evidence but persists none, so it no longer contends with other
  writers.

- **Smaller fixes.** `vault resolve` help, its conflict artifact, and the
  push and pull hints name `--allow-destructive` for `--keep-vault` and
  `--keep-remote`. `schema` list commands no longer recommend a `--limit` flag
  they do not have. `feedback` no longer ends a text cut at 4096 bytes with a
  broken multi-byte character, and its dry-run line counts characters.
  `workflow archive --help` names `sync --since-version`. The `journal undo`,
  `items create`, `workflow run` and `library prisma` help, and the `which`
  highlights, no longer overstate what those commands do.

- **A malformed sync preference is refused as itself, not as an unknown
  protocol.** When `sync.storage.enabled` (or `sync.storage.groups.enabled`)
  in `prefs.js` is present but not a boolean, the stored-upload refusal and
  `doctor`'s `file_storage:` line now name that preference and the profile(s)
  that contain it, instead of claiming the storage protocol is unrecognised.
  The upload is still refused. Each preference gates only its own library
  kind, so a malformed group boolean no longer refuses a personal-library
  upload, and now refuses a group-library one.

## [0.29.0] — 2026-10-12

### Changed — breaking

- **Applied `collections delete` renders the standard mutation envelope.**
  The applied path used to print the raw 204 body, so an interactive terminal
  showed one blank line. It now renders the plan and result summary with the
  collection key, as `items delete` does. With `--json` or a non-terminal
  stdout, the output is the mutation envelope and replaces the old
  `{action, resource, path, status, success}` object.

- **`items enrich` reports a provider outage as an error, not as "no match".**
  A transport failure, HTTP 5xx or 429, or a cancelled request from CrossRef,
  OpenAlex, Semantic Scholar or Unpaywall no longer records the item as having
  no DOI, abstract, PDF or subjects. The item stays in the journal skip list
  with the provider's reason, the other proposals still apply, and the command
  exits non-zero. A 404 or an empty answer is still a genuine miss, and a
  fallback provider that answers still wins.

- **`items create` without `--items` or `--stdin` is a usage error (exit 2)**
  in both preview and `--yes` modes, instead of planning a null payload.

- **`items preprint-check --limit 0` means no limit.** It used to fall back
  to the default cap of 100 per source.

- **Named health baselines, health reports, schema baselines, and wrapped SVG
  cards now refuse a busy output path with exit 9.** Health locks both named
  paths before reading a baseline. Schema captures and updates lock before
  probing Zotero. Schema baselines and wrapped cards replace files atomically,
  so a failed write leaves the prior file intact. Plain comparisons and
  reports without named outputs remain lock-free. `feedback` now locks its
  local ledger append even without `--yes`, then releases the lock before any
  optional upstream POST; `feedback list` remains lock-free.

- **`annotations search` uses the full-text index on the local store.** It
  matches words, not substrings: "trust" now finds "trusted" but no longer
  finds "untrustworthy". "Quoted phrases", AND, OR, NOT and parentheses
  work as in `search`. Results are ranked by relevance instead of storage
  order, and `--color` and `--limit` apply in SQLite, so a search no longer
  loads every annotation. Annotations in the trash, or under a trashed
  attachment or item, are excluded, as they are in live results. Each result
  adds `item_key` and `item_title`, which name the paper the annotation
  belongs to; `--agent` output keeps both. `--refresh` is unchanged.
- **`NOT` works in local full-text queries.** `a NOT b` and `a AND NOT b`
  compiled to an FTS5 syntax error, so `search`, `items list --query` and
  `annotations search` failed on them. A leading `NOT` is still unsupported.

- **The capability registry types every mutating command.** Commands that
  declare `mcp:read-only=false` can no longer report `operation: "other"`;
  a new test fails the build if one does. `init`, `auth set-token`,
  `auth logout`, `profile save` and `profile delete` now report `write` with
  the new `write_target: "local_state"`. `creators rename` and generic `import`
  report `write` to `web_api`. `creators rename` also requires `synced_store`,
  so a preview without a mirror now fails at preflight with the sync
  remediation. `workflow run` reports a destructive `write` with no single
  target, because its steps decide the target. `workflow archive` reports
  `sync`. `profile list/show/use` report `read`. Only `items open` stays
  `other`: it hands a link to the OS and touches no data plane.
  `command_search` reads the same registry. Commands newly typed `write`
  follow the existing write rules, for example the `--group all` fan-out
  refusal.
- **Missing local data now fails dependent commands.** `creators rename`,
  `vault sync`, and `collections bundle` return exit 9 with sync guidance
  instead of reporting success without output. A failed workflow step stays
  available for `--resume`.
- **`watch --once` fails when its triggered workflow fails.** The command
  returns the workflow error after a successful sync. `tail` also keeps its
  cursor behind a failed triggered workflow so the event window stays
  available for retry.
- **Create retries use Zotero write tokens.** `import file`, `import apply`,
  and `items create` report a conflict when a lost response, server error,
  or replayed token leaves the result uncertain. A workflow with confirmed
  partial creates blocks automatic `--resume`; reconcile its item keys
  before changing and resuming the step.
- **`items delete` and `items restore` print the mutation envelope when a
  write fails.** Under `--agent`/`--json` they used to return the error with
  no output. The exit code is unchanged. This matches `items update` and
  `items move`.
- **`import discover` lists each work once per manifest.** When two
  candidates resolve to the same DOI or title, the second one is now a `skip`
  entry with the note `duplicate of another candidate in this manifest`.
  It used to be a second `create`. `import monitor` already worked this way,
  and both commands now share one implementation.
- **An incremental `zotio sync` now removes rows that were deleted upstream.**
  After a clean incremental pass, sync asks the plane for the key lists of
  collections and trash. There is one `format=keys` request for each list.
  Sync then reaps the mirrored rows that are missing from a list. Before, only
  `sync --full` did this. An absent collection stays in the mirror when a
  usable live member still names it or a member probe fails or returns no
  usable collection data. An empty or unwitnessed collection with successful
  usable probes is reaped and returns on a later versioned restore sync.
  The member items of a removed collection
  are fetched again in `/items?itemKey=` batches of up to
  50 keys per request, so their `data.collections` matches the plane.
  Deletion markers are respected (ADR-0007). A listing is swept only with a
  present, numeric `Total-Results` header equal to the keys sent; a missing,
  malformed, or mismatched listing only warns and reaps nothing. The exit
  code does not change.
- **`saved-search:KEY` scopes execute when Zotero desktop is running.** The
  shared scope resolver used to answer every `saved-search:` scope with a
  `live_local_api` refusal, even with the desktop open. It now reads the
  membership from the desktop local API (`/searches/<key>/items`, paged,
  never from the response cache) and returns the top-level item keys in
  Zotero's order. `library health`, `library prisma`, `items audit`,
  `creators audit`, `creators audit fix`, `creators rename`, `import
  discover`, the MCP `zotero://health/{scope}` resource, and `items
  bibliography` (which refused the scope permanently) all accept it. When
  the search returns an item the local mirror does not have (including one
  mirrored only as trashed), every command that reads the mirror refuses
  with exit 12 and `run 'zotio sync' and retry` instead of silently checking
  fewer items; `items bibliography` reads live data and is not affected.
  With the desktop closed, a Web API base, or local API access switched off
  (Zotero answers HTTP 403), `library health` and `library prisma` now print
  the shared `precondition_unmet` envelope (exit 9) instead of a plain error
  line, and the 403 case names the Settings → Advanced option to enable;
  `creators audit` and `import discover` print the remediation in their
  error text.
- **`import apply --attach-mode stored --via connector` opens one connector
  save session per invocation.** One session per manifest entry left Zotero
  unresponsive after about 78 entries (measured 2026-08-22). Every stored
  create now goes through one `saveItems` call and one `saveAttachment` per
  entry; each entry keeps its own status, key, and error in the envelope
  and the journal. Because the session commits as a batch, the connector
  route now continues past a per-entry failure instead of stopping at the
  first one, as `items create --via connector` already does, and it refuses
  `--max-failures` and an explicit `--continue-on-error=false` (exit 2)
  before any request. A canceled run still reports and journals the real
  outcome of every entry the session already sent; only entries never sent
  stay `not_attempted`. `--fetch-pdf` creates and `recognize` entries still
  open one session per entry: the desktop resolver and recognizer steps are
  bound to each item's own session.
- **A command with a missing positional argument exits 2 and names it.**
  Commands that need an item, collection or search key, a DOI, a path, a
  query or a manuscript used to print help and exit 0, so a scheduled
  `items delete`, `collections delete` or `searches materialize` with an
  empty key variable reported success. `--help` still exits 0. A wrong
  argument count on any command now exits 2 instead of 1, and the message
  ends with `(usage: <use line>)`. `items summarize` with no key still runs
  with `--collection` or `--scope`, given directly or by a profile.
- **Invalid flag values and resource names exit 2.** An invalid `--via` or
  `--data-source`, an unknown `analytics --type`, and a negative `library
  health --require-fresh` now exit 2 (usage) instead of 1; a negative
  `--require-fresh` used to switch the check off. `analytics` lists the
  valid resource kinds and item types, and an unknown `--scope` type lists
  the valid scope forms. `watch` rejects an unknown resource name with exit
  2 before the first cycle, instead of failing or skipping it every cycle.
- **Profiles never apply approval flags.** `profile save` no longer stores
  `--yes`, `--allow-destructive`, `--allow-zotero-cloud` or `--dry-run`, and
  a profile or `ZOTERO_PROFILE` that holds one of them no longer approves a
  write. A stored `--max-changes` can only tighten the cap; a value above the
  default (500, or 50 under `--agent`) is ignored. Ignored values print a
  notice on stderr. Pass approvals on the command line.
- **A missing profile exits 3.** Every path that loads a profile now exits
  3 (it was 1), lists the available profiles, and prints an error envelope
  under `--json`/`--agent`.
- **`zotio init` asks before the first sync.** Under `--no-input` or
  `--agent`, the first sync runs only with `--yes`; without it the sync step
  reports `consent_required` and init exits 9. Before, init synced without
  asking. An interactive run asks `[Y/n]`. The new sync statuses are
  `consent_required`, `declined` and `read_error`. The health step's
  `status` is now `checked`; the verdict stays in `health_verdict` and the
  human output prints it once.
- **`import discover` and `import monitor` refuse to replace an existing
  manifest.** A manifest at `--out` can hold review edits, so a re-run to the
  same path now exits 9 before any request. Pass `--overwrite` to replace it.
  The report gains `replaced` and `dry_run`, and `--dry-run` writes no
  manifest and no lock file.
- **More commands refuse an unsynced library with exit 9.** `import scan`,
  `import resolve <dir>` and `items duplicates resolve` return
  `precondition_unmet` (`synced_store`) until a completed items sync exists.
  A completed sync of an empty library counts.
  Before, `import scan` printed "Run 'zotio sync' first." and exited 0,
  `import resolve` marked every DOI as a create, so `import apply` could
  duplicate library items, and `duplicates resolve` reported a zero-op
  success. A mirror that holds only collections no longer passes. Refreshing
  an existing manifest with `import resolve` still needs no mirror. `library
  health` with a gate (`--fail-on`, a gating `--for`, `--fail-on-new` or
  `--badge`) also exits 9 instead of passing over zero items.
- **`items duplicates resolve` reports conflicts instead of unsafe merges.**
  Trashed copies are left out of the plan, so a merge never lands on a
  trashed item or trashes the last live copy. An apply whose merge target is
  already in the trash writes nothing and reports a conflict. A half-applied
  merge (target updated, duplicate trash failed) now reports `ok: false`,
  status `conflict` with a `committed` reason object, and exits 1; it used
  to report `applied` and exit 0. A new run retries only the trash.
- **An unconfirmed connector save is a committed conflict.** When a
  connector create reports an error and the follow-up lookup also fails,
  `items new`, `import url/pmid/arxiv/isbn/doi`, `import apply --fetch-pdf`
  and `attachments add --via connector` now report status `conflict` with
  `committed: true`, the session and the connector key, and the journal
  keeps it. These were plain failures that invited a duplicate retry. `import
  doi` exits with the conflict code, and a save that committed but could not
  be filed is `applied` with a retry-filing message.
- **`feedback --send` fails when nothing is sent.** It exits 10 when no
  usable `ZOTERO_FEEDBACK_ENDPOINT` is set and 5 when the POST fails; it
  used to exit 0. The local entry is still recorded, and auto-send stays
  best effort. `feedback` no longer reads `AGENT_ID` from the environment;
  pass `--agent-id` to record one. `upstream.endpoint` now holds only
  `scheme://host[:port]`, not the full URL. `feedback --help` lists the
  exact fields that are stored and sent.
- **`zotio-mcp --transport http` no longer logs a generated bearer token.**
  It writes the token to a 0600 file in the zotio state directory, one file
  per bind address, and logs only the path. The file also works as
  `--mcp-auth-token-file`. Scripts that read the token from stderr must read
  the file instead.
- **MCP no longer advertises file-writing commands as read-only.** `export`,
  `export snapshot`, `demo`, `import discover`, `import monitor`,
  `collections bundle`, `collections export`, `annotations export`,
  `creators audit`, `library health`, `library wrapped` and `schema drift`
  now carry `readOnlyHint: false` and `destructiveHint: true`, so MCP hosts
  may ask for approval.
- **`--dry-run` no longer writes local files.** `demo` reports the sandbox
  files it would delete or seed and creates no database or WAL files.
  `export --output` and `export snapshot` leave the target, manifest and
  checkpoint alone. `collections bundle` and `import discover` create no
  directory, file or lock. `library health` does not write `--write-baseline`
  or `--report` and names each target on stderr. `schema drift` does not
  write the baseline and adds `dry_run: true` to JSON. `auth set-token`,
  `auth logout`, `profile save` and `profile delete` write nothing and take
  no writer lock. `export --output` now also prints a JSON result
  (`records`, `replaced`, `dry_run`) under `--json`/`--agent`.
- **`library health --limit` caps only the listed findings.**
  `remediation_plan` keys and counts now cover every counted finding, so
  piping them to `--keys-from -` no longer misses items.
- **`vault pull`, `vault push` and `vault resolve` check the library and
  the note binding.** A note served from another library than its recorded
  `zotero_library`, or from a desktop that cannot name its library (for
  example a signed-out one), is refused; the cached user ID is no longer
  proof. A saved note that is not a child of the vault note's item is
  refused instead of overwritten. Push and pull report these as `skipped` or
  `error`; resolve exits 9. `vault resolve` prints a JSON result under
  `--json`/`--agent`.
- **`workflow archive` runs `zotio sync --strict`.** `--json` now prints
  sync's NDJSON events instead of one summary object, the "Archived N
  items" line is gone, and a single resource failure exits 1 instead of 13.
  `--full` reaps rows deleted upstream like `sync --full`, and the archive
  no longer stops at sync's 100-page default, so libraries over 10,000 items
  complete again.

### Added

- **`--scope` intersects arms joined by ` AND `.** For example,
  `collection:KEY AND tag:NAME` selects the items in both. The text splits
  only where ` AND ` is followed by another arm, so `query:trust AND safety`
  stays one query. `library` cannot be combined. Every command that takes
  `--scope` accepts it, including `items bibliography`. A saved-search arm
  that cannot be evaluated refuses with exit 9; it never counts as empty.
- **`items bibcheck --check-retractions`.** The check asks CrossRef about the
  cited items only. A retraction is a critical `retracted_item` finding and an
  expression of concern is a high `expression_of_concern` finding, each with
  the citing lines, so `--fail-on` and exit 11 apply. A failed lookup is
  reported as a skip; under a `--fail-on` gate it exits 9. Without the flag,
  no CrossRef request is made.
- **`items bibcheck` and `items bibliography --manuscript` read Zotero Word
  and LibreOffice documents.** `.docx` field codes (including fields split
  across runs, `w:fldSimple`, footnotes and endnotes) and `.odt` reference
  marks and bookmarks are matched to items in the target library. Items that
  are missing, from another library, or unreadable are unknown. Findings name
  the paragraph that holds the field. These formats do not need Better
  BibTeX; `items bibcheck` requires it only for `.tex` and Markdown
  manuscripts.
- **`watch --health --health-check-preprints`.** Each cycle rechecks arXiv
  preprints in the health scope and reports a `preprint_published` finding
  once, when a published version appears. Answers are cached in
  `watch-preprints.json` in the state directory. A published answer never
  expires; an unpublished one is rechecked after `--health-preprint-recheck`
  (default 7 days, minimum 1 hour). A failed lookup keeps the last known
  answer and is reported as a skip.
- **`items enrich --missing-mesh`.** It reads an item's PMID, or finds it from
  the DOI through PubMed, and proposes the record's MeSH descriptors as
  automatic `mesh/<descriptor>` tags. It previews by default and skips items
  that already carry a `mesh/` tag. A PubMed outage is an error, not a skip.
  Enrich subject-tag provenance now counts only the tags actually added.
- **Saved searches resolve from the local mirror when Zotero cannot answer.**
  `--scope saved-search:KEY` evaluates the synced search against the mirror
  when the desktop local API is unreachable or refuses access. Supported
  conditions are text fields, creators, tags, collections, item type, and
  dates, with any/all join and the parent/child options. The empty Any Field
  row that Zotero saves in every new search (`anyField contains ""`) is
  evaluated as Zotero 10 does: it selects items with any field value, tag,
  creator, or annotation text. A non-empty Any Field value, a result that
  depends on notes or attachments whose note-index state the mirror cannot
  see, and any other condition are refused with exit 9 and named.
  `searches run` uses the same evaluator with `--data-source local`, and in
  the default mode when the desktop cannot answer. Like the desktop, it also
  returns the child attachments, notes, and annotations of each matched
  item. `--data-source live` never reads the mirror. A mirror that has never
  completed an items sync is refused with exit 9 instead of answering with
  an empty list.

- **`items bibcheck --follow-includes`.** A thesis whose chapters are pulled
  in by `\input{}` or `\include{}` passed the manuscript gate while a chapter
  cited an unknown key, because only the named files were read. With the
  flag, the braced forms are followed. Relative paths resolve from each root
  file's directory (TeX's own rule), so a file shared by two roots is
  checked against each root; absolute paths are read as given; `.tex` is
  appended when the path has no extension. TeX comments and the bodies of
  `verbatim`, `Verbatim`, `lstlisting`, `minted`, and `comment` environments
  are skipped, and a command whose `{path}` sits on the next line is still
  found. Every citation keeps the file and line it was found in and counts
  once, even when two roots reach its file. A missing include
  (`include_missing`) or a cycle (`include_cycle`) is a high finding and
  exits 11; the text output lists it even when no citation keys were found.
  `\input PATH` without braces, `\subfile`, and `\import` are not followed.
  `--json` lists the traversed files under `includes`. Without the flag
  nothing changes.
- **`watch --health-check-retractions`.** Runs the Crossref retraction
  check after each successful sync, the same check as `library health
  --check-retractions`. Each DOI (compared without case) is looked up at
  most once per 24 hours for the life of the watch process. A failed lookup
  keeps the DOI's last successful answer, so a known retraction is not
  reported as resolved during a Crossref outage; the cycle reports a
  `retracted_item` skip with precondition `external_crossref`, still
  completes, and retries the DOI on the next one. Requires `--health`.
- **`watch --health` reports skipped checks.** A `[health] <time> skipped
  <kind> (<precondition>): <detail>` line goes to stderr when a check starts
  being skipped or its reason changes, and `[health] <time> skip cleared
  <kind>` when it runs again. An unchanged skip is printed once, not every
  cycle. The webhook payload does not change.
- **`watch --health-scope`.** The health report after each cycle covers one
  cohort in the shared scope grammar (`collection:KEY`, `tag:NAME`,
  `item:KEY`, `query:TEXT`, `saved-search:KEY`) instead of the whole
  library. The scope is resolved again every cycle against the freshly
  synced store, and the retraction check looks up only the cohort's DOIs. A
  resolution failure prints `[health] ... scope error:` and skips that
  cycle's report without moving the baseline or posting the webhook. The
  webhook payload carries `scope`. Findings for items that leave the cohort
  count as resolved. Requires `--health`.
- **`annotations search --scope`.** Limits highlight search to the items in
  a scope. An annotation belongs to its attachment's parent item, or to the
  attachment itself when it is a standalone file. The local path filters
  inside SQLite before `--limit`, so a small limit no longer hides in-scope
  hits behind unrelated ones. `--refresh` fetches the live matches, looks up
  their attachments' parents in chunks of 50, and filters before color and
  limit; it needs a synced local store to resolve the cohort.
- **Reviewed imports can be filed into a collection.** The manifest gains a
  top-level `collection` (default destination) and a per-entry `collection`
  override; `import discover --collection KEY` writes the default and
  `import apply --collection KEY` overrides it for one run (an entry's own
  value still wins). Created items carry the key in `collections` on the Web
  route. On the connector route the shared session is filed to that target,
  and an entry whose override differs from it, or whose item already lists
  another collection, is refused before any creation. `recognize` entries
  are filed through their own session after Zotero recognizes the PDF. A key
  that is not in the synced local store is refused before the first write.
  Attach entries add a file to an existing item and are not re-filed. A
  manifest that sets `collection` anywhere is written as `schema_version:
  3`, which earlier releases refuse instead of creating unfiled items;
  manifests without it stay at version 2 and load and apply as before.
- **`search --fulltext --scope`.** Searches synced PDF text inside one
  collection, tag, query, item or saved search. The scope filter runs before
  ranking and `--limit`, so a hit outside the scope never takes a result
  slot. A `saved-search:` scope refuses (exit 9) when Zotero desktop is not
  reachable or its local API is off, even when no mirror exists. The MCP
  `search` tool takes the same `scope` with `fulltext`.
- **`items summarize --focus TERMS`.** Replaces the first-pages excerpt and
  the page-ordered annotations with ranked PDF passages and annotations that
  match the terms. `--max-chars` caps the PDF passages and `--max-annotations`
  caps the number of annotations. Each passage names its item and
  attachment. An item with no synced PDF text reports `not_indexed`.
- **`items bibliography --manuscript`.** Exports only the items a manuscript
  cites, once each. CSL-JSON, BibTeX, BibLaTeX and RIS keep first-citation
  order; the default `bib` format follows the CSL style's sort. `--follow-includes`
  also reads `\input{}` and `\include{}` chapters at the place they appear, as
  in `items bibcheck`. An unknown or ambiguous citekey, or a missing or cyclic
  include, writes nothing and exits 11, naming the file and line. The route
  needs a synced mirror, and `capabilities` lists it.
- **Duplicate attachment bytes.** `items audit --duplicate-attachment-bytes`
  and the `library health --for all` finding `duplicate_attachment_bytes`
  list stored attachments that share a Zotero MD5, split into same-item and
  cross-item, with reclaimable bytes when known. Nothing is deleted.
- **`library health --for all` flags linked PDFs.** The info finding
  `nonportable_attachment` names PDFs stored as linked files, which other
  devices and group members cannot open. Other presets are unchanged.
- **`watch --workflow-on-change`.** Runs the workflow only after a complete
  sync cycle that stored, rewrote or reaped rows. Unchanged cycles, and cycles
  whose sync or collection and trash reconciliation failed, log a skip.
- **`tail --workflow` passes the changed keys to the workflow.** Steps read
  upserted and deleted keys through `${trigger.json:PATH}` or
  `"stdin_trigger": "upsert_keys"` (for `--keys-from -`). The batch never
  approves a write. The baseline poll and cycles over 500 events skip such
  workflows, and `--resume` reuses the original batch. Older binaries refuse
  the new checkpoint version.
- **Workflow steps can select JSON fields from earlier steps.**
  `${steps.NAME.json:PATH}` fills one argument, and `"stdin_select": "PATH"`
  pipes the selected values (for example `findings[kind=missing_doi].item_key`)
  into `--keys-from -`. A missing or wrong-typed selection fails the step,
  and an empty one skips it. `workflow_submit` accepts `stdin_select`.
- **`import discover --overwrite`.** Replaces an existing manifest at
  `--out`; review edits in it are lost.
- **`collections bundle` writes a completion record.** The package is
  published as one generation, and `zotio-bundle.json`, written last, lists
  each file's size and SHA-256. A run that fails before publishing leaves the
  previous package intact. A run that fails while publishing leaves no
  `zotio-bundle.json`, so the package reads as incomplete until a rerun. The
  result lists replaced files under `replaced`.
- **MCP `command_search` reports `writesFiles`.** The field marks commands
  that write or delete local files.

### Fixed
- **`journal undo` of an `items enrich` run removes the provenance line it
  added to Extra.** Enrich now records the exact `zotio:` line it appended,
  the tags it added, and the value each filled field held before. Undo takes
  the line out of the live Extra in the same version-guarded PATCH that
  reverses the tags or fields, and leaves every other line alone. A field
  is restored only while it still holds the value the run wrote. DOI,
  abstract, citation-field, subject-tag, and MeSH-tag runs are undoable.
  Runs journaled before this release undo as before: their tags are
  removed, the Extra line stays, and field overwrites are refused.
- **An applied `items enrich` run that skipped a candidate prints its
  `run_id`.** The skipped list replaced the journal object, so the run id
  that `journal undo` needs was missing from the envelope.
- **`zotio export` validates `--format` and lists it in help.** A value other
  than `jsonl` or `json` is a usage error (exit 2) raised before any request.
  Before, any unknown value was written as JSON.
- **A permanent delete's local markers survive a power loss.**
  `ReapMirroredItem` commits the mirror-row removal and the deletion markers
  with `synchronous=FULL`. Other store writes keep `synchronous=NORMAL`.
- **`items enrich --attach-mode linked-file` publishes a PDF only after the
  whole download succeeds.** The download goes to a temporary file in the
  same directory, is synced, and is then linked into place without replacing
  an existing file. A killed run no longer leaves a truncated PDF that the
  retry refuses to overwrite.
- **`vault sync` and `vault push` sync the note directory after an atomic
  replace.** A power loss right after the rename can no longer lose the new
  note. A directory sync failure is reported as an error.
- **Stored attachment uploads refuse an HTTPS-to-HTTP redirect.** A 307 or 308
  from the storage endpoint to a plain `http://` URL could replay the upload
  body without encryption. The upload now stops at that redirect.
- **`journal undo` of a manual tag add keeps a later automatic tag with the
  same name.** The undo matches the recorded tag type exactly.
- **`tags audit fix` and `creators audit fix` fail with exit 9 when the local
  store is missing**, with the `zotio sync` remediation, instead of exiting 0
  with no plan. `tags audit fix` now declares `synced_store` in the
  capability registry.
- **The default `items move` preview needs no API key and sends no request.**
  It builds the plan offline, as `--dry-run` does.
- **`collections move` previews honor `--json` and `--agent`.** The preview
  uses the same envelope as `collections update` instead of a fixed sentence.
- **`items duplicates resolve` reports itself as destructive in agent
  context.** Its annotations now agree with the capability registry and the
  merge gate, which already required `--allow-destructive`.
- **`import url` writes an embedded venue into the field the item type
  defines.** A conference paper uses `proceedingsTitle`, a book section
  `bookTitle`, a web page `websiteTitle`, and a preprint `repository`; a book
  gets no venue field. Volume, issue, and pages from page metadata follow the
  same per-type rule. The venue used to go into `publicationTitle` for every
  type, which the Web API rejects for those types.
- **Ambiguous item creates keep their reconciliation evidence in the journal.**
  A lost response or write-token conflict now marks the create as possibly
  committed, so `journal undo` refuses to claim it reversed an unknown write.
- **A connector attachment retry does not trash another upload's empty parent.**
  An identical retry trashes an empty temporary parent only when it is more
  than seven minutes old, its abstract is exactly the marker zotio writes,
  and it has no child of any type at the moment of the trash. A younger
  parent may belong to a live upload and stays.
- **Sync clears a completed pass's resume cursor before advancing its version.**
  If either checkpoint fails, the next run does not skip earlier page results.
- **Watch health webhooks send `new: []` when no findings are new.**
- **`auth logout` clears the inline key before removing the credential file.**
  A crash after file removal cannot bring the old inline key back.
- **A torn journal tail no longer corrupts later entries.** The next write
  saves the damaged bytes separately and keeps the valid entries readable.
- **`export snapshot --resume` rejects a damaged checkpoint without changing
  the export.** Checkpoint updates use a synced temporary file and rename.
- **`workflow archive` rejects a null resource page.** It keeps the page
  cursor and reports an incomplete archive instead of marking it complete.
- **A failed vault note read stops `vault sync` before new notes appear.**
  The error names the unreadable file.
- **Watch health retries new findings after webhook failure.** Its webhook
  baseline advances after a successful drift delivery.
- **Webhook URL checks and desktop launches honor cancellation.**
  DNS preflight and URI handlers have bounded deadlines.
- **Tail rejects malformed change objects and failed cursor reads.**
  Neither failure advances the event cursor.
- **Sync fails a page when deletion markers cannot be read.** Full sync
  also fails when its deletion sweep fails, without clearing the checkpoint.
- **Mirror replay and its pending marker share one SQLite transaction.**
  A crash cannot leave a new mirror row without its suppression marker.

- **`agent-context` no longer says that `ZOTERO_API_KEY` is always required.**
  It reports `required: false`, with the MCP domain context wording: local
  reads need no key, and Web API operations need one.
- **The MCP domain context reports 6 tools** (it said 5). A test checks the
  number against the registered facade.
- **`attachments add` reuses an identical stored file whatever the sibling
  order.** An earlier sibling with the same filename but different content
  used to hide a later MD5 match and force a conflict.
- **A failed connector re-parent create never reports an unverified
  `temp_parent_key`.** The create-error path used to fall back to an
  unchecked key, which could be the real target item. Now only a key that
  carries this run's nonce is reported. Otherwise recovery uses
  `temp_parent_marker`.
- **An expired cache entry is a miss, not a delete.** The response and
  provider caches no longer remove expired files on read. The refetch that
  follows replaces the entry atomically. Removal on read could delete a value
  that another process had just stored. On Windows it could also leave stray
  `.expired` files.
- **Webhook, feedback, attachment upload and API connection errors no longer
  quote secrets.** A failed `--deliver webhook:` POST (also from `tail` and
  `watch --health`), `feedback --send` or attachment upload names only the
  endpoint or storage origin. A cause that can quote a URL, such as a
  redirect with an unparseable `Location`, is withheld, and a malformed
  webhook URL is refused without echoing it. Connection errors from the
  Zotero API, such as `doctor`'s `api: unreachable`, and `--dry-run` request
  previews mask credentials and query tokens in the URL. `auth set-token KEY`
  refuses the positional key without printing it. The warning for a rejected
  Zotero base URL masks credentials in the URL.
- **MCP saved-search scopes read the `ZOTERO_GROUP` library.** With
  `zotio-mcp` scoped to a group, a `saved-search:` scope in
  `zotero://health/{scope}` (and in the new `search` scope) read the
  personal library's saved search while checking the group's mirror.
- **`tail tags` events carry the tag name.** Every tag upsert used to report
  the key `<nil>`, so a `--workflow` trigger batch merged all changed tags into
  one entry.
- **A second `zotio-mcp --transport http` on a busy address keeps the live
  server's token.** The generated token file is written only after the bind
  succeeds.
- **Local reads and the MCP item and collection resources honour
  cancellation.** The store has context-aware `Get`, `List`, `Count` and
  `AnnotationsForItem`, and the generic local list/get path uses them.
- **Release: `publish_registry` waits for the MCPB assets.** It polls
  `gh release download` for up to 60 minutes and needs all six `.mcpb`
  files. GitHub's release-by-tag view can lag the upload. On v0.27.0 it
  lagged for about 41 minutes, and the job failed on its first attempt.
- **`annotations search --refresh` finds annotations by text, comment and
  tags.** It returned nothing for every query. Live matching folds case,
  accents, ligatures, curly quotes, dashes and formatting tags as Zotero
  does, so `seance` finds `séance`. It has no stemming or operators. With
  `--color` it no longer drops matches beyond the first 100 API hits.
- **`import file` reads RIS with a byte order mark and wrapped lines.**
  Untagged continuation lines join the previous title, journal or abstract.
- **`items stale` excludes items with annotations.** Annotations are found
  through the PDF or EPUB attachment.
- **`library wrapped` "Most annotated" totals all of an item's
  attachments.**
- **`library prisma` strips terminal control characters from source names.**
- **`items tags add/remove --batch` reports a malformed failure entry as
  failed.** It used to count that item as applied.
- **Batch creates no longer report a malformed failure entry as success.**
  `collections create`, `items create`, `import file` and `items enrich`
  read Zotero's batch response one failure entry at a time. An entry that
  cannot be decoded marks that object as failed with an unknown outcome
  (exit 13); before, one bad entry hid every failure and the run exited 0.
- **`watch` logs a failed cycle once.** The nested sync no longer prints its
  own `Error:` line and the full `zotio sync` usage block on every failed
  cycle.
- **A 412 write conflict says to review the change and re-run.** It used to
  suggest `zotio sync`, which cannot fix it.
- **`export --output` reports the real record count** for `--format json`
  and single-item exports (it said 0). It notes on stderr when it replaced a
  file.
- **`profile save` reports when it replaces an existing profile.**
- **`desktop wait` exits 9 when Zotero quits during startup** on a system
  where the Zotero directories cannot be watched. It used to hang.
- **`zotio doctor` reports the stable release as an update when you run a
  release candidate of it.** The `--help` example now uses `--fail-on
  stale`; `warn` is rejected.
- **`zotio init` hides the pasted API key** when it reads from a terminal.
- **`vault pull` errors start with `vault pull:`**, not `vault push:`.
- **`--dry-run` and `workflow run` help match the behavior.** `--dry-run`
  previews writes without sending them; read requests still run. A workflow
  applies steps in order, and a failed step leaves earlier writes applied.

## [0.28.0] — 2026-09-24

### Added

- **`zotio desktop status` reports whether Zotero desktop is running.** It
  reads the profile lock of every discovered Zotero profile (an fcntl lock on
  `.parentlock` on macOS and Linux; an exclusive `parent.lock` handle on
  Windows) and sends one ping to the local connector. `running` means the
  process is up (lock held, or the connector answered); `connector_reachable`
  means the connector accepts requests now, which imports need. `state` is
  `ready`; `starting` (lock held, connector silent, lock younger than the
  2-minute startup window); `busy` (past the window, the connector port
  accepted the connection but did not answer this check — one silent check
  is not a hang, since a large sync can hold Zotero's main thread for
  seconds); `connector_off` (past the window, every address of the
  connector host refused repeated connects — a hung Zotero's listener can
  refuse some, so one refused ping is not enough); or `stopped`. `unresponsive` is reported only by
  `desktop wait`, after a sustained stall. The lock age is the lock file's modification time, which
  Zotero resets when it takes the lock (`profiles[].lock_since`). It exits 0
  whatever it finds.
- **`zotio desktop wait` blocks until Zotero's connector accepts requests.**
  It returns at once if the connector already answers. While Zotero is closed
  it sleeps on filesystem notifications for the profile and data directories
  instead of polling, and probes only after a change; while Zotero is starting
  it re-checks the connector on a capped backoff. Past the startup window a
  connector that cannot take a request is re-checked every 20s with a 10s
  ping; only 60s without an answer, across 3 or more checks, returns exit 15:
  `unresponsive` if any check found a listener on the connector port,
  `connector_off` if none did (`stalled_since` set). Any answer in between
  ends the wait as ready. Exit 15 carries the
  state as `outcome`, because nothing on disk announces a recovery.
  `--timeout` bounds the wait (exit 14, `outcome: "timeout"`); no
  discoverable profile exits 9 (`outcome: "no_profile"`); `--watch-stdin`
  exits when a supervisor's pipe closes. It is hidden from the MCP surface
  because it blocks. The notifications come from the new dependency
  `github.com/fsnotify/fsnotify` (BSD-3-Clause; inotify, kqueue,
  ReadDirectoryChangesW), whose only dependency, `golang.org/x/sys`, was
  already linked.
- **Exit code 14: a bounded wait timed out.** Nothing failed; wait again.
- **Exit code 15: Zotero desktop is open but its connector cannot take
  requests** (`desktop wait`: hung, or connector disabled). Tell the user;
  waiting longer does not help until something changes.

## [0.27.0] — 2026-09-23

### Changed — breaking

- **`searches materialize` reads membership from the configured read source.**
  With hybrid routing, the desktop supplies saved-search results; item-version
  reads and guarded collection writes still use the Web API. Previously the
  command fetched search results from the Web API as well.
- **`items tags add/remove --batch` preserves request-level error codes.**
  An HTTP 401 now exits 4 with authentication guidance instead of the generic
  mutation-incomplete exit 1. Unattributable responses retain their request
  error details. Per-item conflicts still exit 1. A whole-request HTTP 409
  now exits 5 with the failed batch envelope as the only JSON document; it
  used to append a second document and, under `--idempotent`, report an
  `already_exists` no-op with exit 0.
- **Batch cancellation distinguishes unsent siblings from uncertain writes.**
  Cancellation before transport dispatch leaves untouched siblings
  `not_attempted`. A request that reaches the transport still reports its
  remaining siblings as failed with an unknown outcome.
- **`items note-template` reads metadata and annotations from one source.**
  Live reads follow the item's attachment and annotation chain without
  requiring a mirror. Local reads and auto fallback use the mirror for both.
  A failed live annotation read now fails the command instead of substituting
  stale local highlights. This replaces the unconditional `synced_store`
  requirement introduced in 0.26.0.
- **`schema drift --deep --db` compares the selected cache contents even when
  the schema version matches.** The fast path previously validated the cache
  but reused the baseline's per-type fields and creator types, hiding changes
  in another valid cache.
- **Commands refuse positional arguments they would ignore.** Every command
  that takes one key or identifier now fails before any request when given
  more than one: `items get/open/update/restore/children/annotations/cite/
  collections-of/file/fulltext/note-template/summarize`, `collections get/
  update/move/delete/items/tags/stats/gaps/export/subcollections`,
  `searches get/run/materialize`, `tags get`, `import doi/url/pmid/arxiv/
  isbn/file` and `vault resolve`. Flag-only commands (`creators rename`,
  `items new`, `tags rename`, `vault conflicts/pull/push/sync`) refuse any
  positional token. Previously they acted on the first key and dropped the
  rest in silence, and the `import` family did so on a write.
- **`search` searches every word you pass.** `zotio search machine learning`
  sent the query `machine` and dropped `learning`. It now joins the tokens,
  as `annotations search` already did.
- **The auto data source no longer falls back on text in a server response.**
  An API error whose body contained `connection refused` or `i/o timeout`
  was read as a transport failure, so the command served the local mirror
  and exited 0. A read whose body contained a local write-rejection string
  could do the same after a failed write-route lookup, because the write
  diagnostic, and its transport error, was attached to reads too. Both now
  return the API error and its exit code. A real refused connection or
  timeout still falls back.
- **The response cache is disabled, not shared, when no home directory
  resolves.** It used `/tmp/zotio`, which any local user can pre-create and
  fill with entries zotio served as Zotero responses. A missing, empty or
  relative `HOME` now turns the cache off with a warning. The location is
  unchanged at `~/.cache/zotio`.
- **The MCP server resolves the mirror exactly as the CLI does.** When no
  data directory resolved it placed `data.db` under `/tmp/zotio`, and in
  demo mode without `HOME` it opened the real `data.db` instead of
  `demo.db`. Search, SQL and every resource read now return the CLI's
  resolution error.
- **`items create --via connector` refuses a non-array body instead of
  writing through the Web API.** A silent fall back sent bytes to Zotero's
  cloud when the operator asked for the desktop's own file store. A single
  item object is now normalised to a one-element array on every route, so
  `--items '{…}'` and `--stdin` succeed where Zotero previously rejected the
  body, and still charge one operation against `--max-changes`.
- **A failed `items create --via connector` commit reports per item.** A
  `SaveItems` error used to fail the whole batch. Items the session already
  committed now report `applied` with recovery detail; unconfirmed items
  report `conflict` with `committed: true`, so no retry blindly re-creates
  them. When every item is recovered, a requested target collection is still
  filed; before, recovery skipped the filing and reported success.
- **`tags rename` separates a write-route failure from an empty match.** A
  resolution failure now exits with the code for its error class and names
  the cause. Previously it reported "nothing matched", so a real error looked
  like a successful no-op. Setup errors keep their own code: an invalid
  config exits 10, as it does for every other command, instead of 5.
- **A failed requested attachment is visible in the `import apply`
  envelope.** The created parent carries its key, `committed: true`, the
  title and a created-but-unattached message, so the half-made item is
  reconcilable. The status stays `failed` and the command still exits 1.
- **`Store.DB()` returns a `*GuardedDB`, not a `*sql.DB`.** Writes go through
  `ExecWrite` under the write mutex, and the read methods accept only
  `SELECT`, `WITH`, `PRAGMA` and `EXPLAIN`, so a write smuggled through
  `Query` or `QueryRow` is refused instead of running past the single-writer
  contract of ADR-0005. `Exec`, `Query`, `QueryRow` and their `Context` forms
  keep their names; raw `Begin`, `Conn` and `Close` are gone, and
  `WithWriteTx` covers multi-statement work.
- **The MCP command mirror refuses non-string positional arguments, and
  positional arguments that select another command.** A numeric, boolean,
  array or object `args` value now returns an input error naming the string
  contract; previously the facade dropped it and ran the command with no
  positionals. Positional arguments that resolve to a different or
  `mcp:hidden` subcommand — `command_run {"name":"capabilities","args":
  "drift"}` reached the hidden drift probe — are refused on the mirror, the
  facade and `workflow_submit` alike. Ordinary positional arguments are
  unchanged.
- **Configured custom headers no longer reach a destination that is not
  trusted for authentication.** Only `Zotero-API-Version`,
  `Zotero-Write-Token`, `If-Unmodified-Since-Version`, `If-Match` and
  `If-None-Match` are merged for the local plane and for a sanitised fallback
  base. Previously every `config.Headers` entry was merged and only
  `Zotero-API-Key` and `Authorization` were stripped afterwards, so a custom
  token header reached the local plane.

### Fixed

- **Batch writes and the create paths no longer read a non-envelope body as
  blanket success.** A 2xx response that is not the documented batch
  envelope, or whose claimed indices do not cover the request exactly, now
  fails closed with an unknown outcome for every object in that request. The
  gate covers `items tags add/remove --batch`, `items create`,
  `collections create` and the `import file` batch path, and accepts the
  legitimate create shape that repeats an index in `success` and
  `successful`.
- **Collection child reads stop corrupting the local mirror.** An auto-mode
  `collections items` cached item payloads under the `collections` resource,
  and `collections tags` did the same with tags. Each now caches under its
  real resource, and a rendered child response caches nothing.
- **`items update --tags/--collections` replacements survive plane lag.**
  A whole-list replacement now replays into the mirror through the existing
  write-through and pending-write path, and the marker retires only once the
  read plane matches the write.
- **Connector import keeps response positions.** A keyless response entry was
  dropped from the slice, which attributed every later item to the wrong
  input. The slot is now kept and reported as a committed conflict.
- **`CloneForRead` validates its base URL.** A clone aimed at an untrusted
  base carried the API key and configured headers. It now runs the same
  trusted-base validation the constructor runs, warns on stderr and targets
  the default base.
- **Expired cache cleanup keeps a concurrently published fresh entry.** The
  delete is now conditional on the entry still being the expired one.
- **A failed `SetUpdateChecksEnabled` persist leaves the live config
  unchanged.** The change is staged and committed only after the save
  succeeds.
- **Cancelled reads and writes stop instead of running to completion.** The
  request context now reaches the MCP FTS search, the `zotero://status`
  reads, the local `search` and `search --type` reads on the CLI, and the
  SQLite write wait in sync; a cancelled sync rolls its batch back.
- **The auto data source falls back to the mirror on a timeout.** User
  cancellation still never falls back.
- **A base URL written with a trailing dot receives the API key.**
  `https://api.zotero.org./users/0` passed base-URL validation but failed the
  authentication gate, so every request went out unauthenticated and returned
  403. Both checks now canonicalise the host the same way.
- **`tags inventory` counts and classifies tags correctly.** `library_count`
  counted tag rows, so whitespace variants of one tag on one item counted
  twice, variants on different items overwrote each other's totals, and
  tagged attachments, notes and annotations inflated it even though they can
  never sit in a collection. `collection_only` compared item-collection rows
  against that total, so an item filed in two collections could mask
  unfiled use of the tag, or a fully filed tag was reported as used
  elsewhere. `library_count` is now the number of distinct regular items
  carrying the tag, and `collection_only` compares distinct items in scope
  against it. `collection_count` is unchanged.
- **The auto data source falls back when a response is cut off or the proxy
  refuses the tunnel.** A successful response whose body ended before its
  `Content-Length`, and an HTTPS proxy answering `CONNECT` with a non-200
  status such as 407, failed the command instead of serving the mirror with
  `api_unreachable` provenance. Only an interrupted transfer counts: an
  error status whose body is cut short, a complete body that is malformed
  JSON or corrupt gzip, and a cancelled request still never fall back.
- **A relative or empty `HOME` no longer resolves paths against the working
  directory.** Every home-derived path (data, config, state, the store,
  the writer lock, the demo store, the schema baseline, the Zotero profile
  lookup, the Zotero and provider response caches, and `~` in
  `[vault].root`) now requires an absolute home. Each fails, skips or
  disables itself as it already did for a missing home. `schema drift` used
  to discard that error and read and write its baseline under the working
  directory, and a `[vault].root` of `~/notes` stayed literal and wrote the
  vault into a directory named `~`. Both now fail with the reason. On
  Windows, an empty or relative `APPDATA` made the stored-upload storage
  guard find no Zotero profile and permit a cloud upload; it now refuses, as
  it already did on macOS and Linux.
- **A relative `ZOTERO_PROFILE_DIR` is refused.** The pin resolved against
  the directory zotio started in, so one setting named different profiles
  from a shell and from an MCP host, and a `prefs.js` placed there could make
  the stored-upload guard permit a cloud upload. The guard now refuses with
  `ZOTERO_PROFILE_DIR must be an absolute path`, and names `~` when that is
  the cause: MCP host configs pass it unexpanded. `ZOTERO_CONFIG` stays
  relative-capable on purpose: it is the environment form of `--config`.
- **A malformed JSON response fails the read instead of printing a string.**
  A complete successful response whose body did not parse reached the
  `--json` envelope as `"results": ["<raw bytes>"]` with exit 0, so a script
  reading `.results[]` got a string where it expected items. Reads that
  request JSON (no `--format`, or `json`, `csljson`, `versions`) now exit 5
  with `response body is not valid JSON`, never echo the body, never fall
  back to the mirror, and never cache it. This covers `items trash` and
  `groups list`, which read outside the shared path. Text formats such as
  `bibtex`, `ris` and `keys` still arrive as a string result.
- **`export snapshot --resume` no longer duplicates or tears JSONL rows.** A
  page written only in part, or written in full before its checkpoint was
  saved, stayed in the data file, and the resumed run fetched that page again
  and appended it. The checkpoint now records how many bytes are committed
  and resume cuts the file back to that point first. A checkpoint written by
  an older version is checked line by line against its committed item count
  before resuming.
- **`import discover --direction forward` pages OpenAlex the supported way.**
  It sent `per-page=200`, which OpenAlex now documents as deprecated legacy
  paging that will be removed; `per_page` allows at most 100. It now sends
  `per_page=100` and reads twice as many pages, so it still scans up to
  1,000 citing works.

### Added

- **`export snapshot --format bibtex|ris|csljson`.** A whole library,
  collection or tag scope can now be snapshotted as one `.bib`, `.ris` or
  CSL-JSON file with the same resumable paging and the same manifest as the
  JSONL snapshot. Each page is requested as `format=json&include=data,<format>`,
  so the manifest still records each item's key, version and data hash, and
  `export snapshot verify` means the same thing in every format. The manifest
  and the checkpoint record the format; `--resume` with a different format is
  refused before any request. Attachments, notes and annotations are counted
  in the manifest but not written: Zotero renders them as blank BibTeX and RIS
  and as CSL "document" records on both the desktop and the Web API, so a
  library or collection scope would otherwise fail on its first child item.
  The report gives `entries` written and `skipped_non_bibliographic`. CSL-JSON
  accepts both the Web API's embedded object and the desktop's string-wrapped
  array. A regular item that lacks the requested field fails with exit 5 and
  names the item instead of writing an empty entry. JSONL stays the default
  and is unchanged. Measured on a 4,906-item library: 1,218 BibTeX entries,
  the same citekeys as Zotero's own top-level `format=bibtex` export.
- **`items unfiled --suggest` ranks collections to file each item into.** It
  compares each unfiled item's tags, creators and venue with the items already
  filed, using the same signals as `items similar`, and scores a collection by
  the mean of its three best-matching members. Each shared tag, creator or
  venue splits its vote across the collections its filed items occupy, so a
  status tag such as `/unread` or a broad journal that spans many collections
  is weak evidence, and suggestions below `--suggest-min-score` (default 0.05)
  are dropped. Each row gains `suggestions` (collection, name, score, reasons;
  `--suggest-limit`, default 3) and a `recommended_action` such as
  `zotio items move K1 --to ABCD1234`. An item with no match gets
  `suggestions: []`. It reads the local mirror only and never moves anything;
  `--help` shows the pipe into `items move --keys-from`.
- **`searches materialize` refreshes a collection and can prune it.** It now
  reads the target collection first and plans an add only for search results
  that are missing, instead of one operation per result. The output reports
  `unchanged_count`, `stale_count` and `stale_keys` under `journal`, next to
  the `run_id` of an applied run. `--prune` also removes stale members, as
  undoable membership removals, still preview-first. It refuses `--prune`
  when the search returns nothing but the collection has members, so a
  closed Zotero or a broken search cannot empty a collection. Membership is
  read from each item's own `collections`, so a child attachment the
  collection endpoint returns is never mistaken for a stale member. A search
  match that is a child note or attachment is skipped and reported
  (`skipped_child_keys`) instead of sending a collection change Zotero
  rejects.
- **`import monitor` finds new work by author or topic.** It searches
  OpenAlex for works published since `--since` (optionally until `--until`)
  by one or more `--author` (ORCID or OpenAlex author ID) and/or a `--query`,
  drops what the library already holds by DOI and then by normalized title,
  and writes the same reviewable manifest `import resolve` and `import apply`
  consume, with each entry's OpenAlex work ID, publication date and matching
  author or query under `discovery`. It stores no state and never caches the
  feed, so a scheduled run always sees the current results. Set `--since` a
  few weeks before the last run: OpenAlex publication-date filters miss
  works indexed late or backdated, and de-duplication drops what you already
  imported. It is not a complete feed of newly indexed records. Works
  without a DOI are counted and left out, because `import resolve` cannot
  fetch them. It needs the synced mirror for de-duplication (exit 9 without
  one), and a provider failure exits 5 and writes no manifest; an empty feed
  is a valid, empty manifest.

## [0.26.0] — 2026-09-15

### Changed — breaking

- **`broken_attachment_file` reports one of three reasons instead of
  `missing`/`unresolved`, and each gets its own remedy.** `evidence.reason` is
  now `never_downloaded`, `file_vanished`, or `stale_mirror`, and
  `evidence.has_md5` is new. Previously every class recommended
  `--repair-pdf`, which re-attaches nothing for a mirror row whose item
  Zotero has deleted, and which would fetch a *different* PDF for an
  attachment whose real file is recoverable from storage. A stale row now
  recommends `zotio sync`; a vanished file points at storage, not Unpaywall,
  because the library's page numbers and annotations refer to the original.
  Measured on a 4,912-item library: 175 `never_downloaded`, 4 `stale_mirror`.
- **`items audit --verify-files` refuses instead of reporting the whole
  library broken.** It now checks that the configured base URL is the Zotero
  desktop local API and probes a library endpoint before it walks
  attachments; an unmet condition returns the standard `precondition_unmet`
  envelope with the `live_local_api` precondition and exits 9, where it
  previously exited 0. With Zotero closed, or with the base pointed at
  `api.zotero.org`, every request failed and every PDF attachment in the
  mirror was reported missing on disk — a clean exit code announcing
  catastrophic library corruption that had not happened. A per-attachment
  request failure now exits 5 with the API-error envelope rather than
  producing a broken-file finding: only a resolved path that does not stat is
  broken. A reachable run keeps the previous audit envelope and exit
  behavior.
- **`library health --verify-files` reports an indeterminate check instead of
  quietly dropping attachments.** The reachability probe only proved the
  desktop was answering *before* the scan. If Zotero exited mid-scan, or a
  single attachment request failed transiently, that attachment was silently
  omitted from the check — up to the whole PDF corpus could vanish from the
  result at a passing exit code, in the command the CI gate runs. The first
  lookup failure is now a loud `broken_attachment_file` skip carrying the
  `live_local_api` precondition and its remediation, and no partial findings
  are emitted. Both this probe and the `items audit` one now bypass the
  response cache, so a warm `/items` entry can no longer make an unreachable
  desktop look alive.
- **`items enrich` rejects `--collection` combined with `--keys` or
  `--keys-from`.** Lowering `--collection` to a scope expression made the
  selection key-restricted, which overwrote an explicit key filter instead of
  intersecting with it: `--missing-doi --collection COL --keys KOUT` would
  have enriched every item in `COL`. The pair is now a usage error at exit 2,
  matching the existing `--scope` guard. `--repair-pdf --collection COL`
  without explicit keys is unaffected.
- **`import resolve` exits non-zero when a provider lookup fails, in both
  modes.** Directory resolution and manifest refresh each write their
  manifest and then report `N fanout request(s) failed: <path>: <error>`,
  where both previously exited 0. A transient CrossRef or DataCite failure
  used to leave a silently incomplete manifest behind a successful exit. A
  PDF with no discoverable DOI is unchanged: that is a note, not a failure.
  A cancelled or timed-out run now writes **no** manifest at all rather than
  a truncated one, because the artifact is later consumed by `import apply`
  and carried no record of its own incompleteness.
- **`items enrich --validate` fails on a local store read error.** The
  pre-existing loop skipped an unreadable mirror row and exited 0, validating
  a silently smaller set than the operator asked for. A genuine read failure
  is now reported. A row the mirror no longer holds — pruned by a concurrent
  sync — is still skipped, which is the documented behavior.
- **`items note-template` declares the `synced_store` precondition.**
  Annotations are read from the mirror, so on an install with no local
  database the command used to emit a successful note with a silently empty
  annotation section for an item that has annotations in Zotero. It now
  refuses with the `precondition_unmet` envelope and `zotio sync`
  remediation, at exit 9. An item with a healthy mirror and genuinely zero
  annotations still renders the labelled, empty section.
- **`schema drift --deep` reads the cache only when `--db` selects it.** The
  cached deep path was applied unconditionally, so the command acquired an
  undeclared mirror requirement and a fresh install could no longer run
  `--deep` at all. It fetches per-item-type schema live and in parallel by
  default. With `--db <path>`, a stale, partial or unverifiable cache now
  returns exit 9 and `precondition_unmet` rather than reporting clean; when
  the live `Zotero-Schema-Version` header is absent — as it is against the
  Web API — or the cache table is missing, the command falls back to live
  requests instead of trusting an uncertifiable snapshot.
- **A partial per-item-type schema fan-out exits 13, not 0.** Successful rows
  landed before the fan-out error surfaced, so a sibling resource succeeding
  was enough for the whole `sync` to return 0 and print `Sync complete` over
  an incomplete snapshot. Such a run now carries `degradedErr` through
  aggregation, prints `Sync incomplete`, and leaves the checkpoint unadvanced
  so the failed item types are retried. `--strict` is unchanged; a partial
  fan-out exits 13 with or without it.

### Fixed

- **The health remediation plan bucketed findings by kind alone**, so a
  finding recommending `zotio sync` had its key piped into the `--repair-pdf`
  step. A finding now enters a plan step only when its own recommended
  command is that step's command.
- **`import pmid` did not record the PMID it imported**, so the item was not
  findable by its own identifier afterwards, and **`items find --pmid` looked
  in the wrong place.** Zotero carries `PMID` as a first-class field on
  `journalArticle`; the importer now writes it there. The lookup previously
  matched only a `PMID: <id>` token in Extra — and its SQL prefilter selected
  only Extra-bearing rows — so it could not see an item whose identifier sat
  in the real field. That is what the desktop produces: saving through the
  Zotero connector, the default route while Zotero is running, moves a
  recognized `PMID:` Extra line into the field and leaves Extra empty. The
  lookup now accepts both homes, so items written by either route, by an
  older zotio, or by another tool all resolve; matching stays exact, and a
  prefix still does not match.
- **`make test-race` omits `-count=1`, so a cached pass could satisfy the
  release gate.** `dev/releasing.md` warns in plain words to distrust a
  cached pass; the gate enforcing it did not pass the flag.
- **`items enrich` overwrote the live Extra field with the mirror's stale
  copy.** A Zotero `PATCH` replaces `extra` wholesale, and the apply path
  built the new value from the proposal, which comes from the local mirror.
  Applying `--missing-doi`, `--missing-abstract` or `--missing-citation`
  therefore destroyed anything written to Extra since the last sync — a
  Better BibTeX citekey, a reader's own note. The provenance line is now
  appended to the Extra read from the write plane, reusing the single
  write-plane read that already resolves the `If-Unmodified-Since-Version`
  precondition. The mutation plan no longer records an `extra` change at all:
  it is computed before the live read, so replaying it through the mirror
  write-through and the pending-write marker reintroduced exactly the stale
  value on the local plane, and re-applied it on every sync until the marker
  expired. A missing Extra in the mirror self-heals on the next sync; a wrong
  one does not.
- **`items enrich --repair-pdf --collection <KEY>` refused to run.** The
  shared scope reconciliation returns an empty expression when `--scope` is
  absent, so `--collection` never became an exact key set, `repair_pdf` saw
  an unkeyed queue, and the command failed with `repair_pdf has no
  library-wide work queue` — the opposite of what its own help text
  promises. Enrich now lowers its collection sugar to a scope expression
  before resolving the selection.
- **`redactURL` failed open, so a credential could reach a machine-readable
  envelope.** An unparseable URL was returned verbatim, query string
  included, and userinfo was masked only when it carried a password — a bare
  `https://<secret>@host/` passed through. It now returns a fixed placeholder
  on a parse failure and masks any userinfo. The `library health
  --verify-files` skip detail, which the CI gate persists, was printing the
  configured base URL with no redaction at all while its `items audit` twin
  redacted it; both now redact. A probe transport failure no longer
  interpolates the absolute request URL, which carried the query string.
- **A provider error could rewrite the operator's terminal.** A non-2xx
  provider response was rendered into the error verbatim against a 4 MiB
  body ceiling, and the single stderr sink printed it without sanitizing, so
  ANSI and OSC escapes in a third-party response body reached the terminal —
  duplicated per failed entry, up to `--limit`. Bodies are now capped at 512
  bytes and marked when truncated, and every top-level CLI error is
  terminal-sanitized, which closes the class for all commands.
- **An abstract containing a managed fence marker could delete a reader's
  notes.** `items note-template` became a second producer of managed regions,
  but wrote the Zotero abstract unsanitized above them, and
  `replaceManagedBlock` binds to the *first* marker. A later `vault sync`
  would replace everything from inside the Abstract section to the real end
  marker. Both renderers now neutralize fence markers in the abstract, as
  `vault sync` already did.
- **Logseq annotations rendered outside their own section.** The Logseq
  template emits a bullet heading, but inserted the shared annotation block
  unindented, so every annotation parsed as a top-level sibling and the
  labelled section rendered empty. Annotations are now indented as children.
- **The per-item-type schema fan-out had no cardinality ceiling.** The work
  list came from whatever `/itemTypes` returned, and every response was
  buffered before a single write transaction. Zotero ships roughly 36 item
  types; more than 512 is now refused by name and count, and rows are written
  in bounded groups rather than accumulated.
- **Mutation result rows reached the terminal unsanitized.** Every write
  command prints one row per item, splicing in server-controlled text — an
  API error body, a per-object rejection message. Terminal sanitization was
  added to the process error sink but not to that row printer, so an escape
  sequence in a Zotero response could still rewrite the operator's screen.
  Rows are now sanitized for every mutation command. JSON output was never
  affected: encoding escapes control bytes.

### Added

- **`zotio sync --resources schema-item-type-fields` and
  `--resources schema-item-type-creator-types` cache the per-item-type schema
  endpoints.** Both are parameterised by item type, so each reads the synced
  `/itemTypes` list and fans one bounded request out per type through
  `cliutil.FanoutRun`, storing rows keyed by item type. Neither is in the
  default resource set: one full pass costs one request per item type, so
  they must be named explicitly. An incremental sync whose
  `Zotero-Schema-Version` is unchanged re-reads nothing.
- **`zotio schema drift --deep --db <path>` reads the deep comparison from
  the cached snapshot.** Without `--db`, `--deep` still fetches
  `/itemTypeFields` and `/itemTypeCreatorTypes` live, now fanned out in
  parallel instead of one sequential request per item type. The cache path's
  new refusal behavior is described under *Changed — breaking*.
- **`items note-template` renders the item's own annotations.** Both the
  standard and Logseq templates now fill the managed annotation region from
  the mirror, the way `vault sync` and `items summarize` already did, instead
  of emitting prose telling the reader to run `annotations export` and paste
  the result. An item with no annotations keeps the labelled, empty section.
- **`items tags add --batch` and `items tags remove --batch` write up to 50
  items per request.** A tag run costs three requests for each item it
  changes — a planning read, an apply-time re-read, and a PATCH — so a
  200-item sweep where every item changes made 600 requests and, at the 0.95s
  per item measured in `dev/field-report-2026-08-08-verification.md`, took
  over three minutes. The batched path reuses the planning read and groups
  the writes: the same 200 items cost 204 requests. An item that already
  carries the tag is a no-op and always cost only its one planning read.
  Reads are still one per item, because tag merging needs each item's current
  tags, so the saving is in writes alone.

  Each object carries its own `version`, so the precondition is per item and a
  stale one comes back as that item's own `conflict`, at exit 1, carrying
  Zotero's own message; every other item in the request still reports its own
  status. Zotero's multi-object update merges rather than replaces — measured
  live and recorded in `dev/field-report-2026-09-15-batch-write-semantics.md`
  — so fields the request omits are preserved.

  The flag is opt-in because it waives guarantees the default path makes. The
  precondition travels in the object body rather than an
  `If-Unmodified-Since-Version` header, since one header cannot express many
  versions. And the run cannot stop at the first failure, because every object
  in a request reaches Zotero together: both `--max-failures` and an explicit
  `--continue-on-error=false` are refused rather than silently ignored, and
  the refusal is checked before the preview so a dry run cannot succeed for a
  flag set the apply rejects. If the run is cancelled after a request was
  sent, its items report `failed` with an unknown-outcome reason rather than
  `not_attempted`, which would invite a duplicating retry.

### Changed

- **`items enrich --validate` and the two `import resolve` manifest loops fan
  out.** All three ran one network round trip per item while the bounded,
  order-preserving `cliutil.FanoutRun` already backed `buildEnrichProposals`.
  Result ordering is unchanged; apply and manifest-write steps stay
  sequential.

## [0.25.0] — 2026-09-10

### Changed — breaking

- **`items summarize` emits a different annotation shape.** Each annotation in
  a summary or collection bundle now carries `key`, `parent_item`,
  `date_added` and `color` beside the existing `page`, `type`, `text` and
  `comment`, and every one of those fields is always present, including when
  empty. The previous shape omitted empty values, so a consumer that
  enumerated keys or rejected unknown fields must be updated. The bundle goes
  to a model that may quote a highlight, and the old shape dropped the
  annotation key needed to verify the quote; it also disagreed with what
  `annotations export` emitted for the same highlight. Both now use one
  annotation shape. Note that `parent_item` is the annotation's direct parent,
  which for a PDF highlight is the **attachment** key, not the source item;
  the source item is the bundle's own `key`.
- **`broken_attachment_file` findings are now keyed by the parent item.**
  `item_key` was the attachment's own key, which no fixer can consume:
  `--keys-from` selects item cohorts, and an attachment key is never a member
  of one. The attachment key moves into `evidence.attachment`, where a human
  re-linking the file still reads it.

### Added

- **`items enrich --repair-pdf` re-attaches an open-access PDF for items whose
  existing attachment file is broken.** `broken_attachment_file` is the only
  `sevCritical` health check with no runnable fixer, because `--missing-pdf`
  selects items with NO PDF child and a broken attachment is a child whose
  file is gone. `--repair-pdf` inverts that predicate, so the finding now
  carries `zotio items enrich --repair-pdf --keys-from -` whenever the parent
  item has a DOI to resolve; without a DOI the finding stays manual prose
  rather than recommending a command that could only skip. The repair
  requires `--keys`, `--keys-from`, `--scope`, or `--collection`: whether a
  file is broken is only knowable from the live desktop API, so an unnamed
  cohort would mean "every item that has a PDF". The new attachment is an
  addition, not a replacement — Zotero cannot re-point a broken attachment,
  and deleting the old child would discard the annotations stored against it.
  A repeated repair is a no-op: it reconciles against an existing linked-URL
  child for the same parent and URL instead of stacking duplicates. Both
  `library health` and `items audit --verify-files` now surface the repair,
  and it appears in the health `remediation_plan` alongside the other
  enrich fixers.
- **`items enrich --missing-subjects` proposes OpenAlex subject terms as tags.**
  `missing_tags` was the only health check with a nil `recommended_action` —
  an untagged item was a report with no next step. It now carries
  `zotio items enrich --missing-subjects --keys-from -`. Only concepts
  OpenAlex scores at or above 0.50 are proposed, the strongest six at most,
  written as automatic `concept/<term>` tags so a managed subject term stays
  distinguishable from a tag you typed and is removable by one prefix. The
  write merges against the item's live tags read from the plane the PATCH
  lands on: the Zotero tag array is replace-only, so a write built from the
  local mirror would delete anything tagged since the last sync. Like every
  other enrich category it records provenance in the item's Extra field,
  naming the provider, the date, and the terms, in the same PATCH as the
  tags.

### Fixed

- **`library health --verify-files` never actually ran.** The check probed
  `/`, which resolves against a base ending in `/users/0`, and Zotero answers
  `/api/users/0/` with 404 — only `/api/` returns 200. The probe therefore
  failed whether or not Zotero was running, so `broken_attachment_file`, the
  only `sevCritical` check, emitted its "Zotero desktop is not reachable"
  skip forever. It now probes a library endpoint. On the first real run after
  the fix it reported 179 broken attachments in a 4,912-item library. The
  same bug applies to `items audit --verify-files`.
- **Webhook delivery streams the spool the same way on the first attempt and
  on a retry.** The first attempt handed `net/http` the spool file itself,
  which selects a zero-copy `sendfile`, while a retry streamed through
  userspace. The two attempts differed by a syscall that no caller asked for,
  and `sendfile` is denied under a sandbox that permits loopback.

## [0.24.0] — 2026-09-05

### Changed — breaking

- **Conditional writes no longer auto-retry ambiguous failures from an HTTP
  precondition alone.** A write that committed but lost its response could
  replay a stale precondition and report a false HTTP 412 conflict. The client
  now returns the original transport or server error. Explicit HTTP 429 rate
  limits still retry. Writes with a `Zotero-Write-Token` still retry because
  their endpoint can reconcile the token-replay response.
- **Incomplete full syncs now fail instead of leaving a resumable cursor.**
  `sync --full` always restarts at page zero, and a capped or interrupted pass
  exits non-zero until an uncapped full pass completes. Incremental cursors now
  carry their read plane and effective query; a cursor from another plane,
  mode, or `since` checkpoint is discarded instead of being replayed against a
  different result set.
- **Operational `--fetch-pdf` failures now fail the attachment operation.**
  Resolver absence remains a successful `no_op`, but connector setup, resolver
  checks, and attachment saves no longer report success. The result keeps the
  committed parent key or connector session and tells callers not to recreate
  the parent.
- **Diagnostics no longer describe unreadable state as healthy or absent.**
  `doctor` reports `cache.status: error` when any cache query fails, and the MCP
  archive status returns an error for a corrupt or inaccessible existing
  database. Only a missing database reports `not initialized`.
- **A conditional write that may have committed is reconciled before its final
  status is reported.** A retry that receives 412 after a lost response can now
  report `applied` or `converged` when a write-plane read confirms the requested
  fields. A non-matching object remains a conflict.
- **`--group all` now runs only allowlisted commands, and refuses the rest
  loudly.** Fan-out repeats one command per library, which is safe only for a
  read that is finite, library-scoped, side-effect-free and
  output-namespace-safe. A command outside that allowlist exits 2 naming the
  property it breaks, rather than being repeated and producing plausible wrong
  output. `items duplicates --group all` additionally requires `--json` (or
  `--agent`), because its advisory rows exist only in the JSON report.
- **The `--group all` aggregate no longer carries a per-library `output`
  field.** Each library's payload is now printed verbatim under its own heading
  in text mode. The removed field could never appear in the JSON aggregate, and
  its absence was why a library whose payload parsed printed a heading and
  nothing else.
- **`items create`, `items new` and `import apply` now emit one write
  envelope.** Creates route through the shared mutation engine on both the Web
  and connector paths, so they are journaled, undoable, and mirrored for
  immediate `--data-source local` reads. The three previous bespoke output
  shapes (a preview envelope, a connector object, and a Web object) are gone.
- **A pinned Better BibTeX key written by Zotero itself is now recognised
  everywhere.** zotio parsed only `Citation Key: ` with a space, while Zotero
  writes `Citation Key:` colon-tight. Five surfaces read that field and
  disagreed. `items citekey-conflicts` therefore stops reporting a colon-tight
  key as missing and starts reporting two of them as the conflict pair;
  `library health`, `items bibcheck` grouping, CSL-JSON citekey selection,
  `items note-template` and vault note filenames all change to the same
  corrected answer.
- **Webhook and feedback delivery now treat only 2xx as delivered.** Redirects
  are refused rather than followed, so a 301 or 302 meant the payload was never
  delivered while the command reported success. The error names the status.
- **`tail --interval 0` or a negative interval now exits 2.** It previously
  panicked in `time.NewTicker` and printed a Go stack trace. `--follow=false`
  ignores the interval and polls once, as it always should have.
- **The local store schema version is now 9, and the first run after upgrading
  must be `zotio sync`.** Read commands refuse a store below the required
  version and name that remedy, which is the existing forward guard rather than
  new behaviour; the released 0.23.0 store is version 6, so a sync was already
  required. The version-9 migration repairs the search index in place — see the
  duplicate-result fix below — and takes about 1.5 seconds on a 289 MB mirror.
- **`items delete` now rejects more than one key instead of silently dropping
  the rest.** The command was built entirely from the first argument, so
  `items delete K1 K2 --permanent` purged `K1` and discarded `K2` with no
  message. It is a usage error now. Pass one key per invocation.

### Added

- **`items find` answers a near miss instead of returning nothing.** When an
  exact `--title` or `--citekey` lookup matches nothing, the closest candidates
  in the library are reported under a sibling top-level key
  (`near_title_matches`, `near_citekey_matches`) with a score, never inside
  `.results`, so a typo is distinguishable from an absent paper.
  `meta.title_lookup` and `meta.citekey_lookup` name the outcome, including
  when the near search itself failed, so that is never read as a confident
  negative. Titles are ranked over the FTS index; citekeys by edit distance
  over the whole key, where a differing digit costs double a differing letter
  because a wrong year is a different work.
- **An exact title lookup now matches a title typed from a reference list.**
  Case, whitespace runs, quote and dash styling, Unicode form and a trailing
  full stop all fold, so `--title "Attention is all you need."` resolves into
  `.results` instead of being reported as a near miss of itself. `import
  discover` uses the same folding for its skip decision, so a provider title
  differing only in punctuation no longer imports a duplicate.
- **`items bibcheck` suggests the key you meant.** An unknown citekey carries
  the closest library keys as an advisory `suggestions` array when any is close
  enough to name. Status stays `unknown`: a suggestion is never a resolution.
- **`items duplicates` reports titles that are close but not equal.**
  `--by title` and `--by all` add scored `near_title_groups` requiring review,
  beside the byte-identical exact pass. `duplicates resolve --title` will not
  merge them, and `library health` and `library prisma` ignore them, so
  published screening counts cannot move. `meta.near_title_scan` says whether
  the comparison was complete, so `no_near_matches` cannot be misread as a
  clean library when common words prevented some pairs from being compared.
- **`--group all` fans reads and diagnostics across every library.** One
  invocation resolves the personal library plus every accessible group, runs
  the command per library against its own scoped store and base URL, and merges
  one report with a `library` dimension on every row and finding.
- **`library health --for vault` predicts whether a vault push is
  trustworthy.** The preset composes the three shipped checks that decide a
  note filename — `citekey_missing`, `citekey_conflict`, `missing_citation` —
  so the damage is caught before `vault push` renames or collides notes rather
  than after.
- **The shared `--scope` grammar now reaches `items audit`, `items enrich`,
  `items summarize` and `vault sync`.** One selection vocabulary
  (`collection:`, `tag:`, `item:`, `query:`, `saved-search:`) works across
  them, with a uniform `precondition_unmet` envelope and exit 9 when Zotero is
  closed. The existing per-command flags keep working; a disagreeing
  combination exits 2.

### Changed

- **`collections export`, `searches run`, `searches materialize` and `search`
  now read through the shared local-parity path**, so they work with Zotero
  closed where the data is mirrored. `--format json` is the offline route for
  `collections export`; `bibtex`, `ris` and `csljson` refuse with a
  `live_local_api` precondition, because those bytes come from Zotero's own
  translators and a hand-written `.bib` would emit different citation keys.
  The capability registry's declared preconditions are now checked against
  runtime behaviour by a test, so agents pre-flighting a command are not
  misled in either direction.
- **`capabilities drift` and `tags audit` now emit the shared finding
  envelope**, so every diagnostic in the trust surface has one diff-able,
  fixer-routable shape.
- **The client read cache is invalidated per resource type.** A write clears
  the affected namespace and its declared dependents instead of the whole
  cache, so warm reads survive a write-heavy agent session. Entries carry the
  generation they were written at and a reader rejects an older one, so a file
  surviving an interrupted clear can never be served.

### Fixed

- `search`, `items list --query` and `search --fulltext` no longer return the
  same record more than once. Every write path deleted an item's old search-index
  row by its computed row id, so a row written under a superseded row-id scheme
  was never addressed again: it stayed in the index, kept matching, and every
  reader that joined on it returned that record twice. Found only by running the
  hero command against a real 4906-item library, where 4134 records carried a
  duplicate index document and `search` listed a hit twice. The version-9
  migration deletes the stale rows and reindexes any record whose only document
  was one of them, so no store can present a duplicate; a test pins the row-id
  scheme so changing it again has to be a migration rather than a silent leak.
  Pagination was wrong for the same reason: `--limit` counted rows, so a page
  held fewer distinct records than asked for.
- A near-title suggestion list no longer spends two of its five slots on one
  item. The rank cap now counts distinct items, matching the citekey ranker.
- Library and remote text can no longer forge or recolour zotio's own output.
  A title carrying a tab, a newline or an ANSI escape was printed straight into
  the aligned tables of the advisory blocks and of `items similar`,
  `items related`, `collections gaps`, `reading-list` and the `items bibcheck`
  findings prose, where a newline forged what looked like another row, a tab
  pushed every later value under the wrong header, and an escape reached the
  terminal. All of those now use the sanitize-and-truncate treatment
  `printTable` already applied. JSON output is unchanged, because a consumer
  needs those bytes verbatim.
- A permanent delete of a key the write plane has already purged is reported as
  a no-op naming the recorded purge, instead of a bare `HTTP 404` that gave the
  operator no way to tell a completed delete from a failed one. A key that is
  still live in the mirror with no recorded purge remains a failure, so the
  reported status and the mirror state always agree. `dev/adr/0007` records the
  inverse propagation window this exposed: a key the read plane has and the
  write plane never had.
- `tail --follow=false` no longer prints a banner naming an interval it does not
  use and offering a Ctrl+C for a command that returns immediately.
- A permanent delete is no longer resurrected by the next sync. The delete
  lands on the Web API while sync reads the local desktop plane, which has no
  deletion feed, so a sync inside that lag window re-inserted the item. The
  reap now writes a deletion marker in the same transaction that removes the
  mirror rows; sync drops a read-plane row whose key is marked and retires the
  marker once the read plane stops reporting it. Reasoning is recorded in
  `dev/adr/0007-permanent-delete-tombstones.md`.
- A local `search` no longer creates the mirror it failed to find. It used the
  creating store opener while being certified side-effect-free for fan-out, so
  one `search --group all` left an empty database behind for every library that
  had never been synced. A missing mirror is now an empty answer with a stderr
  notice naming the remedy.
- `--deliver` no longer leaks a file descriptor and a temporary file on
  in-process executions. The spool was cleaned up only in the CLI entrypoint,
  which the MCP server and the workflow runner bypass, so a persistent server
  accumulated both and never delivered the captured output to the requested
  sink. Delivery and cleanup now happen for every execution path, including
  when the command returns an error, and a step that exceeds the output ceiling
  delivers everything it wrote instead of a truncated prefix.
- Command output no longer leaks into the MCP JSON-RPC stream. The `--deliver`
  spool multiplexed onto the process's real stdout rather than the command's
  writer, which under the stdio transport injected library output into the
  protocol stream and emptied the workflow step output feeding
  `${steps.<name>.output}`, `StdinFrom` and the resume checkpoint.
- `items enrich` no longer reports a refused attachment write as applied. The
  linked-url path discarded the batch-write response body, and the Zotero
  endpoint answers HTTP 200 with a `failed` object for per-item rejections, so
  the failure never reached the operator's exit code.
- Analytics no longer report a whitespace-only venue or creator as real.
  SQLite's one-argument `TRIM()` strips only the space character, so a value
  made entirely of a tab or newline survived both guards. The whitespace set is
  now passed explicitly in SQL, where the trimmed value is the grouping key.
- Near-title duplicate groups are reported in a stable order, so a truncated
  report lists the same pairs on every run against unchanged data and a bug
  report against it reproduces.
- Advisory rows and `meta` survive `--select` and `--compact` on
  `items duplicates`; the field selection applies to the report it selects
  from, not to the advisory keys beside it.
- A near-key suggestion list counts distinct citation keys against its cap and
  orders them deterministically, so one key held by three items is one
  suggestion rather than three rows filling the list.
- `items find --title` no longer scores unrelated titles as a match, and no
  longer discards the correct one. Function words are dropped only when both
  titles keep enough informative words, numerals must match exactly, titles
  fold to NFC before tokenising, token pairing is symmetric, and only a title
  that is equal after folding can score `1.00`.
- A connector re-parent no longer issues an HTTP request after its caller has
  cancelled: the route deadline is bound before the duplicate-detection read.
- The legacy `auth_header` slot is cleared in exactly one place.
  `Config.SaveCredential` owns the invariant; two unreachable call-site copies
  are gone.
- Attachment reconciliation now pages every child of the target. Stored and
  linked attachments beyond Zotero's first 25 rows are reused, resumed, or
  rejected on content conflict instead of being duplicated.
- Connector re-parent retries now stop when resume lookup is incomplete or
  ambiguous. The final duplicate check also stops on read failure instead of
  moving a second copy.
- Connector attachment bodies now stream from a verified file with an explicit
  content length. Large files no longer require one allocation as large as the
  attachment, and the file opens before any temporary Zotero parent is created.
- Vault note creation now reconciles a burned write token or lost response by
  paging the parent's child notes on the write plane. Exactly one matching
  managed note is adopted; zero or multiple matches return recovery evidence
  without creating another note.
- Snapshot checkpoints now bind to the normalized read base, library, and
  profile. `--resume` rejects a legacy or foreign checkpoint before any request
  or output append.
- `import discover` now acquires the canonical output lock before reading its
  sources and publishes the private manifest through a temporary file. A busy
  target exits 9, and a failed run preserves the previous manifest.
- A permanent delete now clears the local mirror in one transaction. The live
  row, the trash row, both search-index documents, and both pending-write
  markers are removed together, so no read observes the item gone from the
  library but still in the trash, and a failure part-way no longer leaves the
  trash row behind with no further attempt to remove it. Resurrection by a sync
  that runs before Zotero has synced the delete down is unchanged: a reap still
  leaves no tombstone.

## [0.23.0] — 2026-08-30

### Changed — breaking

The entries below are bug fixes whose whole point is that the previous value
was wrong. They are listed here rather than under Fixed because a scripted
consumer keys on exit codes, result status, and error text, and this repo treats
any change to those as breaking regardless of which value is correct.

- **`vault push` now exits 13 when a managed note was deleted remotely.** It
  previously reported `1 unchanged` and exit 0 for a note that no longer existed
  in Zotero. It now reports `remote_deleted` and exits 13, the standard
  "results incomplete" code, with a `vault resolve --recreate` command naming the
  note. Measured with the release binary against a real library. A caller that
  treated exit 0 as "vault and library agree" was being told the wrong thing; a
  caller that treats non-zero as fatal will now stop on a note that needs
  repair.
- **The MCP item bundle no longer reports a database failure as a missing
  item.** A genuine local-store read error surfaced as
  `item %s not found locally; run sync`, which sent the caller to fix the wrong
  problem. It now returns the read error. A consumer matching that exact string
  to detect an unsynced item still gets it for a genuinely missing row.
- **A connector save that committed before its reply was lost now reports
  `applied`, not `failed`.** Its detail also now includes
  `save_reply_lost: true`, so a consumer that handled the former failure can
  distinguish this recovered success.
- **A re-parent `PATCH` that succeeded before its reply was lost now reports
  `applied`, not a conflict.**
- **A re-parent run that loses the 412 retry race now reports `no_op`, not a
  conflict.** Another run already attached the identical content, and this run
  adds nothing.
- **A refused mutation error now has `code: message` text, not the former bare
  code.** Callers that match stderr must update their expected text. In-process
  callers can now also classify the typed error with `errors.As`.

### Fixed

- **A re-parent run no longer destroys its own copy on the strength of a winner
  that left the target.** The route finds a competing run's attachment by
  reading the target's children, then re-confirms it immediately before trashing
  its own copy. That re-confirmation checked only that the winner was untrashed
  and carried the same hash — never that it was still a child of the target — so
  an attachment another actor re-parented elsewhere in between still passed, and
  the operator's item was left with nothing. Parentage is now re-asserted, and a
  winner that cannot be confirmed on the target aborts the abandon: nothing is
  trashed, both of this run's objects are named, and the run reports a failure
  rather than `applied`. The same applies when the winning attachment is named
  by nobody, which the code treats as a defensive refusal instead of a success.
- **The temporary parent's cleanup now names a note it would orphan.** Zotero
  permits notes beneath a document and does not cascade a trash to children. The
  cleanup guard refuses to trash the temporary parent while a live *attachment*
  remains, because that would strand stored bytes; a note carries none, so
  refusing on one would let any note added to this route's scratch item block
  the route's own cleanup forever. Notes observed during the check are reported
  rather than obeyed. After a confirmed parent trash, the warning names each
  one, gives the parent-restore command, and emits one inspect-first delete
  command per child key. If the trash returns an error, the warning still names
  the observed keys but does not claim the parent was trashed or suggest
  deleting a child: the write may have failed or committed before its response
  was lost. The known temporary-parent key remains another recovery route. The
  read and trash are separate requests, so a note added between them is still
  missed; Zotero offers no transaction that would close that gap.
- **`attachments add --via connector` no longer strands a file when the
  connector's save reply is lost.** Zotero's connector protocol has no endpoint
  that closes a save session, so a reply lost *after* the desktop had already
  committed the attachment was indistinguishable from a save that never landed.
  The route reported a plain failure, which left a live attachment under a live
  temporary parent, and the obvious retry attached the same bytes a second time
  onto the operator's item. A failed save now reconciles before reporting: if
  this run's own nonce-marked temporary parent already holds exactly one live
  attachment child, that child is adopted and the move completes, reported as
  `save_reply_lost`. Reconciliation matches on parentage, never on `md5`,
  because the desktop registers the hash a moment after creating the
  attachment — a hash lookup inside that window reports absence for a file that
  exists, which is the false negative that caused the duplicate. A genuinely
  failed save still returns its original error, and a parent holding more than
  one live child is refused rather than guessed.
- **`attachments add --via connector` no longer loses a race against Zotero's
  own file registration.** The route creates the attachment through the desktop
  connector, and moments later the desktop registers the stored file by writing
  `md5` and `mtime`. That bump invalidated the version the route had resolved
  for its re-parent `PATCH`, so the move failed with a 412 and left the file
  under the temporary parent — recoverable, and reported as such, but the
  attachment did not reach the item the operator named. Measured on a real
  WebDAV library as "expected 15136, found 15137", where 15137 was the
  desktop's own registration of the very file the run had just created.
  A 412 is now retried against a freshly read version, at most twice, and only
  while the attachment is still a child of the temporary parent this run
  created; an attachment already on the target reports success (the `PATCH`
  landed and its reply was lost), and one that has moved anywhere else
  abandons with the original conflict rather than being wrenched back. See
  `dev/field-report-2026-08-30-connector-reparent-live.md`.
- **`attachments add --via connector` no longer orphans its own attachment when
  another run wins the race.** Zotero's server does not cascade a trash to
  children, which is the fact that makes the re-parent safe in the first place,
  and the route was reading it the wrong way round on one path: after losing the
  race it trashed only its temporary parent, leaving its redundant copy live
  beneath a trashed parent, unreachable from the trash and still holding its
  stored bytes. It now trashes the attachment explicitly and first, and
  `trashTemporaryParent` refuses outright while any live child remains, so no
  future caller can reintroduce the same leak. The refusal also covers a parent
  another actor trashed while a child still hung beneath it, which previously
  reported success over exactly that broken state. Cleanup now fails closed
  throughout: a read it cannot complete, including a 404 on a child list, is
  treated as unknown rather than as proof of absence, because the next step is
  destructive.
- **The re-parent retry rechecks attachment and target state before every
  replay.** The reconciliation that checks whether another run already attached
  the same file ran once, before the first `PATCH`. A competing run finishing
  inside the retry window went unnoticed, because the ownership check proves the
  attachment is still this run's, not that the target is still free. The retry
  now re-establishes all three facts before every replay: the attachment is
  still under this run's temporary parent, it has not been trashed by another
  actor's cleanup, and the target has not gained the content. A target check
  that fails is not permission to replay. When the target did gain the content,
  the winning key travels with the error rather than being looked up again, and
  the winner is re-confirmed live immediately before this run destroys its own
  copy. These checks narrow known windows; they do not close them. The target
  check and replay `PATCH` are separate requests, and Zotero offers no
  multi-object transaction.
- **`vault push` no longer reports a deleted Zotero note as synchronised.** The
  batch note-version map was fetched through the cached read path, while the
  single-note read beside it correctly bypassed the cache. Absence from that map
  is how the command decides a managed note was deleted remotely, so a run that
  wrote nothing left the map cached for five minutes and a remote deletion
  inside that window became invisible. Measured on a real library: with the
  note confirmed gone by an independent `404`, the command reported
  `1 unchanged` and exit 0. It now reports `remote_deleted`, names the
  `vault resolve --recreate` command that repairs it, and exits non-zero. The
  same staleness could also send a stale `If-Unmodified-Since-Version`, turning
  a healthy note into a spurious conflict. See
  `dev/field-report-2026-08-30-vault-push-version-cache.md`.
- **A refused mutation now explains itself to callers that read the error.** A
  gate rejection returned only the machine code, so a caller surfacing the error
  rather than rendering the envelope saw `max_changes_exceeded` with no
  remediation, while the actionable message ("planned N change(s), which exceeds
  the cap of M; raise the limit with `--max-changes`") stayed in the envelope.
  The returned error is now the structured gate error itself, so its text
  carries both code and message and callers can classify it with `errors.As`.
- **A missing row in the local mirror is now distinguishable from a failed
  read.** `store.Get` signalled absence with a nil body and no error, so a
  caller that skipped the nil check hit an opaque "unexpected end of JSON
  input" instead, and not-found could not be classified with `errors.Is`. It now
  returns `store.ErrNotFound`, and every caller is migrated. The MCP item-bundle
  consequence is in the breaking section above.
- **The connector re-parent harness cannot report success over a failed
  cleanup.** `dev/reparent-probe.sh` now installs an exit trap, so an interrupt
  after the connector created objects still prints every recorded key; refuses
  to trash the receiver when the attachment trash failed, which is precisely how
  an orphan gets manufactured; verifies each delete against the API; and reports
  INCOMPLETE rather than PASSED when the storage check cannot be tied to this
  run's own file. Developer tooling only, not shipped in the binaries.

## [0.22.1] — 2026-08-30

### Fixed

- **zotio is published to the Official MCP Registry again.** The registry
  rejects a server description longer than 100 characters, and it does so at
  publish time — after the GitHub release, Homebrew, Scoop and WinGet have
  already shipped. The description had been 89 characters since the registry
  integration landed, then grew to 111 in a documentation change, so v0.22.0
  reached every channel except the registry and cannot be republished under its
  own tag. The description is now 94 characters, and its length is asserted both
  in `scripts/gen_server_json.py` and by a `registry-manifest` CI job, so an
  over-long string now fails on push instead of after four channels have
  shipped. **v0.22.0 is absent from the registry permanently; 0.22.1 is the
  first registry version of this line.** Every other channel already carries
  0.22.0, and nothing in the CLI or the MCP surface changed.

## [0.22.0] — 2026-08-30

### Changed — breaking

- **A mutation that hits a conflict now returns the conflict, not exit 13.** A
  failure to record the mutation journal used to overwrite the engine's own
  error, so a real conflict without `--continue-on-error` surfaced as the
  generic "results incomplete" exit code. CI gates and MCP callers that branch
  on exit 13 to mean "partial run" will now see the specific conflict error
  instead. A journal failure degrades only a run the engine already considered
  successful.
- **`searches run` returns `[]` for an empty page.** A working endpoint that
  returned no hits used to produce an "endpoint unavailable" envelope, so a
  caller could not distinguish "ran, 0 hits" from "could not run". Decoders that
  treated the envelope as the empty case must handle an empty array.
- **`items trash --data-source live` no longer unions local mirror rows.** An
  explicit live source returned trashed items the plane never reported. The
  union is now applied only under `--data-source auto`, so an explicit live
  query can return fewer items than before.
- **Sync counts now report rows written, not rows offered.** `UpsertBatch` and
  `UpsertKeyed` counted every row they submitted, but the version-monotonic
  guard writes nothing when it retains a newer row. Reported totals therefore
  drop to the rows that actually landed. Consumers asserting on exact sync
  counts must re-baseline.
- **A connector import that cannot confirm its keys is now a conflict.** It
  previously reported the write as applied with no keys, which was false
  success. Missing or ambiguous read-back is a committed conflict carrying
  title, session, marker, and connector evidence in the journal.
- **`--fetch-pdf` is rejected with `--attach-mode stored`.** The manifest
  already supplies the PDF, so the combination was never meaningful. Scripts
  passing both flags now fail instead of silently preferring one.

### Fixed

- **Connector imports now return permanent parent and attachment keys.** Zotero
  can expose a connector-created item only after its stored PDF finishes
  attaching. zotio previously checked before that attachment and left
  acquisition clients unable to record the successful import. It now adds a
  random fragment to the attachment's provenance URL before the connector
  write, then selects the one recent parent and child carrying both that marker
  and the manifest PDF's registered MD5. The fragment never changes the network
  destination and remains as permanent per-write evidence, so an identical
  concurrent import cannot supply the wrong keys.
- **`vault push` no longer records a baseline claiming content the remote does
  not hold.** A `fallthrough` let a failed retry `PATCH` be reported as
  converged, storing `RemoteHash` from the old remote body next to `SourceHash`
  from the new local one. No later push retried, so the divergence became
  permanent. The converged fast-forward is now reachable only when the live body
  already equals the desired body.
- **Local annotation reads no longer emit every row twice.** The annotation
  joins matched on a bare id, but ids are unique only within a `resource_type`
  and a trashed attachment deliberately stays in both partitions, so every
  annotation beneath one was duplicated. Both aliases are now pinned.
- **`doctor --ensure-live`, `init`, and preflight no longer report a desktop
  that has exited as reachable.** The reachability probe read through the
  five-minute response cache. It now uses the cache-free `ProbeGet`.
- **`attachments add --via connector` no longer hands back an unusable write
  client.** The route installed its own deadline on the caller's client and then
  cancelled it. It now restores the borrowed context.
- **Cancelling a connector create now shortens a wait already in progress.**
  The inter-probe sleep used `context.Background()`, so a cancelled MCP
  `command_run` held its mirrored slot until the sleep expired.
- **Concurrent MCP command output no longer races.** One `boundedCapture`
  receives both stdout and stderr of every mirrored command, and
  `strings.Builder` is not concurrency-safe. The writer is now guarded.
- **The client's base context is no longer a racing plain field.** `SetContext`
  wrote it while every request goroutine read it. It is now an
  `atomic.Pointer`, with a `Context()` accessor so a borrower can restore what
  it found.
- **`agent-context` writes its payload to the command's own writer.** The
  output previously bypassed the cobra writer, so callers that captured the
  command's output saw nothing.
- **`agent-context` no longer advertises a stale generator-era description.**
  The text described behavior the command does not have, including a
  "journaled" claim.

## [0.21.0] — 2026-08-24

### Changed — breaking

- **Local tag reads now preserve Zotero's `(name, type)` identity.** Manual and
  automatic tags with the same text remain separate through sync, filtering,
  collection scoping, and full-text search. Scripts that assumed one result per
  tag name must keep the type or deliberately merge the two rows.
- **Citation health and validation results are more selective.** Conference
  papers and preprints no longer fail `missing_citation` because Zotero does
  not define `publicationTitle` for those types. `items enrich --validate` now
  adds provider-confirmed volume, issue, and page gaps. Existing finding counts
  and `library health --for citation` gate results can change.
- **A cancelled sync now reports every requested resource.** Dequeued, queued,
  and not-yet-enqueued resources each produce one result instead of disappearing
  from the report. The command still returns its cancellation error, but
  consumers will see a complete result array.
- **Multi-route capability records now include `routes`.** Each route declares
  its own write target and preconditions, so a connector route no longer
  inherits an unrelated Web API storage requirement. The top-level fields keep
  describing the default route. Strict JSON decoders must accept the new field.
- **The local store schema advances to version 6.** The first open reindexes
  synced full-text rows from raw JSON to PDF body text, so JSON field names no
  longer match as prose. Older binaries refuse the newer database instead of
  reading it with stale search semantics.
- **The MCP `search` limit is now an integer from 1 through 100.** Larger,
  fractional, and non-finite limits are rejected before a query starts instead
  of allocating the complete result set before output framing.

### Added

- **Citation health now has a complete automated repair path.**
  `items enrich --missing-citation` fills only missing creators, title, date,
  venue, volume, issue, and page fields that the stored item type supports and
  CrossRef supplies. Items without a DOI are skipped with a specific next step.
  Health, audit, and bibliography checks now recommend this command.
- **Bibliography exports now cover CSL-JSON, BibTeX, BibLaTeX, and RIS.**
  `items bibliography` exports any shared scope in these machine-readable
  formats. CSL-JSON uses unique Better BibTeX citation keys.
  `collections export` now writes one BibTeX, RIS, or CSL-JSON artifact across
  the selected collection and its subcollections.
- **PDF full-text search now returns the source item.** `search --fulltext`
  searches only the synced PDF body and returns each matching parent item key,
  attachment key, title, and a UTF-8-safe snippet capped at 4096 bytes. It
  excludes orphaned attachments and trashed parents. The MCP `search` tool
  exposes the same mode through its `fulltext` argument.
- **Library statistics can show item intake by month or year.**
  `library stats --added-by month|year` groups top-level citeable items by a
  valid Zotero `dateAdded` value. It ignores malformed dates. The result does
  not create snapshots or retain history.
- **Local item lookup now accepts URLs, OpenAlex work IDs, and exact titles.**
  `items find --url`, `--openalex`, and `--title` normalize their inputs and
  return the existing item result shape. URL matching ignores host case,
  fragments, and a trailing slash. Title matching ignores case and surrounding
  whitespace. OpenAlex matching accepts work IDs and `openalex.org` work URLs.
- **Offline tag reads now honor the full tag filter set.** Exact-name,
  contains, prefix, collection, and tag-type filters work against the synced
  mirror without requiring the live Zotero API.
- **Agents can discover keyless connector create routes.** Capability data now
  advertises connector-backed item creation when the live desktop can perform
  the write without a Web API key.

### Fixed

- **Top-level syncs no longer delete child rows.** An `items-top` refresh keeps
  attachments, notes, and annotations. A `collections-top` refresh keeps nested
  collections. Incremental local sync also advances its cursor from page
  versions when Zotero omits the version response header.
- **Store version guards and missing-row sweeps now use one atomic contract.**
  Nested `data.version` values participate in monotonic write checks and
  version resets. Missing-row detection and deletion now run under one writer
  lock and one transaction.
- **`auth logout` removes credentials under agentcookie management.** The
  command no longer reports success while leaving an older
  `credentials.toml` API key on disk.
- **Cancelled MCP mirror callers no longer leave two goroutines each.**
  Waiting for the single mirrored-command slot now stops directly on context
  cancellation.
- **Exact identifier lookup now keeps normalization and matching aligned.**
  DOI URLs match bare stored DOIs and vice versa. arXiv URLs require an
  `arxiv.org` host and a complete identifier. `arXiv:<id>`, `PMID:<id>`, and
  `Citation Key:<key>` accept Zotero's no-space Extra syntax without weakening
  token boundaries.
- **Quiet CSL-JSON bibliography failures stay quiet.** A missing or conflicting
  citation key still returns the precondition error, but `--quiet` no longer
  writes its failure envelope to stdout.
- **Release packages now carry complete third-party terms.** The generated
  notice file includes every shipped license, notice, patent grant, SQLite
  term, and Go standard-library license across all six release targets. The
  file ships in archives, system packages, MCP bundles, and the container.

## [0.20.1] — 2026-08-23

### Fixed

- **A connector create no longer reports an empty key for a write that
  succeeded.** `items create --via connector`, and every command that routes
  through it, recovered the new item's key with a single `/items/top` lookup.
  Zotero's `saveItems` has already committed by then, so the item exists — a
  miss means it has not surfaced in that list yet, and the one-shot lookup
  reported no key for a create that worked. A consumer that reads an empty key
  as a failed apply then re-derives the write and creates the item twice; papio
  reported exactly that duplicate risk. The recovery now polls within a bounded
  window. Ambiguity is deliberately not retried: more than one match will not
  resolve itself, so the refusal to guess is returned on the first lookup.

## [0.20.0] — 2026-08-23

### Added

- **`attachments add --via connector` attaches a file to an item that already
  exists, without using Zotero's cloud storage.** A Web API stored upload always
  lands in Zotero's own cloud storage and is billed to that plan, so it is
  refused when the desktop keeps files elsewhere — a personal WebDAV server, or
  file syncing turned off. Zotero's connector cannot address an item that
  already exists, so until now there was no route at all: the only remedies were
  attaching by hand in Zotero desktop, or a linked file that never syncs.

  The new route creates a temporary parent and the file in one connector
  session, so the bytes go through the running desktop into whatever file store
  it actually uses; moves the attachment onto your item with a single
  `PATCH {"parentItem": …}` guarded by `If-Unmodified-Since-Version`; then
  trashes the temporary parent. Moving it relocates no bytes, because every
  storage name — the local directory, the upload zip, and both WebDAV remote
  names — derives from the attachment's own key rather than its parent's.

  The route is **opt-in**. `--via auto` still refuses on such a library, so no
  existing caller changes behaviour; the refusal now names `--via connector` as
  its first remediation. It is retry-safe: an identical file no-ops against the
  target by content hash, creating nothing. It refuses rather than guessing when
  the temporary parent holds more than one attachment, and it never trashes that
  parent unless the file has already left it, so a failure is recoverable by
  hand from the keys it reports. Requires Zotero desktop running.

  Every fact this rests on was measured against a real WebDAV-backed library
  before the route was written, and the route itself was then smoke-tested on
  scratch items: see `dev/field-report-2026-08-22-papio-round2.md`.

### Fixed

- **A staged filename's DOI is no longer truncated at a parenthesis.** Tools
  that stage papers by identifier percent-encode the name, because a filename
  cannot contain `/`. Only `%2F` was decoded, so a surviving `%28` ended the
  DOI match early: `10.47205%2Fjdss.2023%284-ii%2934.pdf` was looked up as
  `10.47205/jdss.2023` and 404ed at both registries, while the full DOI
  answers 200 with its record. Parentheses are legal in a DOI suffix. Staged
  filenames are now fully percent-decoded, falling back to the previous `%2F`
  handling when the name contains an invalid escape and so was never encoded.
  A trailing `)` that has a matching `(` is also kept now: the trim that
  removes prose brackets from `(see 10.1000/foo)` used to turn
  `10.1000/ends(x)` into the unbalanced `10.1000/ends(x`. Reported by papio;
  verified live against CrossRef on 2026-08-22.
- **An arXiv ID in a staged filename now resolves.** `arxiv-2301.08745.pdf`
  produced no identifier, because filename extraction looked for DOIs only and
  the existing arXiv patterns require `arxiv.org/abs/` or a literal `arxiv:`.
  Names like `arxiv-<id>`, `arXiv_<id>` and `arxiv:<id>` now yield the paper's
  DataCite self-DOI, `10.48550/arXiv.<id>`, so DataCite resolution and the
  arXiv field mapping handle it with no second resolution path. The `arxiv`
  token is required: a bare `2301.08745.pdf` still yields nothing rather than
  an invented identifier, and an explicit DOI in the name still wins.
- **An unresolved import entry now says why it is unresolved.** A PDF with no
  extractable identifier became `status: unresolved` with an empty note, which
  reads as a missing registry record rather than a failed extraction. The note
  that existed was unreachable — it sat under the `create` action, which is
  only assigned once a DOI has been found. Such entries now name the failure
  and the next step: `import apply` hands them to Zotero's PDF recognizer.

- **DOI import resolves DataCite DOIs, not just CrossRef ones.** Every
  `10.48550/arXiv.*` DOI was marked `unresolved` with
  `fetching CrossRef metadata: HTTP 404: Resource not found`, because that
  prefix is registered with DataCite and a CrossRef-only lookup can never
  resolve it. The DOI was well-formed, registered, and resolvable — only the
  registry was wrong — and the manifest entry blocked the import with no
  consumer-side workaround. `import resolve`, `import doi`, `import discover`
  and `import scan --resolve` now ask CrossRef first and fall back to DataCite
  when CrossRef reports no such record, which also covers Zenodo, Dryad,
  figshare and other DataCite registrants. A CrossRef timeout or 5xx is *not*
  treated as "no record": retrying at a registry that does not own the DOI
  would turn a truthful transient error into a misleading permanent one. When
  both registries miss, the error names both attempts, because the
  single-registry message is what sent a downstream consumer hunting for a
  malformed DOI. arXiv self-DOIs land on the same `archiveID`/`repository`/
  `extra` fields as an arXiv-ID import, so the same paper imported either way
  produces the same item. Reported by papio; verified live against both
  registries on 2026-08-22.

- **`--compact`, and therefore `--agent`, no longer empties rows it does not
  recognise.** `compactFields` keeps an allow-list of item-ish field names, so a
  hand-written report row sharing none of them was reduced to `{}`. Measured
  live: `zotio --agent journal list` answered ten empty objects and the entire
  audit trail was gone, on the documented agent path. A row the allow-list
  matches nothing in is not a Zotero item record, so compaction now strips
  nothing rather than everything — the same reasoning as the existing nested
  envelope branch, which was added for this failure mode but only covered rows
  whose fields are nested under `data`. Rows the allow-list does recognise are
  still compacted, so `collections list`, `searches list` and `tags list` keep
  dropping `links`/`meta`/`version`/`library` as before.

### Changed — breaking

- **Four local-mirror reads now answer the provenance envelope instead of a
  bare JSON array.** `items missing-pdf`, `items stale`, `items unfiled` and
  `items venues` return `{"meta": …, "results": […]}` under `--json`/`--agent`,
  like every other record read, and honour `--select`/`--compact` inside it.
  They were the last record reads left behind by the envelope rollout that
  migrated `items find`, so a jq pipeline written against one read command
  broke on these four. The cost was measured downstream: a consumer decoded
  `items find` into a slice, that command gained the envelope, the decode
  failed on every lookup, and a neighbouring command still decoding fine as a
  bare array is what made a decode bug look impossible.
  **Migration:** read `.results[]` instead of `.[]`. Consumers that must
  tolerate both can branch on the top-level type.
- **analytics answers the provenance envelope in every mode instead of three
  different JSON shapes.** Every invocation now returns `{"meta": …, "results":
  […]}` where `results` is always an array of rows each carrying a `count` —
  the same envelope every other read command uses. `--group-by` was a bare
  array, `--type X` was a bare object, and the no-flag mode was a map whose
  keys carried the data (`{"items": 1}`), which could not be sorted, filtered,
  or fed to `--select` or `--csv` because the data lived in key names rather
  than row fields. It is now one `{"resource_type", "count"}` row per mirrored
  resource kind, sorted by count descending then `resource_type` ascending;
  `--group-by` rows remain `{"value", "count"}` sorted by count descending
  then `value` ascending with `--limit` applied, and `--type` remains a
  single `{"resource_type", "count"}` row. `--plain`, `--csv`, `--select`, and
  `--compact` were silently ignored, and a piped invocation with no format flag
  returned a human tab table instead of JSON; all now behave as they do on
  every other read command, including `filterFields`/`compactFields` inside the
  envelope and JSON-by-default when piped. `compactFields` is an allow-list, so
  the two new row fields had to be added to it: without that, `--compact` — and
  therefore `--agent`, the documented agent path — dropped `resource_type` and
  `value` and left every row a bare `{"count": N}` with the grouping key gone.
  Found by running the built binary against a real mirror, after the migration
  passed every unit test. `meta.group_by` is new and names the
  grouping field in `--group-by` mode, so a consumer receiving `{value, count}`
  rows knows whether `value` is a year, tag, or creator without re-reading its
  own command line. The no-flag human table previously iterated a Go map, so
  its row order was nondeterministic between runs; it is now sorted.
  **Migration:** `.[]` becomes `.results[]`, and `.items` becomes
  `.results[] | select(.resource_type=="items") | .count` — the second is the
  disruptive one, because a map lookup has no counterpart once the data moves
  out of the keys and into rows. Consumers that must tolerate both shapes can
  branch on whether the top-level JSON has a `results` array.

### Documentation

- **The `--via connector` route is now documented as unsafe to drive in a tight
  loop.** `import apply`, `import pdf` and `items create` carry the warning in
  their help text: the route hands work to the running Zotero desktop, which
  surfaces its own progress UI that zotio cannot dismiss, and no connector
  endpoint closes or completes a save session. Prefer one invocation carrying
  many records — `import file --via connector` and `items create` already share
  a single connector session, while `import apply` opens one per manifest
  entry. The warning also states that `--rate-limit` governs only Web API
  requests and does not pace connector calls, which was silently true before.
  Prompted by an operator observation on 2026-08-22, where roughly 78
  consecutive one-per-item invocations left Zotero desktop unresponsive with
  progress windows accumulating. No mechanism for the window accumulation has
  been proven, and the warning claims none; see
  `dev/field-report-2026-08-22-papio.md` finding 3 for the evidence, the two
  ruled-out theories, and the two remaining leads.

## [0.19.0] — 2026-08-18

One defect, found by running zotio against a Zotero desktop configured to keep
attachment files on a personal WebDAV server: every stored attachment upload
went into Zotero's own cloud storage instead, silently, because the Web API
file-upload protocol has no other destination and Zotero's file store is a
client-side setting the API never reports.

The obvious repair — route the bytes through the desktop connector — turns out
to be impossible for an item that already exists, and that was established
empirically rather than assumed: `POST /connector/saveAttachment` resolves
`parentItemID` only through its own save session, so a real library key answers
`500` on a live session and `400 SESSION_NOT_FOUND` otherwise. So the honest
behaviour is a refusal, and the one route that does reach a WebDAV store —
creating item and file inside a single connector session — had to be repaired
to make the refusal actionable.

### Changed — breaking

- **A stored attachment upload is refused when Zotero desktop keeps files
  somewhere else.** `attachments add --mode stored` and `import apply
  --attach-mode stored` exit 9 with a `precondition_unmet` envelope
  (`zotero_file_storage`) naming the hazard that was detected and the routes
  that do reach the configured store. Where the destination could not be
  established at all — an unreadable profile, or a storage protocol this
  version does not model — the envelope says exactly that instead of naming a
  store it never read. Previously the bytes went to Zotero's cloud storage and
  were billed to that plan with no warning.
  A stored upload discovered mid-run — `import pdf
  --on-duplicate attach` classifies duplicates while applying — is stopped by
  the same guard at the upload itself, but reports as a failed operation rather
  than exit 9. Absence of Zotero altogether stays permissive, so machines with
  no desktop are unaffected; a profile that exists but cannot be read or
  understood is refused, because inability to evaluate evidence that
  demonstrably exists is not evidence of its absence. Group *storage mode* is
  unaffected — Zotero always uses its own storage for groups — but a group
  upload is still refused when group file syncing is switched off.
  **Migration:** attach in Zotero desktop, use `import apply --attach-mode
  stored --via connector` for new items, or pass `--allow-zotero-cloud`.

### Added

- **`--allow-zotero-cloud`** uploads into Zotero's cloud storage anyway. Root
  persistent flag, mirroring `--allow-destructive`, and exposed on the MCP
  surface in the same write-gating set so an agent can act on the refusal's
  own remediation.
- **`doctor` reports `file_storage:`** — what the discovered `prefs.js`
  currently indicates about where Zotero keeps attachment files for the
  targeted library, whether uploads are consequently refused, and what to do
  about it, including the contributing profile paths and any it could not read.
  Reported as unknown when no Zotero profile is found — which allows uploads —
  and also when the protocol is one zotio does not model, which does *not*:
  a destination that cannot be established is refused like any other.

### Fixed

- **`import apply --attach-mode stored --via connector` no longer fails on a
  PDF with no source URL.** Zotero's `Attachments.importFromNetworkStream`
  rejects an empty `url`, which the connector reported as a bare `500` *after*
  committing the parent, leaving an item with no attachment and no reason —
  precisely the case for a locally scanned paper. The file's own `file://` URI
  is now used as provenance. `connector.SaveAttachment` rejects an empty source
  URL up front so the failure is named rather than opaque.
- **`localFileURL` builds a real file URI.** It concatenated `"file://"` with
  the path, so spaces, `#`, `?`, `%` and non-ASCII went unescaped (a `#` in a
  filename truncated the URL at the fragment) and a Windows drive letter parsed
  as an authority. Now constructed with `net/url`, yielding `file:///C:/...`
  and RFC 8089 UNC form. Affects `import pdf` as well.
- **`doctor` no longer claims the connector offers stored attachments
  generally.** It cannot attach to an already-existing item, and the text said
  otherwise.
- **Precondition failures now show their remediation without `--json`.** Every
  `precondition_unmet` carries a list of concrete next steps, but
  `writePreconditionUnmetEnvelope` returned early unless JSON was requested, so
  the terminal told operators they were blocked and never how to proceed. The
  human error now renders as the failure, a blank line, then a `What to do
  instead:` list. JSON output is unchanged: the envelope already carries the
  list in a parseable field, so the error there stays a single line for logs.
  Affects every precondition, not just the storage guard.
- **Errors printed twice.** The root command silenced Cobra's usage output but
  not its error output, so `main` and Cobra each printed the same message.
  Cobra's is now silenced; `main` is the only writer.
- **The storage refusal blamed the wrong thing when Zotero was closed.** It
  always said the connector cannot attach to an item that already exists —
  true for `attachments add`, but wrong for a create that fell back to the Web
  route because the desktop was unreachable, where the fix is simply to start
  Zotero. The refusal now names the actual obstacle: an unaddressable existing
  item, a desktop that is not running, a non-local `base_url`, a group write,
  or an explicit `--via web`. The apply-time backstop serves callers on both
  sides of that split and so makes no claim either way.
- **A profile that could not be READ was treated as no profile at all**, so an
  oversized, permission-denied, non-regular, wrongly-encoded, or explicitly
  pinned-but-missing `prefs.js` silently authorised the very upload this guard
  exists to refuse. `zoteroprefs.Load` had always documented that as operator
  error; the guard disagreed with it. Inability to evaluate evidence that
  demonstrably exists is now a refusal, with `--allow-zotero-cloud` still
  releasing it. Absence of Zotero altogether stays permissive.
- **Unreadable sibling profiles vanished from the reading.** `loadAcross`
  returned a clean representative whenever any one profile parsed, so a
  WebDAV profile with a corrupt `prefs.js` was invisible next to a readable
  cloud one. Unreadability is now a counted hazard, surfaced by
  `AnyUnreadableProfile`, and reported by `doctor`.
- **The refusal reconstructed its own routing by probing a second time**, so it
  reported what was true at the probe rather than at the decision. An automatic
  fallback whose desktop finished starting was reported as the operator forcing
  `--via web`, and `--via web` with Zotero closed was answered with "start
  Zotero and run this again", which fixes nothing. The route now carries the
  cause recorded when it was chosen.
- **Every connector failure was reported as "Zotero is not running."** A
  cancelled context, a deadline, and an HTTP error all say something else;
  two of the three were false. Failures are now classified.
- **Group scope matched `/groups/` anywhere in the path.** A reverse-proxy or
  deployment base such as `/proxy/groups/tenant/v1` was classified as a group,
  which skips the personal-WebDAV refusal entirely. The library prefix is now
  anchored to the final two path segments, as its contract always claimed.
- **One WebDAV-shaped remediation was attached to every refusal**, telling
  group callers to use a connector that has no group parameter, and telling
  sync-disabled callers that Zotero would sync the bytes. Remediation is now
  chosen from the reason.
- **A group refusal said the upload consumes "the account's storage plan".**
  Zotero bills group files to the group owner's quota.
- **`doctor` printed the representative profile's sync flag while refusing on
  the union**, so it could show an enabled library and refuse it in the same
  line. Both now read the same evidence.
- **`doctor`'s human output dropped `file_storage_hint` and
  `file_storage_profile`** — the actionable half was `--json`-only, the same
  defect fixed above for preconditions.
- **The apply-time backstop re-used preflight's snapshot**, so a desktop
  reconfigured mid-invocation was judged by a stale reading. It now takes one
  fresh reading at the planning/mutation boundary.
- **`prefs.js` parsing accepted a truncated prefix of a string expression**
  (`"zotero" + "-future"` read as `zotero`, positive evidence of cloud) and
  **turned a type mismatch into a positive hazard** (a quoted string in a
  boolean slot became `false`, manufacturing a syncing-disabled refusal). A
  present-but-malformed known key is now indeterminate rather than either a
  confident default or a fabricated negative. UTF-16 is rejected instead of
  read as an empty preference set, and the per-line scanner cap no longer
  fails a file well under the whole-file limit.
- **Profile discovery missed real installations.** The Linux no-INI fallback
  scanned `<root>/Profiles`, but Zotero puts Linux profiles directly under
  `~/.zotero/zotero`; a stale `profiles.ini` entry suppressed the directory
  fallback entirely, hiding a live unlisted profile; and Snap and Flatpak
  layouts had no candidates. All three are fixed.
- **A refusal did not say whose configuration produced it.** Profile evidence is
  machine-wide and cannot be bound to the Zotero account a command targets
  (`dev/adr/0006-unbound-profile-evidence.md`), so a profile belonging to a
  different account can refuse a correct upload. Refusals now name the profile
  directories the evidence came from — or, where a profile could not be read,
  the paths that could not be read — alongside the `ZOTERO_PROFILE_DIR` pin,
  making that case recognisable instead of inexplicable. Preconditions can now
  resolve remediation from the failure rather than from a static
  per-precondition list.
- **A refusal could name a profile that contradicted it.** Hazards were unioned
  across profiles as plain booleans, then reported against the risk-ranked
  representative — but `riskRank` orders storage *modes* only, so a
  syncing-off or unrecognised-protocol hazard is routinely carried by a
  profile that lost the ranking. "File syncing is off" could name a profile
  with file syncing on, sending the operator to check the one file guaranteed
  to disagree. Hazards are now attributed to the profiles that evidenced them,
  and every contributor is named. `doctor` reports the contributing profiles
  and the paths of any unreadable ones.
- **A stored create that committed a parent and then failed to attach its file
  reported nothing usable.** The connector route returned no evidence at all,
  and the Web route returned a bare key map that the human renderer printed as
  a Go map literal. Both now report the route, the created item's identifying
  evidence, and a deterministic next step. This is evidence only: the mutation
  model stays non-transactional and nothing is rolled back.
- **A mistyped subcommand printed help and exited `0`.** `zotio items
  empty-trash` — a command that does not exist — reported success having
  mutated nothing, and so did any unknown subcommand under a grouping command
  (`items`, `tags`, `collections`, …); only root-level typos exited non-zero.
  For the scripted and agent consumers this CLI is built for, that is a
  silently skipped operation indistinguishable from a completed one. Unknown
  subcommands now exit `2` with the conventional usage error and a
  "Did you mean this?" suggestion. Groups invoked bare still print help and
  exit `0`. Found while smoke-testing this release against a live library.

### Security

- **A WebDAV password containing `/`, `?` or `#` could reach doctor output and
  the refusal envelope.** `WebDAVHost` truncated at the first path delimiter
  before stripping userinfo, so the `@` was discarded along with the host and
  the credential prefix was returned as the hostname. Userinfo is now stripped
  first, and non-printable characters decoded from prefs.js are dropped so a
  crafted value cannot rewrite the terminal line it is reported on.

### Documentation

- `AGENTS.md` and `dev/zotero-api-coverage.md` record both connector
  invariants — session-local `parentItemID`, and the mandatory non-empty `url`
  — with the evidence and dates behind them. The guard is documented as
  best-effort rather than fail-closed: `prefs.js` is flushed lazily and can lag
  the running application in either direction, and Zotero's `-P` switch means
  the default profile may not be the running one.

## [0.18.0] — 2026-08-17

Four consecutive audit passes over one body of work, plus the export-durability
repair they exposed. No new commands: this release is entirely about paths that
reported success while losing data — a failed export destroying the export it
was replacing, two writers to one file silently overwriting each other, writes
dispatching an unguarded precondition, pagination stopping early and reporting a
complete result, and read-only commands writing. Every fix carries a negative
control: the bug reinstated, the test observed to fail, the code restored.

Breaking for scripted and agent consumers, so pre-1.0 it ships as a minor with
no major-version signal. papio's minimum-zotio floor is unchanged (0.13.0); its
`items tags add --automatic` path is affected only by the fail-closed
precondition below.

### Changed — breaking

Every item here changes an exit code, a JSON value, or a command's observable
behaviour.

- **A file-producing export refuses an output path that is not a regular file.**
  `--output` on a symlink previously wrote through to its referent; publishing by
  rename would instead replace the link, and resolving it first would widen a
  time-of-check/time-of-use window across the whole export. Directories, FIFOs,
  sockets and devices are covered by the same refusal. **Migration:** pass the
  resolved path.
- **`export`, `collections export` and `annotations export` exit 9 when another
  zotio writer holds the target.** They previously took no lock at all, so two
  runs to one file raced. The check happens before the first API request.
  `export snapshot`, `collections bundle` and the `vault` writers already
  behaved this way. **Migration:** retry after the active writer exits.
- **`--deliver=file` can now be skipped.** A busy target makes delivery warn on
  stderr and leave the artifact alone; the command's exit code is unchanged,
  matching delivery's existing warn-only contract. **Migration:** verify the
  delivered file, not just the exit code.
- **A `<output>.lock` sibling is left next to every published artifact.**
  `export snapshot` used to delete its own; with the key now shared across
  commands, unlinking it can split the lock namespace. Pre-existing content at
  that path is never truncated. **Migration:** exclude `*.lock` when globbing an
  output directory.
- **`collections export` fails instead of truncating** when the server ignores
  `start`. The CSL-JSON walk `break`ed and the subcollection walk returned its
  partial key list, both exiting 0 with a complete-looking artifact. **Migration:**
  a run that previously "succeeded" with partial output now reports the
  pagination error the text path already used.
- **Writes fail closed when the write plane's version cannot be resolved.**
  `items enrich`, `items preprint-check --fix`, `items tags`, `items move`,
  `items duplicates resolve`, `searches materialize` and `journal undo`
  previously dispatched an unguarded PATCH, or sent a local-plane version as a
  Web API precondition. **Migration:** a write that formerly went through
  unguarded now fails with a stated reason; resolve the key/route it names.
- **`searches run` reports the result as unavailable** instead of falling back to
  a query whose filter parameter the plane may ignore — which answered with the
  entire unfiltered library. **Migration:** treat unavailable as unavailable; do
  not read the previous output as a saved-search result.
- **`library health --verify-files` skips with an unmet precondition** under a
  Web API configuration, instead of checking every attachment through a
  local-only endpoint and reporting them all broken.
- **`items find --pmid`, `--citekey` and `--arxiv` no longer prefix-match.**
  `smith2023` matched `smith2023a` and PMID `123` matched `12345`. **Migration:**
  result sets shrink to exact token matches.
- **`items venues` reports different years and item types.** Years are parsed
  rather than substring-sliced (so `April 2023` and `n.d.` no longer yield `Apri`
  and a year), undatable rows are excluded, and the type is the venue's most
  common rather than an arbitrary row.
- **Over-limit imports fail instead of truncating.** A manifest over 64 MiB and a
  translator page over 4 MiB were silently cut short and reported success. The
  limits themselves are unchanged.
- **PDF-coverage percentages change.** `library stats` and `collections stats`
  counted attachment rows against a denominator of parent items, so coverage
  could exceed 100%. Both now count distinct parents.
- **`items trash` returns different pages.** Mirror rows were appended after
  pagination and unsorted, and the live side fetched one unpaginated page (25
  results from the Web API).
- **Connector creates and file imports report different JSON.** A create whose
  collection filing failed was reported as failed with no key; it is now reported
  committed, with its key, and the filing failure named as a follow-up. File
  imports report what Zotero actually imported rather than the parsed-record
  count.
- **`items annotations --color <name>` now matches rows.** Every documented
  colour name returned zero rows, because the name was compared against the
  stored hex.
- **`items summarize --max-chars` counts characters, not bytes.** A CJK summary
  was cut to roughly a third of the requested length, so non-Latin summaries get
  longer.
- **`tail` writes events to the command's output stream**, not process stdout, so
  redirected output receives them. Where the API does not implement `/deleted` —
  which the Zotero local API does not — the feed advances and says so once,
  instead of replaying the library on every poll.
- **Read-only commands no longer write.** `doctor`, `analytics`, `workflow
  status` and `items bibliography` no longer take the writer lock or persist
  state, and `agent-context` no longer creates `~/.zotio` as a side effect.
  **Migration:** if you relied on `agent-context` creating that directory, run
  `zotio init` or any writer first.
- **`workflow status` and `analytics` exit 0 on a fresh install**, reporting that
  nothing is archived instead of failing with a store-open error.

### Fixed

**A failed export no longer destroys the export it was replacing.** Every
file-producing export truncated its target before fetching anything, so any
failure mid-run published the wreckage. Measured on a 4,624-item library:
`zotio export items --output x.jsonl` against an unreachable API turned an
11,299,615-byte artifact into 0 bytes, and `zotio collections export NOSUCHKEY
--output refs.bib` exited non-zero after leaving 1,086 complete, valid
`@article` entries on disk — syntactically perfect, silently incomplete, and
indistinguishable downstream from a real bibliography. Neither needed any
concurrency to reproduce.

Exports now publish atomically: output is streamed into a temporary file in the
target's own directory and renamed over the target only on success, so a failure
leaves the previous artifact byte-for-byte intact and creates nothing at all when
there was no previous artifact. A reader can no longer observe a half-written
export. The contract is same-directory replacement using the host filesystem's
rename semantics — process-failure publication safety, not power-loss
durability; nothing is fsynced, because an export is a regenerable projection.

Two behaviour changes fall out of publishing by rename, both deliberate:

- An existing output path that is **not a regular file is now refused** with an
  actionable error instead of being written through. Previously `--output` on a
  symlink wrote to its referent; renaming would instead have replaced the user's
  link with a file, and resolving the link first would have widened a
  time-of-check/time-of-use window from a single `open` to the whole export.
  Refusing is the only option that is both safe and honest. This also covers
  directories, FIFOs, sockets and devices, which these paths already failed on.
- `annotations export --output` **preserves an existing file's permissions**.
  It used `os.WriteFile`, which leaves an existing mode alone, so normalising to
  `0600` would have silently tightened a mode the user chose. `export` and
  `collections export` still publish `0600`, matching the mode they already
  forced.

Streaming to stdout is unchanged, including its flush-on-failure behaviour: a
pipe consumer has already been handed every byte generated before the failure,
and `collections export` still writes stdout unbuffered so a broken pipe is
detected promptly rather than after another page is fetched.

**`collections export` no longer publishes a silently truncated export when the
server ignores pagination.** The three walks disagreed: the text path failed
loudly on a repeated page, while the CSL-JSON path `break`ed and the
subcollection path returned its partial key list — both reporting success. A
server that ignores `start` therefore produced a complete-looking JSON array
holding only the first page, or an export missing whole subtrees. Both now fail
with the same pagination error the text path already used. This had to land
alongside atomic publication, which would otherwise have faithfully committed the
truncated result.

**Two exports to the same file no longer race, and the writer lock no longer
releases itself early.** `export snapshot --output F` coordinated on `F`, a plain
`export --output F` took no lock at all, and `--deliver=file:F` was exempt from
both — three writers to one named file under three different policies. Atomic
publication (above) stopped either writer from being observed torn, but two
writers still silently overwrote each other's complete artifact. Every command
that names an output path now derives its lock through one helper, so the same
named target always yields the same lock identity, including through symlinked
ancestors: `export`, `collections export`, `annotations export`, `export
snapshot`, `collections bundle`, and the `vault` writers. A busy target fails
fast with exit 9 before the first API request, so a collision costs no traffic.
`--deliver=file` joins the same namespace but stays secondary: a busy target
skips the delivery with a warning and leaves the command's exit code alone,
because the command's real work already succeeded.

Repairing the lock machinery had to come first. `withPathWriterLock` could not
hold two locks: re-entering a path the same command already held deferred a
release of the **outer** ownership, so the outer transaction ran on to
publication with its lock already gone; reuse only ever inspected the innermost
lock, so an installation writer that nested an output lock could not re-enter its
own installation lock; and the installation wrapper identified its handoff by
owning command alone, so it would have released an output-scope lock the same
command acquired. All three were latent — every call site took exactly one path
lock — and all three would have become live the moment exports started locking.

`export snapshot` no longer deletes its lock file on success. Now that several
commands share that path, unlinking it can drop an inode a live acquirer already
holds and let a third writer lock a fresh inode under the same name, splitting
one namespace into two "locked" writers. Acquisition also never truncates or
rewrites a pre-existing `<target>.lock`: the sibling lives in the user's output
directory, so its bytes are not zotio's to destroy. The visible cost is a
retained `<target>.lock` next to each published artifact, which was already
documented as harmless — it is not evidence of an active writer.

ADR-0005 is rewritten around the four axes these bugs kept collapsing:
derivation dependency (does a stale load corrupt the next publication?),
coordination scope and key, collision policy as a property of the scope rather
than of each writer, and publication mechanism.

A fourth pass over the same body of work, this one from findings a weak model
produced against a tree that was being rewritten underneath it. Of 48 findings,
16 were noise — false positives, duplicates, or already fixed — and validating
them individually mattered more than fixing them: three of the surviving fixes
had to be reverted because they inverted deliberate contracts, each one caught
by an existing test whose *name* stated the behavior being removed.

Preceded by three earlier passes: 24 findings from a static audit, then 14
defects that seven reviewers found in those fixes, then two pre-existing issues
those reviewers flagged as out of scope. Every fix carries a negative control —
the bug reinstated, the test observed to fail, the code restored — because the
first pass shipped three tests that could not fail, one of which copied the
production SQL it was meant to check.

- **`items annotations --color` matched nothing for every documented value.**
  The flag's own help lists colour names (`yellow`, `red`, `green`, …) but the
  filter compared that name against the stored hex, so `--color yellow` returned
  zero rows while `--color '#ffd400'` returned 456 on the same library. A
  name-aware helper already existed and simply was not called.
- **An unresolvable Web API write route was reported as a version conflict.**
  With hybrid routing configured and no cached user ID, a failure to resolve the
  write base was discarded at three separate sites, and the write then fell
  through to a path that reported `status: conflict` with the server's opaque
  `Zotero-Server-ID not provided` — sending users to look for a concurrent edit
  when the real cause was, for example, an expired key. The resolver error is
  now retained and surfaced: `could not resolve Zotero Web API write route:
  resolving Zotero user ID: keys/current returned HTTP 403`. The deliberate
  non-latching of a failed resolution is unchanged, so the next write still
  retries.
- **`items update` sent a precondition read before the plan was applied.** The
  version was fetched outside `Apply` and frozen, and a 412/428 rejection was
  reported as a generic failure rather than a conflict. It now resolves the
  precondition on the write plane at apply time through the shared guard.
- **Local reads failed hard under WAL contention.** `QueryItems`, `QueryTrash`,
  and `QuerySimilarityCandidates` bypassed the BUSY-retry helper their siblings
  used, so an ordinary read could fail while a writer held the database. They
  now retry within the bounded window, and the retry honours the caller's
  context, so Ctrl-C and MCP cancellation abort a contended read promptly
  instead of waiting out the lock timeout.
- **MCP command execution ignored cancellation.** `command_search` and
  `command_run` blocked on the in-process serialization mutex without watching
  the caller's context, so a cancelled request still queued behind a long
  `sync`. Acquisition is now cancellable and the mutex is never left wedged.
- **`items find` over-matched identifier prefixes.** `--pmid`, `--citekey`, and
  `--arxiv` search the freeform `Extra` field with a trailing wildcard, so
  `smith2023` also matched `smith2023a` and PMID `123` matched `12345`. Since
  these lookups resolve item identity, a false match could send automation at
  the wrong item. Candidates are still found with `LIKE`, then filtered on an
  exact token boundary.
- **`items venues` reported garbage years and a nondeterministic item type.**
  Min/max year came from `SUBSTR(date, 1, 4)` over Zotero's freeform date, so
  `April 2023` yielded `Apri` and `n.d.` sorted as a year; and a bare
  `item_type` under `GROUP BY venue` let SQLite pick an arbitrary row, so the
  reported type changed between runs. Years are now parsed and undatable rows
  excluded; the type is the venue's most common, ties broken deterministically.
- **Silent truncation on import.** A manifest over 64 MiB and a translator page
  over 4 MiB were both silently cut short, so a subset was imported while the
  command reported success. Both now fail loudly and name the limit; the limits
  themselves are unchanged.
- **Errors that masked themselves as absence.** `items file` reported an
  attachment as having no file when the fetch had actually failed;
  `items fulltext` reported no local full text when the store errored; the MCP
  collection manifest reported a missing collection when storage failed; the MCP
  freshness resource reported healthy sync state it had never read; `vault audit`
  treated an unparseable state comment as fresh; and `zotio profile` reported
  zero profiles when the store was corrupt. Each now distinguishes failure from
  absence — the profile case as a one-time stderr warning, because that path is
  reachable from `mcp:read-only` commands.
- **`vault sync` could duplicate a managed note.** A non-`ENOENT` failure
  reading the vault directory produced an empty index, so an existing note was
  written again under a new name instead of being updated. A missing directory
  is still tolerated silently, which is what first-run sync depends on.
- **Two paths could not be cancelled or diagnosed.** `mutation.Run` did not wrap
  the cancellation error, so `errors.Is(err, context.Canceled)` was false for
  callers, and it would have counted an operation as applied had `Apply` returned
  a non-nil error alongside an `applied` status. Partial success — `applied` with
  a reason — is unchanged and now has its own test.
- **A journal run ID could collide.** `NewRunID` fell back to a constant `0000`
  suffix when entropy failed, precisely when uniqueness matters; the fallback now
  incorporates pid and nanosecond time.
- **Smaller hardening.** `client.New` no longer builds a relative cache
  directory when the home directory cannot be resolved, and the MCP server no
  longer opens a CWD-relative database for the same reason; the response cache
  key no longer lets two different query strings collide; `AcquireWriterLock`
  no longer ignores a non-permission `Chmod` failure; and `duplicateResolveVersion`
  no longer carries an unguarded type assertion, though no current caller can
  reach it.

- **Writes no longer send a local-plane version as a Web API precondition.**
  Zotero key-based writes need `If-Unmodified-Since-Version`, and the desktop
  local API and `api.zotero.org` number object versions in independent spaces.
  `items enrich` and `items preprint-check --fix` put a version read from the
  local mirror into the PATCH body, which either conflicts spuriously or, when
  the numbers happen to coincide, guards nothing and overwrites a concurrent Web
  edit. Five further paths — `items tags`, `items move`, `items duplicates
  resolve`, `searches materialize`, and `journal undo`'s tag and collection
  reversal — built their precondition header conditionally and dispatched an
  unguarded PATCH when the version read returned 0, surfacing an opaque 428
  instead of the real cause.
  All of them now resolve the version from the plane the write lands on and fail
  closed with a stated reason if it is unavailable.
- **`journal undo` reads the item it is reversing from the plane it writes to.**
  Both reversals read through the general client, which is only pointed at the
  write plane when route resolution succeeds — and that error was discarded. A
  failed resolution therefore read the local library and PATCHed the remote one.
  For tag and collection reversals this corrupted the write itself, not just the
  guard: the membership being inverted came from the wrong library, so the
  reversal could overwrite upstream tags with stale ones.
- **`tail` no longer skips changes it failed to read.** A malformed but
  successful response decoded to zero events and the cursor advanced anyway, so
  those changes were never observable again; a legitimately empty page still
  advances. Deletions had the same defect on the transport path and are now
  retried rather than skipped — except where the API does not implement
  `/deleted` at all, which the Zotero local API does not, where the feed advances
  and says so once instead of replaying the library on every poll. `tail` also
  wrote events straight to process stdout; it now uses the command's own output
  writer, so callers that redirect output receive them.
- **`searches materialize` walks every page of a saved search.** It issued one
  unpaginated request and reported a complete plan, so everything past the first
  page was silently left unfiled. Keys are also deduplicated within a page, not
  just across pages.
- **`searches run` no longer returns the whole library as a saved search.** When
  the saved-search endpoint was unavailable it fell back to a query with an empty
  search term and an unverified filter parameter, and accepted any non-empty
  response. An API plane that ignores that parameter answers with the entire
  unfiltered library. The unverified fallback is gone; the command now reports
  the result as unavailable.
- **PDF coverage can no longer exceed 100%.** `library stats` and `collections
  stats` counted attachment rows against a denominator of parent items, so one
  item with two PDFs contributed twice. Both now count distinct parents, and the
  item-eligibility predicate is shared between numerator and denominator so they
  cannot drift apart again.
- **`items restore` leaves the local mirror in a readable state.** It removed the
  trash row without reinstating the live one, so an immediately following
  `--data-source local` read, health check, or count reported the item as
  missing entirely. The reinstate and the trash removal are now one transaction,
  a stale cached payload is reported rather than silently resurrected, and a
  failed live-row read no longer discards the trash row on the way out.
- **`library health --verify-files` requires the local API instead of guessing.**
  It probed for the desktop connector but ignored every API error from the probe,
  so a Web API configuration — where the probe returns 404 — proceeded to check
  every attachment through a local-only endpoint and reported them all as broken.
  It now skips with an unmet precondition.
- **Connector item creates are no longer reported as failed after the item was
  created.** Filing the new item into a target collection is a second call with
  no transaction around it, and a failure there discarded the result, so the
  operation was journalled as failed without the key needed to reconcile it and a
  retry could duplicate the item. The commit is now reported with its key, with
  the filing failure named as a follow-up.
- **Connector file imports report what Zotero actually imported.** Every parsed
  record was reported as applied even when the translator merged, rejected, or
  returned fewer items, so automation could not tell a real import from a
  parser-count placeholder.
- **Enrichment no longer attaches a DOI to an unrelated non-Latin title.** The
  exact-title guard compared titles stripped to ASCII letters and digits, so any
  wholly non-Latin title — Chinese, Cyrillic, Arabic — normalized to an empty
  string, and two unrelated titles compared equal. It now compares Unicode
  letters and digits and refuses to match on an empty normalization.
- **PubMed imports stop swapping all-caps surnames into given names.** Any
  all-caps final token up to four characters was read as PubMed's initials
  convention, so `Lee`, `Wong`, `Kim` were inverted. Now limited to the
  documented one- and two-letter shape. `Smith JAB` is read as a surname by
  design: three-letter surnames are far commoner than three-initial authors, and
  a swapped surname corrupts every citation it appears in.
- **`items trash` paginates the union of both trash sources correctly.** Mirror
  rows were appended after pagination and without sorting, so `--start`/`--limit`
  could return rows from the wrong page, out of date order, or duplicated across
  pages. The live side also fetched only one unpaginated page, which the Web API
  answers with 25 results, so a larger trash paginated an incomplete set.
- **`schema drift --deep` no longer reports a clean audit against a shallow
  baseline.** The version fast path compared schema versions without checking
  whether the stored baseline actually contained the per-item-type maps that
  `--deep` compares, so newly added or removed fields went unreported until the
  schema version itself changed.
- **`library health` stops issuing external requests after cancellation.** Its
  retraction checks ran on a background context, so a cancelled or timed-out
  request kept querying CrossRef and delayed process shutdown.
- **Read-only commands no longer write.** `doctor`, `analytics` and `workflow
  status` opened the local mirror through the migrating writable path, taking the
  writer lock and stamping schema during what the capability registry advertises
  as a read; `items bibliography` persisted a resolved user ID from an
  `mcp:read-only` command outside that lock, letting concurrent reads clobber
  each other's unrelated config; and `agent-context` — the command an agent runs
  first — created `~/.zotio` as a side effect four calls deep inside a function
  that computes a path. This last one matters twice over, because `workflow run
  --dry-run` skips `--dry-run` injection precisely for commands annotated
  read-only, so their writes execute for real inside a preview. All 85 read-only
  commands are now audited by call-graph reachability, with legitimate writers
  allowlisted by reason and the list failing if an entry goes stale.
- **`workflow status` and `analytics` work on a fresh install.** Making them
  read-only left them opening a database that does not exist yet, so a first run
  failed with a store-open error instead of reporting that nothing is archived.
- **`workflow archive` takes the installation writer lock.** It writes cursor and
  checkpoint state but was classified as an untyped command and left out of the
  writer-lock set, so a concurrent archive and sync could load the same
  checkpoint, duplicate work, and publish last-write-wins cursor state.
- **The group scope is no longer read without synchronization.** MCP dispatch
  goroutines read the active group while Cobra's pre-run wrote it — a genuine
  data race, and a wrong-library read whenever the two values differed. Putting
  it behind an accessor then exposed a second defect: seven sites called that
  accessor twice around a single check-then-use, so a
  write landing between them produced torn values such as a `data-group-.db`
  path or a bare `group:` scope; compound operations now thread one snapshot
  through, so a deep link and the helpers it calls cannot disagree.
- **Cached responses are written atomically.** The cache truncated the live file
  and then wrote it, so a concurrent reader could observe a partial JSON document
  and surface a decode error as a command failure. Entries are now written to a
  temporary file and renamed.
- **`import scan` no longer leaks decompressors while scanning PDFs.** Readers
  for every compressed stream were allocated up front and the loop returned on
  the first success, leaving the rest unclosed. They are now constructed lazily.
- **`annotations timeline` sorts chronologically.** It compared RFC 3339
  timestamps as strings, so annotations from clients writing different UTC
  offsets were ordered by text rather than by instant. Timestamps are parsed once
  into a sort key, with malformed values kept last.
- **`items summarize --max-chars` counts characters.** It budgeted bytes, so a
  CJK summary was cut to roughly a third of the requested length — verified at 33
  of 100 characters — making the limit depend on the language of the source.
- **`items fulltext` reports its endpoint in command metadata.** It carried the
  annotations every other endpoint-backed command carries except the HTTP method
  and path, so tooling that reads command metadata saw an incomplete contract.

### Documentation

- **The docs landing page leads with the animated wordmark.** The mark that
  opens the README now opens <https://orgmentem.github.io/zotio/> too, in a
  full-width two-column hero rendered by a `home.html` template override. The
  hero columns are sized to the page's own: the mark sits over the navigation
  rail and the headline, blurb, and calls to action start exactly where the
  article text below them does. It stacks once the theme drops that rail.
  Both ink variants are stacked and cross-faded rather than display-toggled,
  so switching the palette does not restart the animation.

## [0.17.0] — 2026-08-08

This release is dominated by a single root cause: zotio reads from the Zotero
desktop local API but routes writes to `api.zotero.org`, and the two planes
number object versions independently. Code that compared or persisted a version
without qualifying it by plane was wrong, which is why writes could not happen,
the mirror could not refresh, and a preview could make the apply that followed
silently do nothing. Found by four consecutive adversarial walk-tests of the
deployed binary against a real 2621-item library.

### Changed — breaking

Every item here changes a JSON shape or a command's behaviour for scripted and
agent consumers. Pre-1.0, so these ship in a minor release with no major-version
signal.

- **`.results` is always a JSON array.** It was an object for `items get`,
  `collections get`, `searches get`, `tags get` and `schema new-item-template`
  (now one-element arrays), and `items find` returned a bare top-level array with
  no wrapper at all (now `{meta, results}`). `jq` written against one read command
  threw on another. **Migration:** `.results[0]` where you previously used
  `.results`.
- **Eight more read commands gained the `{meta, results}` envelope.** `tags audit`,
  `annotations search`, `annotations timeline`, `capabilities`, `groups list`,
  `profile list`, `journal list` and `items collections-of` previously returned
  bare arrays. **Migration:** `.results[]` instead of `.[]`.
  `annotations export` deliberately still returns its raw
  document; `items audit`, `journal show`, `doctor`, `which`, `analytics`,
  `schema drift`, `workflow status`, `reading-list`, `items duplicates` and
  `creators audit` remain report-shaped with purpose-built top-level keys.
- **`items delete` now moves an item to the trash instead of destroying it.** It
  documented "moves to trash" and `items restore` exists to reverse it, but it
  issued a hard `DELETE`: the item and its child PDF were gone, nothing was in the
  trash, and `--allow-destructive` did not gate it. **Migration:** the previous
  behaviour is `--permanent`, which is marked destructive and therefore requires
  `--allow-destructive`.
- **`items delete`, `items restore` and `items update` use the standard mutation
  envelope.** Each emitted a bespoke shape (`{action, resource, path, status}`, or
  `{"status": "noop"}`), so the `.result.items[0]` pattern that works for every
  other mutation threw. **Migration:** read `.result.items[0]`, and
  `.journal.run_id` to undo your own write.
- **`items new` reports the created item's key in `key`.** It reported the item
  *type* there, with the real key buried in `reason.key` — and on the connector
  route it reported nothing at all. **Migration:** none, unless you relied on the
  old placeholder.
- **`journal` is an object with a null `run_id` on no-ops**, not `null`, so one
  extraction path works across a command's outcomes. **Migration:**
  `.journal.run_id` no longer throws on a no-op.
- **`creators audit --json` findings are per alias.** Previously grouped, and 59
  of 73 safe renames carried no runnable command. Ambiguous same-surname
  candidates now carry no command at all and are marked `"unsafe": true` — see
  Fixed, they were proposing merges of different people.
- **Upgrading forces one full resync.** Version cursors now record the plane that
  issued them, and a cursor with no recorded plane is treated as foreign, so the
  first `sync` after upgrading does a complete pass and clears stored per-row
  versions. This is the repair for the frozen mirror described below; it happens
  once.

### Fixed
- **`items delete` no longer sends a redundant PATCH to an item that is
  already trashed.** N4-2's fix removed the false "already deleted" no-op on a
  404, but never added back the correct one — the write plane's own copy of the
  item genuinely carrying `deleted: 1` — so trashing an already-trashed item
  always re-applied, real version churn and journal noise for zero effect,
  same class as W-6's rename-to-itself. It now checks the fetched item body and
  no-ops with `code: already_deleted` before writing. `--permanent` is exempt:
  destroying an already-trashed item is what that flag is for.
- **`items delete --ignore-missing` and `collections delete --ignore-missing`
  return the standard mutation envelope.** N4-2's honest-404 fix broke the
  documented idempotent-retry contract for `--ignore-missing`: on the shipped
  `4bc96ea`, `collections delete <missing> --ignore-missing --allow-destructive
  --yes` regressed from a clean no-op to exit 3, because the flag's only
  handling (`classifyDeleteError`, keyed off the DELETE call's own error) never
  saw the version-read's 404, which now fails first and bypasses it entirely.
  Both commands now check `--ignore-missing` at every 404 point — the version
  read and the write call — and resolve as a genuine `no_op` through the
  standard mutation envelope, not the legacy bespoke
  `{"status":"noop","reason":...}` shape the removed `classifyDeleteError`
  path produced (which for `collections delete` specifically fell through to a
  raw, unpopulated `{"status":0,"success":false}` — a successful no-op that
  read as a failure).
- **`import scan` now explains when it receives a file.** The command previously
  passed an existing regular file to directory reads and surfaced the misleading
  filesystem error "not a directory"; it now directs single-file imports to
  `zotio import pdf <file>` while preserving missing-path and permission errors.
- **`export snapshot` now describes and cleans up its artifacts honestly.** The parent help previously advertised `--format` and `--no-cache` even though the snapshot subcommand rejected them; those legacy parent flags are no longer shown, and snapshot help now documents only its JSONL options. Successful snapshots write the content manifest to `<output>.manifest.json` and remove the transient `<output>.lock`; interrupted runs retain checkpoint state for `--resume`.
- **`library health` now labels its scope with the accepted flag spelling.** The
  human report previously said "preset quick", even though the selector is
  `--for`; it now prints `--for quick` so the displayed invocation can be copied.
- **`import pdf --on-duplicate` now classifies before importing.** The command
  previously ignored `import scan`'s `attach_candidate` verdict and could create
  a second item for a DOI already in the library. Duplicate matches now skip by
  default with a payload naming the DOI and existing item, `create` records the
  match while preserving the import, and `attach` uploads the PDF as a child of
  the existing item.
- **`creators audit` no longer emits unsafe merges.** Ambiguous same-surname
  candidates are hidden unless `--include-ambiguous` is requested, and then are
  labeled review-only without runnable rename commands. Safe exact and
  initials-compatible variants still emit pasteable commands, while canonical
  names now prefer the most complete spelling over frequency.
- **`items trash` shows what you just trashed.** Writes route to
  `api.zotero.org`, but the command read the Zotero desktop local API, which does
  not learn about a trash until Zotero syncs it down — it returned an empty trash
  for an item the web plane already reported as deleted. So immediately after
  `items delete`, `items trash` was blind, and `--data-source local` (normally the
  *less* current source) was the only one that was right. It now unions the two,
  de-duplicated by key, so items trashed in the Zotero UI and items trashed by
  zotio both appear, and says on stderr when the mirror supplied any.
- **An empty list response is no longer cached.** Reads hit the local desktop API
  while writes route to `api.zotero.org`, so for a few seconds after a write a
  filtered query legitimately returns nothing — and caching that pinned the
  emptiness for the full 5-minute TTL, long after the read plane had caught up.
  A `tags rename` previewed during that window then applied nothing and reported
  success, because the apply served the preview's cached empty match set:
  **previewing first, the careful workflow, was what broke the apply.** Selection
  for a write now also bypasses the cache and queries the plane it writes to.
- **The local mirror could not be refreshed at all, in two independent layers.**
  Zotero's local desktop API and `api.zotero.org` number versions independently.
  (1) The sync cursor was a single unqualified number guarded by `MAX()`, so a
  web-API value (12689) outranked every local value (71) forever and `?since=`
  matched nothing — every sync reported success with `total: 0`. (2) Row upserts
  are version-monotonic, so rows holding a web-API version (11973) rejected the
  same item from the local plane (version 65) as "older" and never refreshed —
  which defeated `--full` too. Cursors now record the plane that issued them and
  are ignored across planes; stored row versions are cleared when the plane
  changes or `--full` is requested. On a real 4306-item store frozen since
  2026-07-15 this restored 5343 records and took `tags audit` from 53 phantom
  duplicate groups to 0, matching the live library exactly.
- **`tags rename` silently renamed nothing on freshly written items.** Selection
  required a mirror row to carry a version, but write-through deliberately strips
  the stale version from rows it replays, so any item zotio had just written was
  invisible: `selected: 0`, `ok: true`, exit 0 — indistinguishable from "no such
  tag". The same rows aborted an entire `tags audit fix` batch with "item
  <key> missing version". The write precondition comes from the write plane, so a
  missing mirror version is now irrelevant to selection, and a run that matches
  items but plans none says so on stderr.
- **`items tags list` returned 404 for every item.** `/items/<key>/tags` exists on
  the Web API but not on the local desktop API, where reads are routed;
  `--data-source local` failed differently, parsing the path as resource `items`
  with id `tags`. Tags are now projected from the item payload, which both planes
  carry.
- **Mutation payloads report the journal run id.** Every applied run returned
  `"journal": null` while `journal list` showed the run, so an agent could not
  undo its own write from the write's own response. The envelope now carries
  `journal.run_id` (and `workflow_run_id` when set).
- **`sync --help` names the plane it pulls from.** It said "Sync data from the
  API", which readers reasonably took to mean api.zotero.org and their cloud
  library. It is the Zotero desktop local API, one direction only, and that
  ambiguity is what made the frozen mirror hard to diagnose.
- **`--plain` drops response wrappers.** `library`, `links`, `meta` and
  `relations` rendered as raw JSON objects inside single cells, pushing item rows
  past 2 KB across ~35 columns. An explicit `--select` still wins.
- **`journal undo` can reverse an `items new`.** A create recorded the item type
  where its key belonged, so undo refused with "field source is not reversible".
  Creates now journal the real Zotero key and undo moves the item to the
  reversible trash; a create whose key was never confirmed refuses with a message
  naming the item and the command to trash it.
- **`GetSyncState` tolerates a NULL cursor.** A `sync_state` row created by a
  library-version write before any pass had stored a cursor made every read of it
  fail with "converting NULL to string is unsupported".
- **`sync` no longer rolls back a write Zotero has not synced down yet.** Reads
  resolve against the local mirror and writes land on `api.zotero.org`.
  Write-through already replayed an applied write onto the mirror, but `sync`
  pulls from the *local desktop API* — which only learns of the write when Zotero
  itself syncs down — so the next sync re-applied the pre-write copy and the
  store silently reverted. A successful `items move` really did report `[]` from
  `items collections-of` afterwards. Applied writes are now marked pending and
  re-applied on top of each incoming row, so the read plane's own edits still
  land while the local write survives; the marker clears automatically once the
  read plane reports the written state. `sync` and `doctor` report the
  outstanding count (`pending_writes`).
- **A rename never writes without a precondition.** If the Web API write route
  cannot be resolved, the version lookup now fails loudly instead of quietly
  reading the local plane and sending a PATCH with no
  `If-Unmodified-Since-Version` header — the original failure, reintroduced by a
  transient resolver error.
- **`items collections-of`, `collections stats` and `reading-list` honour output
  flags.** All three bypassed the shared formatter, so `--plain`, `--csv` and (for
  two of them) `--select`/`--compact` were silently dropped and JSON came back
  instead.
- **`--plain` no longer mangles responses that have no tabular form.** A payload
  with several sibling arrays (`items audit` with more than one check) was
  rendered as a single row with a whole JSON array per cell; it now emits JSON
  and says so on stderr. A bare JSON string no longer prints its own quotes, and
  a mixed array no longer drops its scalar entries.
- **`tags rename` and `tags audit fix` can write again.** Every rename was
  planned with the read plane's object version and refused by Zotero with
  "Either If-Unmodified-Since-Version or object version property must be
  provided for key-based writes" — 0 of 54 renames from zotio's own `tags audit`
  merge plan applied, with no flag to work around it. The local API reports an
  empty version (and empty `Last-Modified-Version`) for items it has never
  pushed upstream, and its version space is unrelated to the web API's in any
  case. Apply now re-reads each item from the plane the write goes to, taking
  both the precondition version and the tag list from there, so the PATCH can no
  longer overwrite upstream state with a stale copy either.
- **`doctor` reports the rows the store actually holds.** The cache report
  printed `sync_state.total_count` — the last run's fetched delta — as `rows`, so
  a fully hydrated 4308-item cache displayed as `items: 0 rows` whenever the last
  sync was an empty delta. Rows are now counted from `resources`; the delta is
  reported separately as `last delta`.
- **`items audit` counts only the items it can score.** Attachments, notes and
  annotations were included in every check, so a 928-item library reported 4018
  "missing tags" and 3773 "missing abstracts" — mostly PDFs, for fields those
  types cannot carry. All checks and their listings are now scoped to top-level
  bibliographic items, and the summary states the denominator
  (`Scope: N top-level items`, `top_level_items` in JSON).
- **`library health` and `items audit` now agree on "how many items are in the
  library."** `health`'s scope line counted every row whose indexed
  `item_type` wasn't attachment/note/annotation, while `audit`'s denominator
  also excluded child rows via `parent_key` — two independently-typed
  predicates that could drift, on top of the store's raw mirrored-row count
  (`doctor`) and the live web plane, for a total of three different numbers
  answering "the library." Both commands now share one predicate
  (top-level bibliographic items), and `health`'s scope line names what it
  counted and shows the mirrored-row total alongside it:
  `Scope: library · 928 top-level items (4306 mirrored rows) · source local`.
- **`--plain` emits plain text instead of JSON.** The flag suppressed the human
  table and then fell through to the shared JSON path, so `items recent --plain`,
  `search --plain` and `collections list --plain` all returned JSON. Read
  commands now render tab-separated records, and an explicitly requested
  `--plain`/`--csv` is no longer overridden by the "stdout is piped, so emit
  JSON" default. Plain cells are not truncated the way table cells are.
- **`items move` no-ops say why.** A no-op returned a bare
  `{"status": "no_op", "changes": null}`, indistinguishable from a missing item
  or collection. Results now carry a machine-readable `code`
  (`already_member`, `already_moved`, `not_in_source_collection`) alongside a
  human message.
- **`tags audit` merge plans no longer cement three conventions in one run.**
  Each duplicate group picked its canonical spelling by frequency in
  isolation, so a single plan could resolve `Children`→`children`,
  `Cognitive Psychology`→`Cognitive psychology` and `Developmental
  psychology`→`Developmental Psychology` — three different case conventions,
  none of them library-wide. `tags audit` and `tags audit fix` now take a
  shared `--prefer frequency|sentence|title|lower` flag (default `frequency`,
  preserving today's output exactly) that both commands resolve identically,
  so the plan a user reads is the plan `fix` applies. Any duplicate group
  containing an automatic (type 1) tag — typically a MeSH term a translator
  imported, where Title Case is already correct — is skipped by a
  non-frequency policy and falls back to frequency, flagged in the plan.
- **`tags audit` now tells you `tags audit fix` exists.** The report emitted
  nothing but 54 copy-pasteable `zotio tags rename` lines with no pointer to
  the command that already batch-applies all of them. It now leads with
  `zotio tags audit fix --yes` (carrying `--prefer` when set) as the primary
  path, keeping the individual commands below as a manual escape hatch.
- **`zotio which` no longer misses commands with no curated write-up, and
  finds collection membership by name.** The ranked index only scored the
  ~30 curated hero entries, so a real command like `items move` or `items
  add-to-collection` scored zero for every query no matter how well its own
  name or description matched the words typed — `which "add an item to a
  collection"` surfaced `attachments add` and `schema drift` instead, and
  `collections --help` had nowhere to send you. `which` now indexes every
  command in the Cobra tree (curated entries keep a small tie-breaking
  boost so existing good answers are unchanged), curated intent aliases
  resolve phrasings like "file a paper into a collection" and "put item in
  collection" to `items move`/`items add-to-collection`, and `collections
  --help` now names the commands that add an item to one.
- **`import pdf` no longer creates duplicates it can already detect.** It never
  consulted `import scan`'s own DOI/PDF-presence classifier, so importing a PDF
  whose DOI already had a copy on file minted a second top-level item —
  `library health` then reported the pair it had just created as a duplicate.
  `import pdf` now runs the same classification before touching the connector
  and takes `--on-duplicate skip|attach|create` (default `skip`): `skip` warns
  and reports which existing item the DOI already matched instead of creating
  anything; `attach` uploads the PDF onto that existing item via the same
  stored-attachment protocol as `attachments add`, instead of minting a second
  item; `create` preserves the previous unconditional-create behaviour.
- **`import pdf` gained `--collection <key|name>`.** Every import landed in My
  Library root, forcing a two-step `import pdf` then `items move` — and the
  global `--connector-target` help text already advertised "overrides
  `--collection` target mapping" for a flag that did not exist on this command.
  Zotero's `saveStandaloneAttachment` connector endpoint saves into whatever
  the desktop pane currently targets and accepts no collection parameter, so
  filing now happens as a step after import, reusing `items move`'s membership
  writer (a name is resolved and created when absent, exactly like `items
  add-to-collection`). An item whose key could not be resolved is reported as
  not filed rather than silently dropping the flag.
- **`import pdf --dry-run` no longer plans an import Zotero desktop can't run.**
  With the desktop not running, `--dry-run` returned a full, clean plan; only
  `import pdf` itself (not its preview) checked the connector. The plan phase
  now probes `/connector/ping` through the existing `desktop_connector`
  preconditions-registry check, and the failure names the one alternative that
  needs no desktop: `zotio import doi <DOI>`.
- **`tags audit --prefer title` now capitalizes hyphenated and slash-separated
  words.** The policy previously capitalized only after spaces, so tags such as
  `meta-analysis` became `Meta-analysis`; it now produces `Meta-Analysis`
  and recognizes name-shaped one-letter apostrophe prefixes such as `O'Brien`
  without turning contractions such as `don't` into `Don'T`. Sentence case
  remains first-word-only, so `meta-analysis` stays `Meta-analysis` by design.
- **`schema new-item-template` now works against local Zotero.** The local API
  does not implement Web-only `/items/new`; the command now builds the faithful
  blank template from the local global schema endpoints, without credentials or
  a Web API round trip, and keeps the read envelope's `.results` array contract.
- **`items new` works on its default connector route again.** Every bare create
  failed with `connector saveItems: HTTP 500`; only `--via web` worked. Bisecting
  all 35 template fields against `/connector/saveItems` isolated exactly one:
  Zotero's item saver rejects a creator whose name fields are all empty, which is
  precisely the placeholder `schema new-item-template` emits and `items new` sends
  verbatim (creators omitted → 201, `[]` → 201, both names empty → 500, lastName
  only → 201). Creator entries with no name content are now dropped before the
  save, covering every caller; the template stays faithful to Zotero's own
  `/items/new` shape, since the constraint belongs at the transport.
- **A connector create reports the key it created.** Only the error-recovery path
  resolved the real Zotero key, so a *successful* connector create returned an
  empty key, the journal recorded nothing actionable, and `journal undo` had no
  item to trash. The key is now resolved on success too.
- **`items new` no longer sends an empty connector URI.** Zotero's
  `/connector/saveItems` passes `uri` into its item saver even for metadata-only
  creates, and the schema template has no source page. Connector saves now send a
  valid fallback URI (or the item's DOI/URL). This was originally believed to be
  the cause of the HTTP 500 above; it was not, but the empty URI was wrong on its
  own terms.
- **The agent skill no longer authorizes an agent to apply writes on its own.**
  `SKILL.md` said "pass `--yes` to apply" and never whose decision that is, so
  the only consent token for a merge, an enrichment, a permanent delete, or a
  `vault resolve` direction was one the agent handed itself. `--yes`,
  `--allow-destructive`, a conflict winner, and a raised `--max-changes` now
  wait on a user who has seen the current preview — and the skill states that a
  preview binds nothing, because `--yes` recomputes the change set before
  applying it.
- **The agent skill no longer describes library-wide writes as if they were
  scoped.** `items duplicates resolve` merges every detected pair and accepts no
  key selector, `tags audit fix` applies the entire library-wide plan, and
  `vault push` writes every managed note in the vault; all three read as
  targeted operations. Their real blast radius, and the flags that do and do not
  bound it, are now stated where each is named.
- **The agent skill no longer promises that every applied write is journaled.**
  `vault sync/push/pull/resolve` never enters the mutation envelope, so
  `journal undo` cannot see it, and most of what *is* journaled — field
  overwrites, merges, enrichment, permanent deletes — does not reverse. The
  skill says so now, and points at `export snapshot` as the recovery record to
  take before a bulk write.
- **The agent skill's recipes run again.** `annotations timeline --format
  markdown` was rejected outright (no such flag), and its `--since` was a
  hard-coded date that stopped meaning "the last 7 days" the day after it was
  written. `--select data.DOI,data.title` matched nothing on `items missing-pdf`,
  whose rows are flat, so the documented `jq` printed no DOIs;
  `--select venue,count,year_range` silently dropped the year, because the
  fields are `min_year`/`max_year`; and `collections list --select id,name,status`
  collapsed every row to `{}`. That `--select` accepts unknown field names
  silently, rather than refusing them, is now documented as the trap it is.
- **The agent skill's contract claims match the CLI.** Exit codes 1, 9, 11, 12
  and 13 were missing from its table — including the exit 13 the same file
  explains at length. Webhook delivery failure was described as fatal when it
  only warns; `--agent` output was described as always enveloped, when
  report-shaped commands return a bare object and `items missing-pdf`/`items
  venues` a bare array; "every input is a flag" ignored positional arguments;
  `library health --badge` is refused under the `--agent` the skill mandates
  everywhere; release binaries are unsigned, with Sigstore signing the
  checksums; and the hero list is no longer claimed to be the same index
  `zotio which` resolves against, since the two have diverged by four entries
  each way.

- **`workflow archive` now fetches every advertised resource from its real
  endpoint.** It previously treated internal store names such as `items-trash`
  and `schema-item-fields` as literal paths, causing four 404s; archive now
  maps `/items/trash` and the global schema endpoints outside the library
  prefix, matching the sync path.
- **`analytics` now counts and groups Zotero concepts instead of accepting
  chat-product boilerplate.** `--type items` and other mirrored resource kinds
  retain their census counts, while item types such as `journalArticle` filter
  the items mirror; unknown types and unsupported `--group-by` fields now
  error, and supported year, itemType, collection, creator, and tag groups
  honor `--limit`.
- **`items delete` and `collections delete` no longer report success for
  something they did not delete.** A 404 on the pre-write version read was
  treated as "already deleted", but a trashed item still GETs fine with
  `data.deleted: 1` — Zotero only 404s a key that never existed, was
  permanently destroyed, or (the case that broke this) was created moments ago
  and has not yet propagated from the local desktop up to the write plane
  (~15-20s observed). Reporting success in that window is a false success: an
  item deleted this way materialized live and untrashed. Both commands now fail
  honestly on a 404, exactly like `items tags add` / `items move` already do on
  the identical race. `--ignore-missing`, the separate opt-in idempotency flag,
  is unaffected — 404-as-no-op is still available, just no longer the default.
- **`sync --full` reaps `items-trash`, closing a tombstone class the earlier
  `items` fix left one resource short of complete.** The mark-and-sweep gated
  on the pass having reported at least one key, on the theory that an empty
  result might mean a failed fetch rather than a genuinely empty resource — but
  a request or decode error always returns before that point, so the pass
  actually completing is already the safety guarantee, and requiring a
  non-empty result on top of it left a row with no corresponding item on either
  plane permanently unreapable whenever the live trash was legitimately empty.
  The sweep now runs on every completed full pass, including one with nothing
  to report.
- **`tags list` and `tags audit` no longer disagree on how many tags exist.**
  `tags list` passes Zotero's raw per-`(tag, type)` feed straight through, so a
  name that exists as both an automatic and a manual tag — `Depression` is
  `type 1` on some items and `type 0` on others — produced two rows with an
  identical `tag` value and no visible difference, because `--plain` drops
  `meta` as a structural wrapper and the disambiguating `type` lives there.
  `type` and `num_items` are now promoted to columns for the human/plain
  render path; JSON output, which already had `meta.type`, is unchanged.


### Changed
- **Tests can no longer write to the developer's real zotio data directory.** The
  `internal/cli` suite appended 16 fixture runs per full-suite invocation to
  `~/.local/share/zotio/journal` — keys like `K1`, `ITEM0001` and `Example 0..50`
  interleaved with genuine library history, offered for reversal by
  `journal undo`. The package now runs against a throwaway `HOME`.

### Added
- **`import pdf` returns the keys it created** (`item_key`, `attachment_key`,
  `doi`). Zotero's connector reports only a title and item type, so the keys are
  resolved from the library after recognition. Resolution is anchored to a
  wall-clock floor captured before the import and requires an unambiguous match,
  because Zotero's connector saves into whatever library the desktop pane
  currently targets — which need not be the library zotio reads. An older item
  that merely shares the recognized title is never reported; anything unresolved
  comes back as `keys_note`. Filing an import no longer costs a title search plus
  a `links.up` walk.
- **`items move` and `items add-to-collection` cross-reference each other** in
  `--help`, so finding the key-based bulk command from the name-based one (and
  vice versa) no longer requires reading the whole `items` command list.
- **`creators audit` is no longer a dead end.** It found variant groups
  (`Adam J Rock` vs. `Adam J. Rock`) with nowhere to send them: no `creators
  rename`, no merge plan, not even copy-pasteable commands the way `tags audit`
  emits them. Every group's aliases now print with the exact
  `zotio creators rename --from … --to …` command to fold them into the
  canonical name (also carried as `rename_command` in the JSON groups and
  finding evidence), and `creators rename` applies it: one PATCH per affected
  item, preserving creator order, `creatorType`, and either name shape
  (`firstName`/`lastName` or a single `name` field). Sharing `tags rename`'s
  writer also means the same fix applies here: the precondition and the
  creators array being replaced both come from a fresh write-plane read at
  apply time, not the local mirror captured at plan time, so writes to items
  never pushed upstream (and the freshest state of items that have) no longer
  fail or overwrite concurrent changes. An item whose write-plane copy no
  longer carries the old name reports a structured `no_op` instead of erroring
  or corrupting the item.
- **`SKILL.md` is pinned to the CLI by two drift guards**
  (`cmd/docs-gen/drift_test.go`). The agent skill is the page an agent reads
  *instead of* the generated command reference, and nothing tied it to the
  cobra tree: a manual sweep found `annotations timeline --format` documented
  but never declared, and `duplicates resolve`/`preprint-check fix` written
  without their `items` parent, un-runnable as printed. Every `zotio …`
  invocation and every bare flag mention — including flags discussed in prose
  rather than on a command line — now resolves against the live tree, scoped to
  the commands its section names. Unlike papio's version, a relative command
  path fails rather than being skipped, since being silently ignored is how
  those two survived. Renaming a command or dropping a flag now fails the
  build.

## [0.16.1] — 2026-08-06
### Fixed
- **`zotio-mcp` no longer starts on a malformed `ZOTERO_GROUP`.** It previously
  served the *personal* library when the variable held a non-numeric value, so a
  typo answered every query from the wrong mirror under a group's name. Startup
  now fails closed with exit 2 and the same error `--group` already produces. If
  you set `ZOTERO_GROUP`, confirm it is a numeric Zotero group ID before
  upgrading; unset or numeric values are unaffected. (papio is not affected — it
  strips `ZOTERO_GROUP` before invoking zotio.)
- **Quoted boolean keywords in search are matched literally instead of becoming
  operators.** Searching for the phrase `"AND"`, `"OR"`, or `"NOT"` compiled the
  quoted term into an FTS logical operator — `foo "AND" bar` became
  `"foo" AND "bar"`, silently dropping the term the user explicitly quoted.
  Quoting now means "literal term" for keywords too; unquoted `AND`/`OR`/`NOT`
  are unchanged, including their case-insensitivity.
- **`analytics --group-by` reports real distributions instead of one empty
  bucket.** Grouping read the top level of each stored resource, but synced
  Zotero payloads carry their bibliographic fields under `data`, so
  `--group-by itemType` (and `title`, `date`, …) matched nothing and counted
  every row into a single `<nil>` bucket. Fields now resolve nested-first with a
  top-level fallback, and genuinely missing values report as `(unset)`.
- **MCP group-library reads no longer split-brain between two databases.** With
  `ZOTERO_GROUP` set, `zotero://freshness`, `zotero://health/*`, and the
  collection/item graph resources read the personal `data.db` while `sql`,
  `search`, `zotero://archive/status`, and `zotero://schema` read
  `data-group-<id>.db` — the same server answering the same group library from
  two different mirrors. Demo mode diverged the same way. Both surfaces now
  share one path resolver.
- **A panicking write command no longer strands the installation writer lock.**
  Release ran as a call argument, so a panic unwound past it; under `zotio-mcp`
  the panic is recovered and the server keeps serving, leaving every later
  mutating command failing as "another writer is active" until restart.
- **`items enrich` no longer leaks a connection pool per PDF download.** Each
  download cloned its guarded HTTP transport and never released it, exhausting
  sockets in long-running `zotio-mcp` and `zotio watch` processes.
- **A write command that fails flag validation no longer strands the writer
  lock.** Cobra validates required flags *after* the persistent pre-run and
  *before* `RunE`, so `import --yes items` with no `--input` acquired the
  installation lock and then returned without ever reaching the body that
  releases it. Harmless for a one-shot CLI, but under `zotio-mcp` it wedged
  every later writer. The lock is now taken only once validation would pass.
- Redirect gating for external fetches no longer mutates the process-global
  `http.DefaultClient`, and `zotero://archive/status` no longer leaks a database
  cursor when its context is canceled mid-query.

## [0.16.0] — 2026-08-05
### Changed — breaking
- **Every write now previews by default and applies only under `--yes`.** The
  contract already held for most of the CLI, but eleven commands were exempt and
  wrote the moment you invoked them, previewing only under `--dry-run`:
  `import file`, `import url`, `items new`, `import pmid`, `import arxiv`,
  `import isbn`, the generic `import <resource>`, and `vault push`/`pull`/`sync`/
  `resolve`. All of them now route through the shared mutation gate. Scripts and
  agents that relied on a bare invocation writing MUST add `--yes`. `vault
  resolve` was the sharpest edge: it never honored `--dry-run` at all, and
  because `workflow run` previews a plan by injecting `--dry-run` into each step,
  a *preview* containing a resolve step performed a real, irreversible overwrite
  of the remote note.
- **`--dry-run` no longer suppresses reads.** The HTTP client short-circuited
  every verb, not just mutating ones, returning a fabricated `{"dry_run": true}`
  body with a nil error — and the read helpers discard the status, so
  `zotio items get ABCD1234 --dry-run` exited 0 and printed that sentinel as if
  it were the item. `--dry-run` now means "change nothing", not "talk to nobody":
  GET and HEAD execute and their errors surface, while every mutating verb is
  still suppressed exactly as before. This is what lets a preview describe real
  state instead of a fiction.
- **`import pmid`, `import arxiv`, `import isbn`, and `import <resource>` no
  longer declare their own `--dry-run`.** Each shadowed the global persistent
  flag, which is precisely why the gate could not see it. The flag name and
  preview behavior are unchanged; it now composes correctly with `--yes` and is
  listed under global flags.
- **Previews from the one-item importers return the standard mutation
  envelope.** `import file`, `import url`, `items new`, and `import
  pmid|arxiv|isbn` previously emitted an ad-hoc `{"dry_run", "source", "item"}`
  object. They now emit the same `mode`/`preview_reason`/`plan` envelope every
  other gated command produces, with the proposed item under the plan's changes.
  Parse the envelope, not the old shape.
- **`journal undo` discloses refusals in the envelope, and a fully-refused run
  exits 13.** Refusals were printed as unstructured stderr text and never
  appeared in JSON, so an agent could not distinguish a fully-reversed run from
  one where nothing was reversed — and the all-refused case printed prose and
  returned 0 even under `--json`. Refusals now appear in `warnings` and in a
  structured `journal.refused` array, and an all-refused run renders a real
  envelope with `ok: false` and exit 13. Because none of the newly journaled CRUD
  kinds are losslessly invertible, that is now the common outcome for undoing
  them.
- **`items add-to-collection` previews instead of erroring.** Without `--yes` it
  returned an error telling you to pass `--yes`. It now reports what it would do,
  including whether the named collection would be created or reused.
- **`items restore` sends `If-Unmodified-Since-Version` and fails on a missing
  item.** It was the one key-based write without the precondition, so it could
  clobber a concurrently modified item, and it used the read client rather than
  the write client. A 404 is now a genuine error (exit 3) rather than a silent
  no-op: unlike `items delete`, whose target state is already satisfied by a
  missing item, restore cannot succeed against one that does not exist.
- **Vault writes count against `--max-changes`.** `vault push`/`pull`/`sync`/
  `resolve` never consulted the cap. Each planned note write is now one change,
  so a large vault can be refused where it previously proceeded — the default cap
  is 500, and 50 under `--agent`. Raise it with `--max-changes` for a big first
  push.

### Fixed
- **Single-resource CRUD writes are journaled and replayed into the local
  mirror.** `items create/update/delete/restore` and `collections
  create/update/delete` previewed and honored `--yes` but issued their write
  directly, so `journal list` never saw them and a following `--data-source
  local` read returned pre-write state. They now run through the shared engine.
  A journal entry is an audit record, not a promise of reversibility: `journal
  undo` still refuses anything it cannot invert losslessly, so a delete is
  recorded but not undoable — recover it from Zotero's trash with `items
  restore`.
- **A partially rejected batch is no longer missing from the journal.** `items
  create` and `collections create` wrapped a whole batch in one operation that
  reported failure if Zotero refused any element, and runs with nothing applied
  are not journaled — so a 100-item create where one element was malformed wrote
  99 items and recorded none of them. Each item is now its own operation behind a
  shared batch executor, so the request count is unchanged and the applied/failed
  split is real.
- **`items create` charges each item against `--max-changes`.** A batch counted
  as a single change, so a 10,000-item array sailed past a cap of 50. Both the
  Web API and desktop-connector routes now count per item and refuse before any
  request.
- **The local mirror no longer accepts writes it cannot verify.** Replay wrote
  any unrecognized field with a string value straight into the cached item, so a
  command naming a synthetic or mis-scoped field silently corrupted the local
  copy — invisible until the next `sync`, and served to agents as confirmed
  read-your-writes state. Replay is now restricted to an allowlist of settable
  Zotero fields, rejects identity fields outright, and leaves everything else for
  `sync`.
- **`tags rename` and `tags audit fix` mirror correctly and are undoable.** Both
  recorded a singular `tag` field, which fabricated a bogus key while the real
  tag array kept the stale name, and which `journal undo` refused — despite the
  documented promise that tag renames are reversible. They now record a proper
  tag membership swap, preserving manual/automatic tag type.
- **`items enrich` no longer truncates the mirrored Extra field or mislabels an
  attachment.** It recorded only the new provenance line while sending the full
  appended value, so replay replaced cached Extra — including Better BibTeX
  `Citation Key:` lines — with just that line. Its `--missing-pdf` path also
  attributed the child attachment's URL to the parent item's own `url` field.
- **`items duplicates resolve` records a half-applied merge.** If the merge-target
  write succeeded and the subsequent trash failed, the run reported nothing
  applied and was skipped by the journal, leaving a destructive merge with no
  audit trail. The half-applied state is now journaled and surfaced as a warning.
- **`collections move` is journaled and capped.** It honored `--yes` and its
  version precondition but wrote directly, so it never reached the journal and
  `--max-changes 0` did not stop it.
- **A cancelled multi-operation run stops between operations.** The engine ran
  every remaining operation after a `ctx` cancellation; in-flight requests already
  aborted, but the loop did not. Remaining operations are now reported as
  `not_attempted` with a cancellation warning.
- **`vault pull` fetches each note once and applies exactly the plan it gated.**
  Its apply pass re-read every note independently, doubling remote requests and
  letting a note reclassified mid-run be written without being counted.
- **`items update` no longer double-encodes the item key** in its request path.
- **`--stdin` and `--input -` read the command's input stream, not the process's.**
  Under the stdio MCP server the process stdin is the JSON-RPC transport, so a
  model-issued call that triggered a stdin read consumed the protocol stream and
  hung the session.
- **Opening a fresh database from two processes at once no longer fails with
  `database is locked`.** The migration path retried the schema-version read
  against the WAL-init race but not the connection acquisition immediately
  before it, so the failure simply moved one line earlier. Both now share one
  retry budget.

## [0.15.0] — 2026-08-01
### Changed — breaking
- **A batch create that Zotero partially rejects is no longer reported as
  success.** `items create`, `collections create`, and `import file` send
  batched writes, and Zotero answers a batch with HTTP 200 even when it
  rejected some elements — naming them in a `failed` map in the body. That map
  was discarded, so a run whose items were refused for a missing `itemType`,
  `title`, or `name` printed success and exited 0, and an import silently lost
  records. The failures are now decoded and reported with the source index, the
  per-element status code, and Zotero's message, and the command exits 13
  (degraded). Import indices refer to positions in the source file, not to the
  offset inside whichever batch carried them. Scripts that only checked for a
  zero exit will now see failures they were previously blind to.
- **`import doi` previews by default and requires `--yes` to apply.** It wrote
  on invocation, contradicting the write contract every other mutating command
  honors and the gates the MCP surface advertises for it. It now routes through
  the shared mutation gate: the preview shows the create, `--max-changes` is
  checked *before* the CrossRef request rather than after, and a conditional
  `--fetch-pdf` attachment appears in the plan. Non-interactive callers must add
  `--yes`.
- **`import file --format csljson` without `--via connector` is refused.** The
  direct Web API path posted CSL fields (`author`, `container-title`, `issued`,
  `type`) straight to Zotero, which expects `itemType`/`creators` and its own
  field schema — so records were created incomplete or wrong while the command
  reported success. CSL JSON now requires the connector translator, which maps
  it properly. BibTeX and RIS are unaffected.
- **`collections update` sends `If-Unmodified-Since-Version`.** It was the one
  key-based collection mutation without the precondition its siblings use, so
  two concurrent renames or reparentings both returned success and the later one
  silently discarded the earlier. A stale update now fails instead of
  overwriting; re-read the collection and retry.
- **One zotio writer per installation or output, and busy writers fail fast
  (exit 9).** Atomic file replacement was doing duty as concurrency control,
  which it is not: concurrent invocations could lose profile saves, resurrect
  credentials deleted by a logout, regress a sync cursor, or interleave two
  exports into one output directory. Commands that actually write now take a
  single installation-scoped advisory lock (`~/.zotio/.writer.lock`), which also
  covers an applied `workflow run` and its checkpoints. `export snapshot` and
  `collections bundle` instead lock their canonical output path, so runs writing
  to different directories stay parallel; vault writers hold both the
  installation lock and a canonical vault-path lock. Writers do not queue — a
  second writer in the same scope exits 9 immediately with retry guidance.
  Reads, `--dry-run` previews, and unapplied `--agent` invocations stay
  concurrent, and nested workflow steps inherit their parent's ownership.
  `--config`, `ZOTERO_CONFIG`, and `ZOTIO_DATA_DIR` do **not** create
  independent writer scopes, because profiles and credentials remain shared. See
  [ADR-0005](https://github.com/OrgMentem/zotio/blob/main/dev/adr/0005-single-writer-concurrency-contract.md).
- **MCP results that carry library content are now framed as untrusted data.**
  An item title, abstract, note, or tag is authored by whoever can write to the
  library — a group co-member, a scraped web page, an enrichment provider — and
  it reached the host model in the same channel as its operator's instructions,
  on a surface that also applies writes. Result shapes are preserved: `search`
  keeps its `items`/`count` envelope, `sql` keeps its `rows` object, and library
  resources keep their object shapes and `application/json` MIME type — each now
  carries a top-level `_zotio_provenance` object (`source`/`trust`/`notice`)
  that library content cannot forge, because it is written after decoding.
  Mirrored CLI stdout that is not JSON is wrapped in a per-call nonce-delimited
  block with a data-not-instructions preamble; mirrored JSON keeps its shape.
  Opaque text has unsafe C0/DEL bytes neutralized (tab, LF, and CR survive), and
  JSON results encode control bytes as JSON escapes, so no raw terminal-control
  introducer reaches the transport. Trusted `zotero://context`,
  `zotero://agent-context`, `zotero://status`, `zotero://freshness`,
  `zotero://schema`, and `zotero://capabilities` stay unframed. Library
  resources also adopt the 60-KB result bound they previously bypassed: a
  bundle, manifest, or item list larger than that is now truncated, with
  oversized nested arrays reduced to at most 50 entries and the truncation
  recorded in the payload.
- **`items list --data-source local` no longer claims to handle `--since` and
  `--format`.** The local planner implements a subset of Zotero's item
  parameters and short-circuited the generic path, so `--since` returned older
  items and `--format bib/csljson` returned ordinary JSON rows — both while
  claiming the live item-list contract. Unsupported parameters now fall through
  to the honest generic local dump with a warning, per ADR-0002.
- **`zotio watch <resource>` watches that resource instead of the whole
  library.** The positional was dropped on the way to the inner sync, so a
  scoped `zotio watch items` quietly synced everything on every tick. Scripted
  watchers will now see fewer resources fetched — and fewer written to the local
  mirror — than before.
- **The MCP `sql` tool returns `[]byte` columns as text.** `database/sql` scans
  dynamic columns into `[]byte`, which `encoding/json` rendered as base64, so
  every title, key, and DOI came back unreadable. The normalization is applied
  to every driver `[]byte` value, not only to TEXT columns: BLOB results change
  from lossless base64 to a string that JSON encoding may replace lossily.
  Read binary columns with `hex()` or `base64()` in the query itself.
- **`collections bundle` fails on a full-text read error instead of silently
  writing an incomplete `synthesis.md`.** A locked, busy, or corrupted local
  store made the bundle omit full-text content and still exit 0. The command now
  reports the read error; a run that previously produced a quietly-degraded
  bundle now produces none.
- **`zotio-mcp` exits cleanly on SIGTERM/SIGINT while a client holds the SSE
  stream.** `mcp-go` v0.57.0 closes active sessions during shutdown; before it,
  every signal burned the full 5-second drain timeout and exited 1, so
  supervisors recorded a failed stop. The observed exit status changes from 1 to
  0 — process supervisors treating that 1 as expected must be updated.
- **In-process MCP capture now sees no-op and API-error envelopes.** They were
  written outside the command's own streams, so a mirrored command that made no
  changes, or that failed at the API, returned empty output to the host rather
  than the structured envelope (ADR-0001). Agents that treated empty output as
  "no result" will now receive a parseable envelope.

### Changed
- **`library health` colors its human output.** The headline command and CI gate
  rendered entirely monochrome: the verdict, the `Critical`/`High`/`Info` group
  headers, every `[check_name]` label, the gate result, and the freshness line
  were all the same weight, so nothing was scannable and a finding scrolled away
  from its header was no longer classifiable. Severity now carries color —
  critical red, high yellow, info cyan — on both the group header and each
  finding's own kind label, remediation commands read cyan with dimmed notes, and
  the gate verdict is green/red/yellow for passed/failed/indeterminate. Piped,
  `--agent`, `--no-color`, `NO_COLOR`, and `TERM=dumb` output is byte-identical
  to before.

### Fixed
- Dates like `July 2026` or `15 July 2026` yield a year. The extractor only
  looked at the first four characters, so non-ISO Zotero dates produced an empty
  `year` in vault notes and note templates, breaking indexes and filters.
- Four-segment versions compare correctly (`1.2.3` → `1.2.3.4` is an upgrade);
  everything past the third component used to be ignored.
- A cyclic collection parent chain is detected instead of recursing until the
  process dies, and `stripHTMLTags` is quote-aware, so a `>` inside an attribute
  no longer leaks into rendered text.
- `tags rename` deduplicates its PATCH body.
- `import apply --attach-mode stored` validates the attachment path before
  creating the parent item, so a bad stored-upload path no longer leaves an
  orphaned item behind.
- `items enrich --keys` filters in SQL instead of scanning the whole
  missing-metadata queue and discarding rows in memory.
- Cancellation is honored where it was ignored: `sync --fulltext`, `schema
  drift`, `tail`, and the workflow archive now run under the command context,
  `tail` no longer advances its cursor when a `/deleted` fetch is interrupted,
  and the workflow archive distinguishes an aborted command from an HTTP
  timeout.
- Irreplaceable state is fsynced before it is published — credentials, config,
  profiles, vault conflict artifacts, and health baselines survive a power loss
  rather than only a process crash; hot response/provider caches stay atomic but
  deliberately non-durable, and an expired cache file is now deleted when it is
  read instead of lingering.
- A GET that started before a mutation can no longer repopulate the response
  cache with pre-mutation data after the invalidation, and a torn final line in
  the mutation journal degrades that one entry instead of failing the whole
  listing. Read-only opens wait, boundedly, for a concurrent migration to
  publish its schema instead of erroring on a missing table; the context-aware
  MCP opens can also be canceled during that wait.
- A nil store context no longer panics inside `database/sql`.

### Security
- **`go.mod` now requires Go 1.26.5.** The module declared only `go 1.26`, so a
  source build on any locally installed 1.26.x produced a binary whose
  crypto/tls carried CVE-2026-42505 (ECH privacy leak) — on the exact stack that
  carries the Zotero API key and every metadata-provider call. The go directive
  is now patch-level, so an older 1.26.x is refused and the default
  `GOTOOLCHAIN=auto` fetches the patched toolchain. Shipped release artifacts
  were never affected; they build on the newest patch.
- Library content delivered over MCP is labelled as data, not instruction, and
  unsafe control bytes are neutralized (see the breaking entry above).

### Documentation
- **The Linux install instructions no longer print a `<version>` placeholder.**
  The `.deb`/`.rpm`/`.apk` packages are release assets whose filenames embed the
  version, and the docs asked you to substitute it by hand. The guide now
  resolves the latest tag and your architecture, and both the README and the
  guide state outright that there is no apt/dnf/pacman repository to add and
  that Homebrew is macOS-only (the tap ships a cask, not a formula).
- Added `docs/assets/demos/preview.png`, a static card for external directory
  listings, screenshotted from the `demo-tour` tape by `make demos`.

## [0.14.0] — 2026-07-30
### Changed — breaking
- **The local store now actually runs in WAL mode, and converts existing
  databases on first open.** Both DSNs used mattn/go-sqlite3 shorthand
  (`_journal_mode`, `_busy_timeout`, …) that the pinned `modernc.org/sqlite`
  does not implement and silently ignores, so every pragma had been dropped:
  the store ran in rollback-journal mode with `busy_timeout=0`,
  `synchronous=FULL`, and foreign keys off, while the code and its comments
  assumed the opposite. Reading them back off a live connection is what
  surfaced it. Three consequences worth knowing before upgrading. The first
  *writable* open after this release converts the file to WAL — a read-only
  command leaves a legacy database untouched, so the conversion happens the
  first time you run something that writes. It is persistent but reversible
  with `PRAGMA journal_mode=DELETE`. Effective durability moves from `FULL` to
  the intended `NORMAL`, which can lose the most recent commits on power loss
  or OS crash (not on process crash) — the right trade for a re-syncable cache,
  but a real change from shipped behavior. And **WAL does not work on a network
  filesystem**, because its index relies on shared memory: if you point `--db`
  at an NFS or SMB path, move the database to local storage before upgrading.
  Reverting the file to `DELETE` mode is not a workaround — every writable open
  re-applies the WAL pragma, so the next command undoes it. `zotio doctor` now
  reports live pragma state under `cache.pragmas` and flags a non-WAL journal
  mode or a zero busy timeout.
- **`collections export --limit` changed meaning.** It was effectively a cap on
  how much of a collection you got, because the command made a single request
  and kept whatever came back (default 200, silently clamped to the API's 100).
  It is now a page size, clamped to 100, and the export always walks every page
  — so `--limit 10` used to return at most 10 items and now returns the whole
  collection, 10 items per request. Scripts relying on it as a cap will see
  much larger output and many more requests.
- **`collections create`, `collections update`, and `collections delete` now
  preview by default and require `--yes` to apply**, and `collections delete`
  additionally requires `--allow-destructive`. They previously wrote on
  invocation, honoring none of the write-safety gates — while the MCP surface
  advertised `yes`, `dry-run`, and `allow-destructive` on them, because it
  advertises those on every mutating command. An agent host was shown gates
  that did not exist. `collections create --stdin` now also counts each
  collection in the payload against `--max-changes` (50 under `--agent`), so a
  large batch needs an explicit higher cap. Scripts calling these three
  non-interactively must add the matching flags.
- A workflow step that writes more than 256 MiB to one stream now fails with an
  actionable error instead of growing until the process dies. Step output is
  piped and checkpointed in full, so it cannot be silently trimmed; the
  overflowing step's output is discarded rather than returned or checkpointed.

### Fixed
- `collections export` walks every page instead of returning only the first.
  Any collection over 100 items was silently truncated, and the subcollection
  listing was unpaginated too, so broad collections lost whole subtrees.
  BibTeX citation keys are now deduplicated across pages and subcollections —
  Zotero's translator only dedupes within one response, so concatenated pages
  could repeat a key. A server that ignores `start` is now an error rather than
  a silent partial export.
- `reading-list add`, `start`, and `done` work under `--dry-run`. They read the
  live item to diff its tags, which a dry-run client answers locally, so every
  invocation failed on "item response missing data object". The dry-run plan is
  built from the transition and reports the upper bound of changes, since it
  cannot know which tags the item already carries.
- A stored attachment upload now verifies the bytes it sends against the digest
  Zotero authorized, hashing the stream as it uploads, and fails if the source
  changed after planning rather than registering a file the server believes it
  verified. Stored uploads also no longer hold the file in memory: the digest
  streams and the payload is re-read from disk as it is sent, so peak usage no
  longer scales with attachment size.
- Oversized MCP mirror results become a self-describing preview envelope
  reporting the true output size, instead of an unbounded result.
- The MCP HTTP transport bounds slow request bodies (30s) and idle keep-alives
  (120s). Long-lived Streamable HTTP and SSE responses are unaffected — no
  write deadline is set, deliberately.
- `--deliver` streams to disk rather than buffering the whole result in memory,
  and each run now spools through a unique temporary file, so concurrent
  deliveries to the same target cannot corrupt each other.

### Security
- Credential-shaped strings are redacted before error bodies are truncated.
  A key straddling the 200-byte cap was previously cut down to a prefix the
  redaction pattern no longer matched, and that fragment was printed. Error
  bodies are also truncated on UTF-8 rune boundaries now, so a multi-byte
  character at the cap is no longer split into invalid UTF-8.
- Library content returned through the MCP command mirror is now framed as
  data rather than instructions. Item titles, abstracts, notes, tags, and
  annotations are authored by anyone who can write to the library (a shared
  group, a downloaded PDF's metadata) and reached the host model in the same
  channel as operator instructions, unlabelled. Opaque output — export blobs,
  rendered tables — is wrapped in a nonce-delimited data block with an explicit
  "not instructions" preamble, and C0/DEL control bytes are neutralized on that
  path (JSON results are unaffected: `encoding/json` already escapes them, and
  they keep their exact shape so hosts can still parse them). The framing also
  covers failed and panicking commands, which emit partial library content.
  This is mitigation, not a boundary — the control that holds is the write
  gate above.

## [0.13.1] — 2026-07-27
### Fixed
- In-process MCP mirrored commands and workflow-run steps now restore
  process-global CLI state (output flags, `--group` scope) even when a command
  panics — restoration is deferred instead of running only on the non-panic
  path — and a panicking mirrored command returns an MCP error result carrying
  the captured output instead of crashing the server.

### Security
- Docs CI installs the documentation toolchain from a hash-pinned lock
  (`docs/requirements.lock.txt`, `pip install --require-hashes`), closing the
  one third-party fetch that lacked a content-digest check.
  `docs/requirements.txt` stays the human-edited source; regenerate the lock
  on version bumps with the uv command noted there.

### Removed
- Deleted the retired CLI Printing Press input spec (`spec.yaml`) — the generator was
  retired 2026-07-08 with no regeneration path, and the spec was kept only as
  coverage-reference data. Endpoint coverage now lives in the matrix in
  `dev/zotero-api-coverage.md`; stale reprint references in `AGENTS.md`, the coverage
  doc, and the diagrams skill were cleaned up.

## [0.13.0] — 2026-07-23
### Added
- `items tags add --automatic` writes new tags as Zotero automatic tags
  (type 1); `items tags remove --automatic-only` removes only matching type-1
  tags. Both carry `tag_type` through preview, journal, write-through, and
  undo, so callers can manage namespaced automatic tags without retyping or
  deleting a same-name manual tag.

## [0.12.0] — 2026-07-21
### Changed — breaking
- **More paths now fail loud instead of silently degrading.** Extending the 0.10.0/0.11.0 degraded-exit contract: `export` lockfile builds error on unkeyed/unhashable rows (previously the integrity set silently shrank), `groups inspect` exits non-zero on config-load errors, malformed duplicate-keys JSON is a hard error rather than an empty candidate set, import manifest builds propagate path-resolution failures, and default/demo DB path resolution surfaces `UserHomeDir` errors through every caller. Scripts keying on a `0` exit from these must inspect the error.

### Fixed
- MCP `sql`/`context` handlers surface column-read and marshal errors instead of returning empty or corrupt success payloads; the desktop connector includes body-read errors on non-200 responses; dead store accessors that swallowed scan errors are deleted.

## [0.11.0] — 2026-07-20
### Added
- Local read-parity coverage extended (ADR-0002 scope): `resolveRead` now routes `annotations` search/timeline/export and `items` collections-of/note-template/fulltext against the synced local store, and `--refresh` vs `--data-source local` conflicts are rejected explicitly instead of silently preferring one source.
- The MCP mirror surface (`ZOTIO_MCP_SURFACE=mirror`) now exposes the endpoint commands that were missing from it (`collections_create`, …), bringing the per-command mirror back in line with the CLI command tree (golden regenerated). `workflow run` failed-step checkpoints are resumable over MCP, archive pagination carries real Zotero keys through `start`/`limit`, and capability metadata reports per-command safety.
- Install & packaging: the README install story is now per-OS tabbed (macOS/Linux/Windows/Prebuilt/From-source), documenting the previously undocumented Linux distro packages (`.deb`/`.rpm`/`.apk`) and the Windows Scoop bucket.

### Changed — breaking
- **More commands now exit non-zero on partial failure instead of a silent `0`.** Extending the 0.10.0 degraded-exit contract: `watch` exits non-zero when it stops without a successful sync cycle, `vault push`/`sync` exit degraded on unreadable/partial content, and JSONL `import`/import-apply exit non-zero on per-record failures. Scripts keying on a `0` exit from these must inspect the error/warnings.
- **`items create/update/delete/restore` are now preview-by-default; mutation applies only under the resolved apply mode.** A bare `items create` (and the update/delete/restore paths) renders a dry-run preview rather than applying immediately; scripted/agent callers must pass the apply flag. `items update`/`delete` also require a `version` (or `--dry-run`) up front.
- **`collections create` now accepts an object *or* an array of objects on stdin** (a non-object/array payload is rejected) and threads `parentCollection` (including `parentCollection:false` for top-level). Callers that relied on single-object-only parsing are unaffected; those parsing the response should expect the array-payload contract.
- **`/collections/top` no longer resolves the literal segment `top` as a local collection key** — it now returns an explicit unsupported-local-scope error (ADR-0002).
- **Homebrew distribution migrated from a formula to a cask** (`brews` → `homebrew_casks`). `brew install orgmentem/tap/zotio` still works on macOS and now installs both `zotio` and `zotio-mcp` (with a quarantine-stripping post-install hook), but **casks are macOS-only** — Linuxbrew is no longer a supported install path; Linux users use the `.deb`/`.rpm`/`.apk` packages.

### Fixed
- Local resolver: the get-by-ID fallback now `url.PathUnescape`s the path segment before using it as the store key (percent-escaped tag names previously missed) and wraps malformed-escape errors instead of passing them through.
- Dry-run isolation: `items move`, `tags add`/`remove`, and file `import` (including the `--via connector` route) short-circuit before client creation and version-precondition/desktop-connector fetches, and write clients skip hybrid route resolution (`keys/current`) under `--dry-run` — so a preview never touches the network or resolves a write target.
- Local store: pure reads open the store read-only and migration-free (writable reopens only for ORCID evidence and write-through mirrors); negative `limit`/`start` are rejected; completed-but-empty syncs return `[]` rather than a missing-data error; keyed single-object live reads are write-through cached; and store-open failures now surface contextually in `import scan` and `items summarize`.
- Error propagation across the read/sync paths: sync page-decode and empty-envelope classification, checkpoint-read propagation, `--full` cursor reset, store `ListIDs`/`ResolveByName` scan errors, `search` decode errors, and `items enrich` local-read fan-out failures are no longer swallowed.
- Assorted correctness: CrossRef empty-envelope rejection, trashed PDFs excluded from `import` coverage, `feedback list` surfaces corrupt journal lines, demo seeding propagates sync-state errors, MCP archive status propagates scan failures, `AdaptiveLimiter` releases slots for cancelled waiters, external fetch reuses memoized transports, `export` honors an explicit local data source, and `items summarize` fulltext uses a streaming, parent-scoped join.
- Contracts/retry: the safe-retry predicate now only retries idempotent requests — GET/HEAD, or writes carrying a `Zotero-Write-Token` or an RFC conditional precondition (`If-Unmodified-Since-Version`/`If-Match`/`If-None-Match`) — so a rate-limited (429) or transport-failed non-idempotent write is no longer blindly retried; `export` gains pagination with scope-fingerprinted resume, CSL-JSON output is a single array, `items recent` pages the full candidate set, and linked-url PDF `contentType` is set.
- CI now gates releases on the tagged commit: `go test ./...` runs before GoReleaser, the test matrix adds `macos-latest` and `-race`, a cross-build job compiles/vets windows/darwin/linux, vuln scanning moved to a weekly cron, and local git hooks (`make hooks`) enforce identity/gofmt/vet at commit and merge/am time.

## [0.10.0] — 2026-07-18
### Added
- Opt-in release-update discovery, surfaced in `zotio doctor`. Disabled by default — a nil `[updates]` config section means no checks; `zotio init` offers to enable it, and `doctor` then reports when a newer public release is available with a channel-appropriate upgrade hint (Homebrew vs. source build). The check is one anonymous GET to the public GitHub releases endpoint, cached in the data dir and rate-limited to once a day; it collects no user data, and every network/cache/decoding failure is soft (you get the last cached result or nothing, never a surfaced error).
- Per-command context propagation on the CLI path: the root command runs under the interrupt context and each command's `cmd.Context()` is seeded into the HTTP client (`Client.SetContext`), so per-command deadlines and MCP request cancellation now abort in-flight Zotero/provider requests — previously only process-level Ctrl-C/SIGTERM did.
- Brand: the README header wordmark (`logo-wordmark.svg`, `logo-wordmark-dark.svg`) is now an animated SVG. On a calm ~10s loop the ring draws on, the z snaps into place, the wordmark rises in, and the gold i-dot rolls along the ring rim, wakes up, realises it is off its mark, leaps into the break with a squash landing, blinks, and gives a little left-eye wink before settling. The ring now tracks the wordmark's ink/paper text color per theme (ink on light, paper on dark) while the z keeps a fixed indigo identity (a lighter `#6366F1` in the dark variant, matching the docs' own dark-mode indigo token, since the light-mode hex reads too flat against a dark background) — mirroring sister project *papio*'s ring-tracks-text / letterform-carries-the-brand-hue split. Pure CSS keyframes inside the SVG (no scripts or SMIL, safe for GitHub's `<img>` rendering); the resting state is identical to the prior static logo and `prefers-reduced-motion: reduce` shows it with no animation. The static standalone icon (`logo.svg`) gets the same ink-ring/indigo-z split; `logo-mono.svg` (the flat header-bar mark, always rendered on `mkdocs.yml`'s indigo `primary` background) intentionally keeps its single flat color.

### Changed — breaking
- **Read/report commands now exit non-zero (13, "degraded") with a machine-readable `warnings[]` instead of silently succeeding while dropping errors.** `vault push`, the `doctor` cache report, `import scan`, `items summarize`, `export`, and `collections export` previously omitted unreadable notes/rows/attachments/PDFs (or a truncated write) and still exited `0`; they now surface the failure and exit `13`. Scripts and agents that keyed on a `0` exit from these commands must treat `13` as "completed with warnings" (inspect `warnings[]`) rather than a hard failure.

### Fixed
- Swallowed errors are now surfaced across the read, write, sync, and MCP paths (35 static-audit findings over two passes). Writes fail closed: `items update`/`delete` abort on a failed version read instead of masking it behind a later 428 (delete keeps the 404 idempotent no-op); `workflow archive` stops advancing its cursor and exits non-zero on per-resource failures; fulltext sync and `tail` no longer advance the checkpoint past a fetch/persist/delivery failure; a store upsert fails its transaction on an FTS-index error so a committed row is always searchable; and an applied mutation whose journal write fails reports degraded rather than claiming reversibility. MCP argument serialization is fixed too: array flags serialize as repeated `--flag` pairs (facade, mirror, and `workflow_submit`), explicit `false` bools render `--flag=false`, the shell arg parser handles backslash escapes and single quotes, and the `sql` tool always checks `rows.Err()`.
- Local-mirror writes are now version-monotonic: a strictly-older Zotero version can no longer clobber a newer local row (the FTS rebuild is skipped when the row is retained, keeping the index consistent), and the library-version checkpoint takes `MAX(existing, incoming)` so a slower concurrent `sync`/`tail` cannot regress it. Closes an out-of-order live-read regression, a `tail` cursor regression, and a data-loss vector under concurrent sync; equal/newer and versionless payloads still update, preserving idempotent re-sync.
- Assorted correctness and concurrency-safety fixes: the `QueryItems` FTS join is scoped by `resource_type` so a same-keyed collection/tag/search row can no longer surface or duplicate an item; a `query:` scope now enumerates the full cohort (a negative limit means unlimited) instead of capping at 50; ORCID sidecar upserts route through a write-serialized path; cache and profile writes use a unique temp file plus atomic rename so a concurrent reader never observes truncated JSON; and the MCP orchestration tree builds under the same lock command execution holds, so `command_search` cannot race `command_run` on package-global output flags.
- MCP `capabilities` and `analytics` now return their output through the command writer instead of `os.Stdout`, so in-process MCP execution captures the payload (previously empty) and no longer leaks it to the server process stdout.

## [0.9.0] — 2026-07-15
### Added
- `workflow run` is now transactional: without `--yes` it renders one consolidated preview (mutating steps are forced to `--dry-run`; read-only steps run normally), a single `--yes` on `workflow run` is the one approval for every step (specs that embed their own `--yes`/`--dry-run` are rejected), every step applied under that approval records its journal entry with a shared `workflow_run_id` (`journal list --workflow <id>` filters to one run), and an interrupted apply leaves a `<spec>.checkpoint.json` sidecar so `workflow run --yes --resume` continues where it stopped (spec-hash-verified, succeeded steps skipped, same run id) — re-running without `--resume` while a checkpoint exists is refused.
- `workflow run` specs are now expressive: top-level `vars` with `${vars.NAME}` placeholders in step args (overridable per run with repeatable `--var NAME=value`; undeclared names are refused), inter-step data-flow — a named step's captured output is addressable as `${steps.NAME.output}` in later args and pipeable into a later step's stdin with `"stdin_from"` (so `library health --json` can feed `items enrich --keys-from -` as one workflow) — and per-step conditionals via `"when": {"step": ..., "is": "ok"|"failed"|"skipped"}`. All references are validated at load time (unknown/forward references and malformed placeholders are rejected loudly); the resume checkpoint (schema v2) records resolved variables and completed-step outputs, so `--resume` refuses a changed `--var` set and cross-interruption data-flow keeps working.
- Workflows can now be triggered and agent-submitted: `watch --workflow <spec.json>` runs a workflow after every successful sync cycle and `tail --workflow <spec.json>` runs one only after a poll cycle that emitted change events (quiet when nothing changed) — triggered runs preview unless the invocation carries `--yes`, a trigger failure never stops the loop, and a failed applied run leaves its checkpoint so later applied triggers refuse loudly until resumed; the MCP server gains a dedicated `workflow_submit` tool (both facade and mirror surfaces) that accepts an inline validated step schema — each step names a mirrorable command and is checked against the same per-command safe-flag allowlist as `command_run`, closing the bypass that kept `workflow run` MCP-hidden — then executes through the transactional runner (preview unless `yes`, one journal run id, temp spec and checkpoint always cleaned up; failed applies are re-submittable, not resumable).
- New `library prisma` reports PRISMA 2020 identification-stage counts for a screening corpus from the synced local store: records identified with a per-source-database breakdown (Zotero's libraryCatalog provenance), duplicate records removed (DOI + normalized-title detectors with cross-detector cluster merging so double-flagged pairs count once), and records after deduplication — the input to screening — scoped to a collection or tag via `--scope`, with a `prisma` JSON block that maps one-to-one onto the flow-diagram boxes; screening itself stays out of scope by design (Rayyan/ASReview own it — the wedge is arriving there with a certified, deduped, counted corpus).

### Changed — breaking
- **`workflow run` is now preview-by-default.** In 0.8.0 `zotio workflow run <spec>` executed every step immediately; it now renders one consolidated dry-run preview and applies only with an explicit `--yes` on the `workflow run` command. Specs that embed their own per-step `--yes`/`--dry-run` are rejected at load — the workflow owns approval. Scripts or agents that relied on `workflow run` applying without `--yes`, or on step-level approval flags inside a spec, must pass `--yes` to `workflow run` and drop the step-level flags.

### Fixed
- MCP-applied mutations now record journal entries and write through to the local mirror. Since the `command_run` facade shipped (0.7.0) the `zotio-mcp` server never installed the journal/mirror hooks (only `cli.Execute` did), so writes applied over MCP left no audit trail and could leave the `search`/`sql` tools reading stale local state until the next sync; the server now installs them at startup, covering both `command_run` and `workflow_submit`.

## [0.8.0] — 2026-07-12

### Added
- `items similar <itemKey>` ranks locally similar items with explainable signals — Jaccard overlap on shared collections (0.30), tags (0.25), and creators (0.10), an exact-match venue signal (0.10), plus synced-fulltext rare-word overlap (0.25). Deterministic, offline, no embeddings; every hit carries human-readable "why" reasons, per-signal scores in `--json`, and `--limit`/`--min-score` filters. Complements `items related` (explicit relation edges) with discovered similarity. Requires a synced local store (`zotio sync`; text signal needs `zotio sync --fulltext`).
- `items enrich --missing-pdf` can now download the open-access PDF instead of only linking it: `--attach-mode linked-url|linked-file` (default `linked-url`, unchanged behavior). `linked-file` downloads the Unpaywall-resolved PDF to `--pdf-dir` — content-type check (`application/pdf`, `application/octet-stream`, or absent), `%PDF-` magic-header validation, 100 MiB streaming cap, non-public destination addresses rejected at dial time, never clobbers an existing file — and creates a `linked_file` child attachment. Downloads happen only at apply time; preview names the mode and destination. Stored (imported-file) retro-attachment waits on the deferred Web API upload protocol and is refused with that reason.
- Colored terminal output is now on by default at a TTY (previously gated behind `--human-friendly`): bold card titles, dim labels and timestamps, cyan item types. Kill switches unchanged — `--no-color`, `NO_COLOR`, and `TERM=dumb` always win; piped output still auto-switches to JSON, so agents are unaffected. `--human-friendly` now forces color on for non-TTY output.
- `search` renders human-readable cards/tables at a terminal like the other list commands, instead of dumping raw JSON envelopes.

### Fixed
- `tags list` no longer warns "8/8 tags items skipped (no extractable ID field found)" on every run: the store and sync each had their own resource ID-override map and the store's copy was empty, so `UpsertBatch` could never key tags by name. There is now one shared map, which also means live tag lookups are write-through cached for offline use instead of silently dropped.
- Synced local reads no longer surface stale live copies of items moved to Zotero's trash. Store schema v4 atomically reconciles `items`/`items-trash` by Zotero object version (trash wins ties), migrates existing stores and removes stale FTS rows; selecting `items` for sync now also fetches `items-trash`. `items trash --data-source local` now reads the correct resource, preserves Zotero's `dateModified` ordering before `--start`/`--limit`, and distinguishes synced-empty libraries from unsynced stores.
- Outbound HTTP policy now rejects cross-origin redirects for fixed metadata providers and Zotero Web API requests, refuses every Connector redirect, enforces public-IP checks at the actual dial (including IPv4-mapped IPv6 forms), and prevents injected HTTP clients or redirect callbacks from weakening those invariants. `/keys/current` responses are capped at 1 MiB.
- Container builds now stamp an explicit version and pin both base images by digest; Official MCP Registry publication verifies the pinned publisher's SHA-256 before OIDC execution and runs in a separately recoverable post-release job.
- Human tables and cards now align on display width: ANSI style codes no longer skew tabwriter padding, East Asian wide runes count as two columns, and the card label column was off by one for the longest label. Cell truncation is rune-safe (no more mojibake on long non-ASCII titles).
- Nested Zotero objects in card output render domain summaries instead of raw JSON: tags show the tag name, creators show "First Last" (annotated with non-author roles); the previous generic summarizer targeted shop-order shapes (`qty`/`price`/`Side1`) that never occur in Zotero payloads.
- Card and table field order is deterministic: fields sort alphabetically within priority tiers instead of following map iteration order, which shuffled output between runs.

## [0.7.0] — 2026-07-10

### Added
- `zotio-mcp` now reports its build version via `--version`, the MCP server's version field, and the startup banner (previously unversioned); the release workflow fails if either binary stops reporting the tag.

### Fixed
- Better BibTeX citekeys are now also read from the `citationKey` data field the BBT plugin exposes via the local API — previously only pinned `Citation Key:` Extra lines were recognized, so libraries with dynamic (unpinned) keys got a false `better_bibtex` precondition refusal from `items bibcheck` and empty results from `items citekey-conflicts`; `items find --citekey` matches the field too.
- `import discover` no longer aborts the whole chase when one source item's provider fetch fails (for example OpenCitations returning an oversized response for a heavily-cited paper): the failure is recorded per source in the summary and the remaining sources proceed; the run only errors when every source fails. OpenAlex forward pagination now requests only `id,doi`, keeping pages of heavily-cited works under the response cap.

### Changed — breaking
- **Removed the 28 typed spec-derived MCP endpoint tools** (`collections_*`, `items_get/list`, `schema_*`, `tags_*`, …). They were frozen at generator retirement, bypassed the CLI's mutation gates and fixes (e.g. the `schema` library-prefix 404), and already rejected writes. The CLI command tree is now the single MCP source of truth: the `zotio-mcp` server exposes framework tools (`context`/`search`/`sql`) plus the `command_search`/`command_run` facade by default, or the per-command mirror via `ZOTIO_MCP_SURFACE=mirror`. **Hosts pinned to the old typed tool names must switch to `command_run`** (facade) or the mirror surface. See `notes/adr/0003-retire-typed-mcp-endpoint-tools.md`.

## [0.6.0] — 2026-07-10

### Added
- `items related <itemKey>` lists an item's relation edges from the synced store — outgoing and incoming, predicate-tagged (`dc:relation`, `owl:sameAs`, …), preserving cross-library and off-store targets as external edges; also exposed as the MCP resource `zotero://items/{key}/related`.
- `creators audit` inventories creator-name variants in three confidence tiers (exact-after-normalization, compatible initials, ambiguous surnames) with canonical candidates and the shared findings envelope; `--orcid` corroborates variants against Crossref author ORCIDs, persisted in a local-only sidecar (never written to Zotero).
- `creators audit fix` renames creator variants preview-first: exact-normalization variants are auto-planned, initial-vs-full variants only via explicit `--map "J. Smith=John Smith"`, ambiguous variants never; applies as full-creators-array PATCHes with version preconditions (journaled; not undoable).
- `import discover --scope <expr>` chases citations backward (`--direction backward`, default), forward, or `both` via OpenCitations/Semantic Scholar/Crossref/OpenAlex, dedupes against the library (DOI and normalized title) before emitting, and writes ranked, provenance-tagged entries (`discovery.direction/provider/count/cited_by_keys`) into a reviewable import manifest for `import apply`.
- Import manifests are now schema v2 (optional per-entry `discovery` provenance); v1 manifests remain readable.
- External metadata-provider requests (OpenCitations, Semantic Scholar, Crossref, OpenAlex) used by `import discover` and `collections gaps` are cached for 7 days under the user cache dir; `--no-cache` bypasses.

### Fixed
- `items enrich --yes` no longer replaces the item's entire Extra field with the provenance line — existing Extra content (Better BibTeX `Citation Key:` lines, user notes) is preserved and the provenance line is appended; the mutation preview now shows the Extra change, and same-day re-runs do not duplicate the line.

## [0.5.0] — 2026-07-09

### Added
- `items bibliography` renders a scope-wide formatted bibliography in any CSL style, server-side via the Web API (`--scope`, `--style`, chunked at 50 keys per request).
- `items bibcheck` accepts multiple manuscripts, flags cited items missing citation-core fields (`incomplete_citation` findings with file:line evidence), emits the canonical findings envelope in JSON, and gains `--fail-on <high|any|none>` (exit `11`) alongside the existing `--fail-on-unknown`.
- `export snapshot verify <lockfile>` classifies drift against the current library as added/removed/changed/touched by comparing the recorded content SHA-256 — version-only churn is `touched`, never drift; `--fail-on-drift` exits `11`.
- Diagnostics (`library health`, `items audit`, `vault audit`, `items citekey-conflicts`, `items duplicates`, `items enrich --validate`, `items preprint-check`) emit a shared `findings` array (kind/severity/item_key envelope), and `--keys-from` ingests it: `zotio library health --json | zotio items enrich --missing-doi --keys-from -` now composes directly.
- **Package distribution expanded** — tagged releases now publish a Scoop manifest to `OrgMentem/scoop-bucket` (`scoop bucket add zotio https://github.com/OrgMentem/scoop-bucket && scoop install zotio`), open a WinGet manifest PR (`winget install OrgMentem.zotio`), and attach Linux `.deb`/`.rpm`/`.apk` packages; Homebrew (`brew install orgmentem/tap/zotio`) covers macOS and Linux.

### Changed
- `library wrapped --card` gains `--card-style overview|rhythm|picks|cycle`: three share-card layouts (overview: hero + type mix + highlights; rhythm: streak/busiest-day/weekday stat blocks with a large labeled month chart; picks: deep cut, most annotated, top tag, ranked venues/authors) plus `cycle`, a single SVG that crossfades through all three with CSS keyframes (works in GitHub READMEs, honors prefers-reduced-motion). The README embeds the cycling card instead of a terminal GIF.
- The demo library fixture gains a 4-day addition streak and a 2-item busiest day in June 2026 so sandbox wrapped output exercises every highlight.
- The wrapped SVG share card is redesigned to match the terminal overhaul: gradient background with accent strip, hero counter with annotation/streak chips, a full-width type-mix ratio bar with legend, a Highlights list (deep cut, most annotated, busiest day, top tag), peak-highlighted month chart, severity-colored PDF-coverage meter, and a "computed locally" footer. Sections with no data are omitted.
- `which` renders through the styled table path (bold headers, aligned display-width columns, clipped cells) instead of raw `%-24s` formatting; the README tour now closes on `which 'undo a bad edit'` so retraction checking isn't shown twice across the demo media.
- `library wrapped` redesigned: hero counters, monthly bars with a highlighted peak, a stacked type-mix ratio bar with color legend, a Highlights block (busiest day, favorite weekday, longest streak, deep cut, hot-off-the-press count, most-annotated item, top tag), full first-author names ("LeCun, Yann"), severity-colored PDF-coverage bar, and a share-card hint. The SVG card gains a streak/busiest-day footer. JSON output is additive (`highlights` object); existing fields unchanged.
- `items audit` and `tags audit` summaries render through the styled table path instead of raw tabwriter/markdown headings; table headers show `DATE ADDED` instead of `DATE_ADDED`; provenance lines are dim and pluralize correctly ("1 result").
- The write-safety diagram's flow arrows are consistent and orthogonal (no more bezier that appeared to route REFUSE into APPLY); gate annotations no longer clip.
- `library stats` renders proportional bar charts with aligned counts instead of bare tabwriter columns.
- `printTable` commands (`retract-check`, `bibcheck`, `groups`, `which`, importer listings) render through the width-aware styler: bold headers, dim keys/dates, severity-colored STATUS cells (red retracted, yellow correction, green ok), and cells clipped to 48 columns so rows stay terminal-sized (JSON output keeps full values).
- Demo GIFs re-recorded against the styled output; the docs/README tour now walks search, duplicate detection, stats, and goal resolution.
- `--deliver` now delivers rendered reports when a quality or freshness gate fails (exit `11`/`12`) — previously the report was dropped exactly when a CI consumer needed it. Usage and config errors still skip delivery, and a delivery failure never masks the command's exit code.
- Export snapshot lockfiles record each item's title and normalized content SHA-256.

### Changed — breaking
zotio is pre-1.0, so these ship in a minor release without a major-version signal. Scripted and agent consumers should review before upgrading:
- **Precondition enforcement replaces silent empty-success.** A command whose declared `requires` (synced store, live local API, Better BibTeX, desktop connector) is unmet now refuses with a structured `precondition_unmet` envelope and **exit `9`** instead of returning empty results with exit `0`. Scripts that treated an empty result as success will now observe a non-zero exit. MCP `command_search`/`command_run` command detail now carries `operation`/`requires`/`destructive`.
- **Diagnostic JSON shapes replaced by the canonical findings envelope** for `items citekey-conflicts`, `vault audit`, `items enrich --validate`, and `items preprint-check`. Consumers parsing the old per-command shapes must switch to the shared `findings` array. (`items audit` and `items duplicates` keep their existing fields and add `findings` alongside — non-breaking.)
- **`items cite --style <csl-id>` renders named CSL styles through the Web API** instead of silently falling back to Zotero's default style, and **refuses with exit `9` without an API key**. Scripts relying on the silent default-style fallback now fail loudly rather than emitting wrong-style output.

## [0.4.0] — 2026-07-09

### Security
- Redirect handling now strips the Zotero API key/Authorization header on any scheme-or-host change (previously an https→http downgrade on the same host kept the credential).
- Webhook delivery (`workflow run`, `watch --health`) and feedback submission now validate and dial the destination IP together, closing a DNS-rebinding SSRF gap where the resolved address could change between validation and the request.
- The local SQLite mirror and the mutation journal are now created with private permissions (`0700` directories, `0600` files, with a defensive `chmod` on pre-existing paths), matching the existing API response cache.
- `zotio-mcp --mcp-auth-token <value>` now refuses a literal token (visible in `ps`/shell history) with guidance; use the new `--mcp-auth-token-file` or `ZOTIO_MCP_TOKEN` instead.
- `zotio doctor` redacts userinfo passwords and token-like query parameters (`token`, `key`, `api_key`, `secret`, `password`, `auth`) from the reported base URL.
- OpenAlex abstract reconstruction (`items enrich`) rejects out-of-range word positions instead of sizing an allocation directly from provider-controlled input.
- Terminal table/card output strips C0 control bytes and DEL from synced item metadata, closing an ANSI/OSC terminal-escape injection path.
- The MCP `sql` tool now runs under a 15s deadline with a 5000-row cap (`{rows, truncated, row_limit}` response envelope); `sql` and `search` results are now clamped through the same response-budget limit as typed MCP tools.

### Fixed
- The API response cache key now includes request headers, so header-varying `GetWithHeaders` calls no longer collide.
- `collections move` now requires `--yes` to apply (preview makes no HTTP call) and sends a version-checked write, matching `items move`.
- `tags audit fix --max-changes` now counts actual per-item writes instead of tag aliases, so a popular alias can no longer slip thousands of writes past a small approved cap.
- The `sync` worker pool now checks for cancellation immediately after dequeuing a resource, so a canceled sync can no longer start another long resource pass.
- `sync` NDJSON events are now built with `encoding/json` instead of hand-escaped strings; control characters or backslashes in error messages no longer corrupt the event stream.
- `vault` sync now recognizes CRLF frontmatter delimiters, fixing key extraction and duplicate notes on Windows-synced vaults.
- `tail`'s file sink now creates missing parent directories instead of silently dropping events.
- The connector client no longer disables the shared HTTP client's timeout as a side effect of a single recognition request; its 2xx response reads are now capped instead of unbounded.

### Changed
- MCP server environment variables were renamed: `PP_MCP_SURFACE` → `ZOTIO_MCP_SURFACE` and `PP_MCP_TRANSPORT` → `ZOTIO_MCP_TRANSPORT`. The old `PP_*` names are no longer recognized.
- Cobra command annotation keys surfaced through `agent-context` were renamed from the `pp:` prefix to `zotio:` (e.g. `zotio:endpoint`, `zotio:method`, `zotio:path`, `zotio:destructive`).

### Removed
- CLI Printing Press generator scaffolding was retired: generation provenance (`.printing-press.json`), the patch catalog (`.printing-press-patches.json`, with history in git), vendored press dev skills, and the `Generated by CLI Printing Press ... DO NOT EDIT` headers on 97 hand-maintained Go files. The project is fully hand-maintained.
- Source comments, filenames, notes, and CI configs no longer reference the maintainer's local review tooling: patch markers and tracking IDs were scrubbed, and the README bootstrap attribution sentence was removed.

## [0.3.0] — 2026-07-08

### Added
- `library health --baseline <path>` compares the current findings with a saved baseline; a missing file is treated as an establishing run with zero new findings, and baseline-mode human output reports `New since baseline: N (resolved M)` or `Baseline established (N findings recorded)`.
- `library health --write-baseline <path>` atomically writes schema-versioned baseline JSON with an RFC3339 `generated_at`, the selected preset, and sorted finding identities shared with `watch --health`.
- `library health --fail-on-new <critical|high|info|any>` gates only findings that are new since `--baseline`; it is a usage error without `--baseline` and exits `11` when a new finding meets the threshold.
- `library health --report <path>` writes the full JSON health report sidecar in both human and badge modes, while the existing `--badge --json` conflict remains unchanged.
- `library health --fail-on none` disables the absolute findings gate, overriding the preset default so delta-only CI can combine `--baseline`, `--write-baseline`, and `--fail-on-new`.

## [0.2.0] — 2026-07-07

### Added
- **`zotio demo` — zero-setup trial sandbox.** Seeds a bundled sample library (34 classic papers — including one genuinely retracted — with duplicates, citekey conflicts, tag drift, annotations, and a reading queue) into a separate `demo.db`; `ZOTIO_DEMO=1` reroutes any command to the sandbox with a pristine, key-less config that never touches the real store, config file, or credentials.
- **Recorded demos** — VHS tapes (`docs/tapes/`, `make demos`) render deterministic GIFs of the hero features against the demo sandbox; embedded in the README and docs site.

### Changed
- `reading-list` now supports `--data-source local` read parity (works offline from the synced store — and in the demo sandbox).

## [0.1.2] — 2026-07-07

### Added
- **MCPB bundles for Claude Desktop** — every release now ships per-platform `zotio-mcp_<version>_<os>_<arch>.mcpb` bundles (manifest + binary, one-click install).
- **CI guide** on the docs site — [CI for your bibliography](https://orgmentem.github.io/zotio/guide/ci/): the GitHub Action, manuscript gating, badge publishing, exit codes.
- Grouped, conventional-commit release notes (goreleaser changelog) and this curated CHANGELOG.

### Changed
- Install documentation now leads with the first-party channels: `brew install orgmentem/tap/zotio`, signed release binaries, and build-from-source — replacing broken external installer links.
- MCPB manifest refreshed: MIT license, OrgMentem authorship, release-pinned version, brand-consistent display name.
- Zotero trademark disclaimer added to the README, docs footer, and companion action.

## [0.1.1] — 2026-07-07

### Added
- Automatic Homebrew tap publishing on tagged releases (scoped `HOMEBREW_TAP_GITHUB_TOKEN`; formula lands in `Formula/`).
- Live bibliography badge on the README — the docs deploy syncs the maintainer's real library and publishes shields.io endpoint JSON (weekly refresh).

### Fixed
- Honest Homebrew formula description (removed print-time overclaim).
- goimports grouping and test-file permissions flagged by CI.

## [0.1.0] — 2026-07-07

First tagged release: the trust-and-automation layer for Zotero.

### Added
- **Library trust** — `library health` (ranked, CI-gateable report with `--for` presets, `--fail-on` exit-code gate, shields.io `--badge`), `items retract-check` (Crossref Retraction Watch data; opt-in health gate via `--check-retractions`), `items duplicates` + `resolve`, `tags audit` + `fix`, `items audit`, `schema drift`, `collections gaps` (citation-graph gap analysis via OpenCitations/Semantic Scholar).
- **Safe writes** — one preview-first mutation engine behind every write (`--dry-run`/`--yes`, version-guarded PATCHes), reviewable import (`import scan → resolve → apply`, plus `import doi|pmid|arxiv|isbn`), `items enrich` (CrossRef/OpenAlex/Semantic Scholar/Unpaywall, `--validate`), `items preprint-check` + `fix`, append-only `journal` with `journal undo`.
- **Manuscript side** — `items bibcheck <manuscript>` resolves `\cite{}`/pandoc `@citekeys` against the library (`--fail-on-unknown`), `items citekey-conflicts`.
- **Agent surface** — `zotio-mcp` MCP server, machine-readable trust plane (`agent-context`, `capabilities`, freshness), `items summarize` bounded context bundles, `zotio which` goal-to-command resolution.
- **Sync & automation** — local SQLite mirror (`sync`, `watch`, `--health` drift notifications with webhook delivery), reproducible `export snapshot` with content-hash lockfile, `workflow run`.
- **Reading & PKM** — two-way Obsidian/Logseq `vault` sync with conflict-safe write-back, `annotations export`/`timeline`, `reading-list`, `items note-template`, `library wrapped` year-in-review with shareable SVG card.
- **Onboarding** — `zotio init` guided setup (Zotero detection, local API, key, first sync, health check).
- Release engineering: goreleaser builds for 6 platforms, cosign-signed checksums, SBOMs, Homebrew tap.

[Unreleased]: https://github.com/OrgMentem/zotio/compare/v0.37.1...HEAD
[0.37.1]: https://github.com/OrgMentem/zotio/compare/v0.37.0...v0.37.1
[0.37.0]: https://github.com/OrgMentem/zotio/compare/v0.36.0...v0.37.0
[0.36.0]: https://github.com/OrgMentem/zotio/compare/v0.35.0...v0.36.0
[0.35.0]: https://github.com/OrgMentem/zotio/compare/v0.34.0...v0.35.0
[0.34.0]: https://github.com/OrgMentem/zotio/compare/v0.33.0...v0.34.0
[0.33.0]: https://github.com/OrgMentem/zotio/compare/v0.32.0...v0.33.0
[0.32.0]: https://github.com/OrgMentem/zotio/compare/v0.31.0...v0.32.0
[0.31.0]: https://github.com/OrgMentem/zotio/compare/v0.30.0...v0.31.0
[0.30.0]: https://github.com/OrgMentem/zotio/compare/v0.29.0...v0.30.0
[0.29.0]: https://github.com/OrgMentem/zotio/compare/v0.28.0...v0.29.0
[0.28.0]: https://github.com/OrgMentem/zotio/compare/v0.27.0...v0.28.0
[0.27.0]: https://github.com/OrgMentem/zotio/compare/v0.26.0...v0.27.0
[0.26.0]: https://github.com/OrgMentem/zotio/compare/v0.25.0...v0.26.0
[0.25.0]: https://github.com/OrgMentem/zotio/compare/v0.24.0...v0.25.0
[0.24.0]: https://github.com/OrgMentem/zotio/compare/v0.23.0...v0.24.0
[0.23.0]: https://github.com/OrgMentem/zotio/compare/v0.22.1...v0.23.0
[0.22.1]: https://github.com/OrgMentem/zotio/compare/v0.22.0...v0.22.1
[0.22.0]: https://github.com/OrgMentem/zotio/compare/v0.21.0...v0.22.0
[0.21.0]: https://github.com/OrgMentem/zotio/compare/v0.20.1...v0.21.0
[0.20.1]: https://github.com/OrgMentem/zotio/compare/v0.20.0...v0.20.1
[0.20.0]: https://github.com/OrgMentem/zotio/compare/v0.19.0...v0.20.0
[0.19.0]: https://github.com/OrgMentem/zotio/compare/v0.18.0...v0.19.0
[0.18.0]: https://github.com/OrgMentem/zotio/compare/v0.17.0...v0.18.0
[0.17.0]: https://github.com/OrgMentem/zotio/compare/v0.16.1...v0.17.0
[0.16.1]: https://github.com/OrgMentem/zotio/compare/v0.16.0...v0.16.1
[0.16.0]: https://github.com/OrgMentem/zotio/compare/v0.15.0...v0.16.0
[0.15.0]: https://github.com/OrgMentem/zotio/compare/v0.14.0...v0.15.0
[0.14.0]: https://github.com/OrgMentem/zotio/compare/v0.13.1...v0.14.0
[0.13.1]: https://github.com/OrgMentem/zotio/compare/v0.13.0...v0.13.1
[0.13.0]: https://github.com/OrgMentem/zotio/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/OrgMentem/zotio/compare/v0.11.0...v0.12.0
[0.11.0]: https://github.com/OrgMentem/zotio/compare/v0.10.0...v0.11.0
[0.10.0]: https://github.com/OrgMentem/zotio/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/OrgMentem/zotio/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/OrgMentem/zotio/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/OrgMentem/zotio/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/OrgMentem/zotio/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/OrgMentem/zotio/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/OrgMentem/zotio/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/OrgMentem/zotio/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/OrgMentem/zotio/compare/v0.1.2...v0.2.0
[0.1.2]: https://github.com/OrgMentem/zotio/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/OrgMentem/zotio/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/OrgMentem/zotio/releases/tag/v0.1.0
