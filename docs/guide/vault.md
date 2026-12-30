# Obsidian / Logseq vault

`zotio vault` keeps a Markdown vault in step with Zotero — **one note per item**, with `zotero://` backlinks baked in, and an opt-in reverse channel for your own notes. It's the batch, idempotent counterpart to cite-as-you-write plugins: keep those for live writing, let `zotio` own bulk upkeep and note round-trip.

<div class="zotio-diagram-wrap">
--8<-- "docs/assets/vault-roundtrip.svg"
</div>

!!! tip "Two paradigms, by design"
    Live/in-editor plugins (via Better BibTeX RPC) are for writing *right now*. `zotio` is for bulk, headless, version-durable upkeep over the native local API. They write to the same vault without fighting — `zotio` owns its fenced blocks and managed keys, you own everything else.

## Configure once

Set defaults in `~/.config/zotio/config.toml` instead of passing `--vault` every run:

```toml
[vault]
root = "~/Vaults/dev"   # ~ is expanded
notes_dir = "Zotero"    # notes land in <root>/<notes_dir>
format = "obsidian"     # or "logseq"
# push_renderer = "markdown"   # opt in to formatting on push; default "verbatim"
```

`--vault` / `--format` flags still override the config.

## `vault sync` — Zotero → vault

Materialize or refresh one Markdown note per item.

```bash
zotio sync                    # refresh the local mirror first
zotio vault sync --dry-run    # preview would_create / would_update / unchanged
zotio vault sync --yes        # write notes (uses [vault] config)
```

JSON reports use `preview: true` for every preview mode. `dry_run: true` means you explicitly passed `--dry-run`.

- **Identity from the citekey.** Filenames key off `data.citationKey` (native in Zotero 7+), falling back to a non-blank `Citation Key:` line in the item's Extra field, then to the item key (the result is sanitized for use as a filename) — lining up with your `[@citekey]` cites.
- **Backlinks baked in.** Frontmatter carries `zotero://select/...`; each annotation links to `zotero://open-pdf/...?annotation=<key>`.
- **Tags, venue, and related items.** Frontmatter also carries `zotero_tags` (the item's manual and automatic Zotero tags, de-duplicated and sorted), `venue` (`publicationTitle`, else `bookTitle`, else `proceedingsTitle`; the key is left out when the item has none), and `related` (the item's `dc:relation` neighbours in both directions, de-duplicated and sorted). A related item that has a note in the same sync run appears as a `[[note name]]` wikilink; any other related item in the same library appears as a `zotero://select/...` link, so a narrower `--scope` turns wikilinks into select links. A related item in another library keeps its exact Zotero URI. In a Logseq vault the properties are `zotero-tags::`, `venue::`, and `related::`. The tool never writes `tags`: that key stays yours, and `zotero_tags` is separate so a hand-edited `tags` list is never overwritten.
- **Needs a completed sync.** `vault sync` exits 9 until one items sync has finished, so that a mirror which holds only part of the library does not empty the annotations block of your notes.
- **Notes stay in the notes folder.** `sync`, `push`, `pull`, and `resolve` read only the notes directly in it. If you move a note into a subfolder, the next `vault sync` creates a new, empty note for the item, and later edits in the moved note do not reach Zotero. `vault audit` does read subfolders.
- **Idempotent, non-clobbering.** Re-runs update only the managed frontmatter keys and the fenced title, abstract, and annotations blocks. Prose outside those fences, your `## Notes` region, and extra frontmatter are preserved verbatim; edits inside a fenced block are overwritten at the next sync.
- **Scoped.** `--collection`, `--tag`, `--item-type`, `--limit` reuse the local query planner. `--scope` selects a cohort with the shared grammar (`collection:KEY`, `tag:NAME`, `item:KEY`, `query:TEXT`, `saved-search:KEY`), and arms joined with ` AND ` select only the items in every arm, for example `--scope 'collection:ABCD2345 AND tag:include'`. `--scope` cannot be combined with `--item-type`, and it is refused with `--collection` or `--tag` when they select a different cohort than `--scope`; a `--collection` or `--tag` that names one of the AND arms agrees with the scope.

## `vault push` / `vault pull` — note write-back

`sync` is one-way. `push` and `pull` add the **opt-in reverse direction** for the user-owned `## Notes` region only — `push` mirrors it to a single tool-owned Zotero child note, `pull` folds remote edits back. Neither touches bibliographic fields.

```bash
zotio vault push --dry-run    # preview Obsidian → Zotero
zotio vault push --yes        # publish notes to a managed Zotero child note
zotio vault pull --yes        # fold edits made in the Zotero app back in
```

- **Note reads and writes.** With a [Web API key](authentication.md), `push` reads managed notes from `api.zotero.org` in both preview and apply. Writing a note to Zotero needs a Web API key. With a local base and no key, `vault push` previews, `vault pull`, and `vault resolve --keep-remote` can read notes from the desktop. The target is the personal library, unless `--group` or a base URL that ends in `/groups/<id>` names a group; a push to a group prints a warning that its members can read the notes.
- **Personal library ID.** For desktop reads of notes with `zotero_library: users/<id>`, zotio needs the matching user ID. If zotio does not know it, set `ZOTERO_USER_ID` to the desktop account’s numeric ID. Otherwise `push` and `pull` skip those notes, and `resolve` exits 9.
- **One managed child note per item.** First push creates it. If that request ends without an answer, zotio does not send it again: it looks for the note under the item and adopts it if it landed. If it finds none, wait until the first request cannot still be running, then push again. Every push looks for an existing managed note before it creates one. Later pushes PATCH the same note. Its first line is `Obsidian notes — <citekey>` so its origin is obvious in Zotero.
- **Verbatim renderer (default).** Markdown is reproduced as uninterpreted text with everything HTML-escaped — wikilinks, tables, callouts, and code are not rendered or rewritten. Blocks are split on blank lines, so runs of empty or whitespace-only lines collapse to a single paragraph break, including inside fenced code. `pull` turns formatting that you add in the Zotero editor (bold, lists, links, headings) into Markdown; if you then edit that region, `push` sends the Markdown as literal text and the Zotero note loses the formatting. To keep it, opt in to the [Markdown renderer](#keep-formatting-in-zotero). `pull` refuses a note with content that Markdown cannot hold, such as tables, images, underline or alignment.

!!! warning "Conflicts are never auto-merged"
    A note is pushed only when its `## Notes` region changed *and* the remote note hasn't diverged. If both sides changed, nothing is overwritten — a conflict file lands under `_vault-zotero-conflicts/` and is reported. A preview reports it as `would_conflict`; conflicts count as issues and exit 1 in preview and apply alike.

### Keep formatting in Zotero

Set `push_renderer` to send a part of Markdown as real formatting:

```toml
[vault]
push_renderer = "markdown"   # default: "verbatim"
```

| In the vault | In Zotero |
| --- | --- |
| `**bold**`, `*emphasis*`, `_emphasis_` | Bold, italic |
| `- item`, `1. item`, nested items | Bulleted and numbered lists |
| `> quote` | Block quote |
| `` `code` ``, a fence without a language, indented code | Code |
| `[text](address)`, a bare `https://` address | Link, for `http`, `https`, `mailto`, `zotero` and `obsidian` addresses |

Everything else stays the text that you typed: headings, rules, tables, strikethrough, images, wikilinks, links to vault files, math, a fence with a language (such as `dataview`), and HTML, which is never sent as HTML. Bold, emphasis, code and links still apply inside headings and table rows. A callout becomes a quote whose first line is `[!note] …`.

- **Literal characters.** Write `\*`, `\-` or `` \` `` for a character that must not become formatting. `pull` adds these backslashes to text in Zotero that only looks like Markdown, so the next push does not format it.
- **What pull normalizes.** After an edit in Zotero, `pull` writes one form of each construct: `_a_` becomes `*a*`, and a `+` or `*` bullet becomes `-`. A web address that is plain text in Zotero becomes a link at the next push. Where Markdown cannot place bold or emphasis, as in a bold `Note:` directly before a letter, `pull` moves the edge of the formatting or leaves it out; the text stays exact.
- **What pull refuses.** `pull` skips a note when code that contains HTML sits inside a `%%` comment, or ends one, because Obsidian could then run that HTML. It also skips a note with a fence or math block that it cannot write back exactly. This includes a fence without a closing line whose text has blank lines, or spaces at the start or end of a line: add the closing line to the note in Zotero, then pull again. The message names the reason.
- **Existing notes.** The setting alone changes no note. A note keeps its renderer until you edit its `## Notes` region and push, or run `vault resolve <citekey> --keep-vault --allow-destructive --yes`. That push then formats the whole region, including old lines that look like Markdown, and the preview names the change. Until then `pull` reads the note as before. The same holds when you turn the setting off: the next push of an edited note sends its Markdown as literal text, with any backslashes.
- **One setting per vault.** Use the same value, and a version of zotio that knows it, on every computer that pushes from the vault.

## Audit before and after a round-trip

`vault audit` checks managed notes without changing files or Zotero:

```bash
zotio library health --for vault
zotio vault audit
zotio vault audit --vault /path/to/vault/Zotero
```

The audit reports seven issue codes in `counts` and `findings[].evidence.issue`.
Each issue has a corresponding finding kind:

| Issue code | Finding kind | Meaning |
| --- | --- | --- |
| `orphaned` | `vault_orphan` | The note's Zotero item no longer exists in the local store. |
| `stale` | `vault_stale` | The bound Zotero child note has a newer version in the local store than the vault note last recorded. Run `vault pull`; `vault sync` does not clear it. Title, metadata, and annotation changes are not compared. |
| `needs_notes_boundary` | `vault_needs_notes_boundary` | The managed notes markers are absent or invalid. |
| `damaged_annotations` | `vault_damaged_annotations` | The annotation markers are not one begin line followed by one end line, or they enclose a notes marker. `vault sync` skips the note. Restore the pair, or delete every annotation marker and the generated annotations so that the next sync writes a new block. |
| `upgradeable` | `vault_upgradeable` | The note has a recognized Zotero selection link but no `zotero_key` frontmatter. |
| `unscoped_library` | `vault_unscoped_library` | The note names no library, and the vault also holds another library's notes. Add `zotero_library` to bind it. |
| `unparseable_state` | `vault_issue` | The audit cannot parse the saved state comment. |

The audit checks only the notes of the active library. Managed notes of another library in the same vault are counted as `foreign` (part of `managed`) and are not reported as orphaned. Logseq notes are read too.

Refresh the mirror with `zotio sync` before comparing notes with current Zotero data.
Use `library health --for vault` to find missing or duplicate citekeys before they cause note identity problems.
Run `vault audit` again after the round-trip.

## Recover from conflicts

```bash
zotio vault conflicts                       # list unresolved artifacts; a later push or pull that settles a note removes its artifact
zotio vault resolve <citekey> --keep-vault --allow-destructive --yes  # republish vault copy over remote
zotio vault resolve <citekey> --keep-remote --allow-destructive --yes # pull remote over the vault region
zotio vault resolve <citekey> --recreate --yes    # re-create a note deleted in Zotero
```

The target of `resolve` is a citation key, item key, note key, or note file name (with or without `.md`) that names one note. `--recreate` exits 9 while the bound Zotero note still exists; choose a side with `--keep-vault` or `--keep-remote` instead.

`--keep-vault` and `--keep-remote` overwrite one side, so they need `--allow-destructive` to apply. Without it the preview prints `ok:false` with `destructive_opt_in_required` and exits non-zero. Previews also evaluate `--max-changes` like apply.

`--keep-remote` exits 9 when it cannot tell whether the Zotero note holds literal text or formatting. This can happen when a push that switched the [renderer](#keep-formatting-in-zotero) stopped before zotio could confirm it, and the note was then edited in Zotero. `vault pull` reports the same case as a conflict. To keep the text from Zotero:

1. Open the note in Zotero, or its conflict record under `_vault-zotero-conflicts/`.
2. Copy the text that you want to keep into the `## Notes` region of the vault note.
3. Run `zotio vault resolve <citekey> --keep-vault --allow-destructive --yes`. The vault copy replaces the Zotero note, and both sides agree again.

The name of a conflict record includes its library, and the resolve commands it shows are for that library: a group's record includes `--group`. Resolving a conflict in one library never deletes another library's record. When the library of a record written by an older version is unclear, `vault resolve` keeps the record and prints the command that removes it.

## Several libraries in one vault

A personal library and a group can sync into the same vault, even into the same notes folder, and they can hold items with the same key. Each note is therefore bound to its library as well as to its item key, and `vault sync`, `push`, `pull`, `audit`, and `resolve` use only the notes of the active library.

- **The active library** is the one whose data the command reads: the group named by `--group`, a Web API base URL, or the library the local mirror holds. It is not the owner of the API key. A group ID matches with or without leading zeros.
- **`zotero_library`** in the frontmatter (`zotero-library::` in Logseq) names the library as `users/<id>` or `groups/<id>`. `vault sync` writes it when it knows the library ID. A note without it is matched by its `zotero://select` link.
- **A note that names no library** is used only when the whole vault, subfolders included, holds one library. Otherwise sync reports it as `skipped` and audit as `unscoped_library`. Add `zotero_library` to the note to bind it.
- **Filenames** of two libraries can collide when both hold the same citekey. The second note then gets the item key, and a counter if needed, in its filename.

## Note format contract

`vault sync` establishes the structure `push` relies on, so run `sync` first.

- **Stable identity.** `zotero_key` / `zotero_library` in frontmatter mean renaming a file or changing a citekey never duplicates or orphans a note, and a note of one library is never overwritten by an item of another library with the same key.
- **Managed vs user regions.** The tool owns the frontmatter keys (`title`, `authors`, `year`, `itemType`, `DOI`, `url`, `citekey`, `zotero_key`, `zotero`, `collections`, `collection_names`, `zotero_tags`, `venue`, `related`, `zotero_library`) and the title/abstract/annotations fences; a Logseq vault gets the equivalent `name::` properties (for example `zotero-key::`, `zotero-tags::`). A managed key is rewritten on every sync, and a managed key with nothing to show (an item with no venue) is removed rather than left stale. You own the region between `<!-- zotio:notes-begin -->` and `<!-- zotio:notes-end -->` under `## Notes` — that, and only that, is what `push` sends. Any other key, including `tags`, is yours and survives sync.
- **Authors.** `authors` lists every author, up to 50. A longer list ends in a plain `et al.` entry, which is not a link.
- **Hidden sync state.** Push records its baseline in a single `<!-- zotio:state {...} -->` comment, keeping Obsidian Properties clean.
- **Safe writes.** Vault files are written atomically and only when the on-disk bytes still match what was read — a concurrent Obsidian/iCloud edit detected at that check is reported (`file_busy`) instead of overwritten. Publication is an atomic rename, but the filesystem has no portable compare-and-swap, so an edit that lands between the final check and the rename can still be replaced. If you need strict preservation, avoid editing the vault while a write runs.

## Round-trip in practice

```bash
zotio sync                                    # refresh the local mirror
zotio vault sync --yes                         # Zotero → vault
# ... write under "## Notes" in Obsidian ...
zotio vault push --dry-run                    # preview Obsidian → Zotero
zotio vault push --yes                        # publish
zotio vault pull --yes                        # fold app-side edits back in
zotio vault conflicts                         # if anything conflicted
zotio vault resolve <citekey> --keep-vault --allow-destructive --yes    # ...or --keep-remote
```

!!! note "Mental model"
    Obsidian is the editing surface; the Zotero child note is a managed mirror. `pull` folds remote edits back on a clean fast-forward; simultaneous edits on both sides surface as a conflict, never an auto-merge.

See the full command surface in the [command reference](../reference/commands.md#zotio-vault), and the design positioning (why the CLI owns batch, plugins own live) in the repo at `dev/obsidian-positioning.md`.
