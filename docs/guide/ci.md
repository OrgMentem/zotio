# CI for your bibliography

Gate a paper, thesis, or review repository on the health of its Zotero library — and wear the result as a live badge.

The building blocks are all in the CLI: `library health` exits `11` when findings meet your severity bar (`--fail-on critical|high|info|any|none`), `12` when the local mirror is stale (`--require-fresh`), and `9` when a required precondition is missing — and `--badge` emits [shields.io endpoint](https://shields.io/badges/endpoint-badge) JSON. A CI job runs `library health` and fails on a non-zero exit code.

## The GitHub Action

[`zotio: bibliography health for Zotero`](https://github.com/marketplace/actions/zotio-bibliography-health-for-zotero) packages install → sync → gate:

```yaml
# .github/workflows/bibliography.yml
name: Bibliography health

on:
  pull_request:
  push:
    branches: [main]
  schedule:
    - cron: "0 6 * * *"   # your library drifts outside git — check daily

permissions:
  contents: read

jobs:
  bibliography:
    runs-on: ubuntu-latest
    steps:
      - uses: OrgMentem/zotio-action@v1
        with:
          api-key: ${{ secrets.ZOTERO_API_KEY }}
          for: citation
          fail-on: high
          check-retractions: "true"
          badge-path: badge.json
```

**Why the cron matters:** a normal CI gate runs when the repo changes, and your Zotero library changes when you import a paper, with no push and no PR. The schedule catches library drift (and freshly issued retractions) within a day instead of at submission time. The action also writes a verdict table to the job's step summary and exposes `exit-code`/`message`/`color` outputs for downstream steps.

Create a Zotero API key with **read access** at [zotero.org/settings/keys](https://www.zotero.org/settings/keys) and store it as the `ZOTERO_API_KEY` repository secret — CI runners have no Zotero desktop, so the Web API key is required there. The action verifies the key up front, masks it in logs, and resolves your user ID automatically.

On a runner zotio talks only to the Web API. The broken-attachment check of `--for quick` (the CLI default) and `--for systematic-review` needs Zotero desktop, so there it is reported as `not_applicable` with a reason, and `--fail-on` and `--fail-on-new` pass or fail on the findings (exit 0 or 11). The default preset therefore works as a CI gate. With Zotero desktop configured, a check that cannot run still exits 9, and `--verify-files` against the Web API always exits 9.

`check-retractions: "true"` extends the gate to **retracted papers**, via Crossref's Retraction Watch data.

## Gate on what changed

Legacy libraries often have standing findings that take time to unwind. An absolute `fail-on: high` gate is useful for greenfield repositories, but on older libraries it trains everyone to ignore a permanently red banner while new problems slip in beside known debt.

Use a cached baseline instead: the first run records today's library, and later runs fail only when the PR or overnight library drift introduces new high-or-worse findings.

```yaml
      - uses: OrgMentem/zotio-action@v1
        with:
          api-key: ${{ secrets.ZOTERO_API_KEY }}
          for: citation
          fail-on: none
          fail-on-new: high
          baseline: "true"
          badge-path: badge.json
```

A known duplicate or tag-drift group counts as new again when it gains a member: another copy of the paper, or another spelling of the tag. A group that loses a member stays known. `watch --health` follows the same rule between cycles.

With the default cache enabled, that recipe is quiet when nothing changed and loud when a new finding appears; the badge reads `no new findings` in bright green, unless a check was skipped, even if the legacy library still has old findings below the baseline. A baseline finding counts as resolved only if this run looked for it: a check that was skipped or not selected keeps its recorded findings, and a run with another scope than the baseline's resolves nothing and warns. A rewritten baseline keeps only this run's scope, so a later run with a wider scope reports the other findings as new: use one baseline file for each scope. With `--scope`, tag drift is reported as `not_applicable`. The action can also post the sticky PR comment, open a deduplicated issue on new retractions, check a manuscript via `manuscript`, publish a shields endpoint to a gist, and persist the zotio store cache between runs.


## Gate the manuscript too

The library gate catches bad references; `items bibcheck` catches the reverse — citekeys a manuscript cites that the library can't back (unknown or ambiguous keys), plus cited items missing citation-core fields. Pass one or more LaTeX, Pandoc, Word (`.docx`), or LibreOffice (`.odt`) files. For a thesis whose chapters are pulled in with `\input{…}` or `\include{…}`, add `--follow-includes` so the chapters are checked too; a missing or cyclic include then fails the run:

```yaml
      - run: zotio items bibcheck thesis.tex chapters/*.md --follow-includes --fail-on-unknown   # exit 11 on unknown/ambiguous citekeys or a broken include
      # --fail-on critical|high|info|any|none gates on finding severity instead, and also flags incomplete citations
```

To publish the bibliography the manuscript actually cites, export it with `--manuscript` instead of a scope. It uses the same parser and citekey resolution, keeps each item once (first-citation order for export formats, style order for `bib`), and writes nothing when a citekey is unknown or ambiguous: it names the file and line and exits 11. `--manuscript` and `--scope` cannot be combined (exit 2). Add `--follow-includes` to read chapters pulled in with `\input{…}` or `\include{…}`, exactly as bibcheck does; a missing or cyclic include also writes nothing and exits 11:

```yaml
      - run: zotio items bibliography --manuscript thesis.tex --follow-includes --format biblatex > references.bib
```

### More than 50 cited works

The default `bib` format renders in one Zotero Web API request, because the CSL style sorts and numbers only within a request. A manuscript, `saved-search:`, or `AND` selection is limited to 50 entries, and a library, collection, tag, or query scope to 150. A larger selection exits 2 and writes nothing. The other formats have no such limit, so export CSL-JSON and let [Pandoc](https://pandoc.org) render it:

```yaml
      - run: zotio items bibliography --manuscript thesis.tex --follow-includes --format csljson > references.json
      - run: pandoc thesis.tex --citeproc --bibliography references.json --csl apa.csl -o thesis.html
```

`--csl` takes a CSL file, for example from the [CSL style repository](https://github.com/citation-style-language/styles); without it, Pandoc uses its default style. The CSL-JSON export needs a unique Better BibTeX citation key on every item and exits 9 otherwise. To render only the bibliography, for example for a scope or a Word manuscript, give Pandoc a document that cites every entry:

```yaml
      - run: |
          printf -- "---\nnocite: '@*'\n---\n" > all.md
          pandoc all.md --citeproc --bibliography references.json --csl apa.csl -o bibliography.html
```

### Word and LibreOffice manuscripts

`items bibcheck` and `items bibliography --manuscript` also read the Zotero citation fields in `.docx` and `.odt` files, so a manuscript written with the Zotero plugin needs no LaTeX or Pandoc source:

```yaml
      - run: zotio items bibcheck thesis.docx --fail-on-unknown
      - run: zotio items bibliography --manuscript thesis.odt --format bibtex > references.bib
```

zotio matches each cited item by its Zotero item key against the library you target (`--group <id>` for a group library). An item that is missing, deleted, trashed, or from another library is reported as unknown and exits 11 with `--fail-on-unknown`. Findings name the paragraph that holds the field (`thesis.docx:3`). A damaged field, or a citation with no usable item URI, is also reported as unknown. A file that is not a ZIP archive, or that has no document part, exits 2. A file whose document XML cannot be parsed exits 1.

### Retracted papers the manuscript cites

A library-wide retraction check is noisy because people keep retracted papers on purpose. To ask only about the papers one manuscript cites, add `--check-retractions`:

```yaml
      - run: zotio items bibcheck paper.tex --check-retractions --fail-on high
```

bibcheck resolves each citation to a library item, then asks CrossRef about the DOI of exactly those items. A retraction, withdrawal or removal is a critical `retracted_item` finding. An expression of concern or a partial retraction is a high `expression_of_concern` finding. Each cited item gets one finding, for its most severe notice. Findings name the manuscript file and line that cites the paper. Corrections are not reported. With `--fail-on high`, a retraction or concern exits 11.

The check uses the network, so it is off unless you pass the flag. If CrossRef cannot be reached, or a lookup fails, bibcheck does not report a clean result. It lists the skipped lookups in the output and in the JSON `skipped` field, and with `--fail-on` it exits 9. The JSON `retractions` field gives the counts of cited items checked, flagged, and unchecked (no DOI, or a failed lookup). A DOI that CrossRef does not know is also listed in the JSON as `unregistered`; the text output counts it as not checked. A cited key that several items hold is not checked: if one of them has a DOI, the key appears in `skipped`, and `--fail-on` exits 9.

![zotio items bibcheck resolving manuscript citekeys](../assets/demos/bibcheck.gif)

## Gate on drift from a committed snapshot

`export snapshot` writes your data plus a sidecar manifest (`<output>.manifest.json`) that pins each item by key and a normalized content hash. The manifest (version 3) also records the source library by its numeric ID, the plane the data came from (Web API, Zotero desktop, or the local mirror), and the library version or sync time. A JSONL snapshot also holds the collections and saved searches in scope, each set with its own count and digest. Commit that manifest next to a curated reading list or systematic-review corpus, and CI can fail when the live library diverges from the pinned set:

```bash
zotio export snapshot collection:ABCD2345 --output corpus.jsonl      # regenerate and commit intentionally
zotio export snapshot verify corpus.jsonl.manifest.json --fail-on-drift  # exit 11 on added/removed/changed items, collections, or saved searches
```

`verify` refuses a manifest that names another library (exit 2). Version-2 manifests still verify; they carry items only.

The export reads one library version. If the library changes during the run, or the reported result count changes between pages or on `--resume`, the export exits 9 and keeps the previous snapshot. Rerun without `--resume` to read the new listing from the start. `--resume` continues only a checkpoint of the same scope, format, plane, and library. A tag scope that starts with `-` or contains `||` is a usage error (exit 2), because Zotero would read it as a search expression.

A JSONL snapshot works without Zotero: `--data-source local` reads the synced mirror, and the default falls back to the mirror, with a note, when Zotero is not reachable. A mirror that has not completed a sync is refused (exit 9). BibTeX, RIS, and CSL-JSON still need Zotero to render them.

Because `verify` compares content hashes rather than Zotero version integers, an item whose version bumped with no content change is reported as `touched` and never trips the gate — only genuine additions, removals, and content edits do.

A JSONL snapshot is also a backup: `zotio import snapshot` restores it, or copies it into another library. See [Back up, restore, or copy a library](workflows.md#back-up-restore-or-copy-a-library).

!!! tip "Systematic-review corpora"
    For a screening corpus, `zotio library prisma --scope collection:KEY` reports PRISMA 2020 identification-stage counts by source database. It estimates how many records deduplication would remove and how many would remain. It does not remove records or count past merges.

!!! note "Attachment storage checks"
    `--for all` also reports two attachment-storage findings from the local mirror, both at `info` severity, so a `--fail-on high` gate does not change. `nonportable_attachment` names each PDF child stored as a linked file: its bytes stay on one computer and other devices or group members see only the path. zotio does not upload the file; convert it to a stored file in Zotero desktop if others need it. `duplicate_attachment_bytes` groups stored attachments that share a Zotero-registered MD5, marks each group `same_parent` or `cross_parent`, and gives reclaimable bytes when Zotero reported the size. A shared MD5 is evidence, not proof, and zotio never deletes by hash. Run the same report alone with `zotio items audit --duplicate-attachment-bytes [--scope EXPR]`. No other preset runs these checks.

!!! note "DOI-field checks"
    `--for all` also reports two DOI-field findings at `info` severity, so a `--fail-on high` gate does not change. `doi_invalid` names each item whose DOI field holds text that is not a DOI, such as an item type or a date written there by an import; replace it with the real DOI or clear it. `doi_title_mismatch` names each DOI carried by items whose titles differ, for example a chapter that carries its book's DOI. `items duplicates resolve` never merges those items; correct the DOI on the record that does not own it, or make the titles agree if the records are one work.

## Publish the badge

`badge-path` writes shields endpoint JSON even when the gate fails, so the badge always reflects the latest result. Publish it anywhere shields can reach (GitHub Pages, a gist, any static host) and embed:

```markdown
![bibliography](https://img.shields.io/endpoint?url=https://<you>.github.io/<repo>/badge.json)
```

The docs workflow publishes `bibliography-badge.json` from `zotio library health --for quick --badge`. The README links to the badge.

## Exit codes

| Code | Meaning |
| --- | --- |
| `0` | Gate passed. |
| `2` | Usage error, including a `--baseline` file that records another library. |
| `4` | Zotero refused access to the items of the library during `sync`; check that the API key may read it. |
| `9` | Setup/precondition failure (missing key, a check that cannot run while Zotero desktop is configured, unsynced store, a first items sync that has not finished, a local mirror that changed library during the run, or a `--baseline` file that does not exist when `--fail-on-new` is set). |
| `11` | Quality gate failed — findings at or above `--fail-on`, new findings at or above `--fail-on-new`, or `doctor --fail-on` with an error. |
| `12` | Freshness gate failed (`--require-fresh`, or `doctor --fail-on` with a stale check). |
| `13` | Sync has failed `items` or `items-trash` passes, partial resource results, fulltext failures, or unfinished incremental passes. |

An unfinished full pass for another resource can exit `1`. Run `zotio sync --full --max-pages 0` to restart an unfinished full pass without the page cap.

`items` and `items-trash` are critical resources. If either fails, sync exits `13` even without `--strict`; if Zotero refuses access to either, it exits `4`. The human summary says `Sync incomplete`, not `Sync complete`. Do not run the health gate after a failed sync. Use `--strict` to make every resource failure fail the sync command. Freshness timestamps advance only after a resource pass completes.
An unfinished first pass has no completion timestamp. `library health --require-fresh` therefore exits `12`; a quality gate or badge request without `--require-fresh` exits `9`.

With `sync --fulltext`, private records track each document's source and fulltext version without changing the public payload. After a failed pass, an incremental retry fetches only missing or newer documents. `--full` fetches every document again. Cancellation keeps stored chunks, but only a complete pass marks fulltext search ready. Existing positive fulltext checkpoints remain valid completion evidence after an upgrade. Older versions could store a proxy or error page as the text of a PDF; run `zotio sync --full --fulltext` once if search shows such text.

`--baseline` reads finding identities from a file. If the file does not exist, `library health` reports `baseline: not found` and diffs nothing; with `--fail-on-new` it exits `9` instead of passing. Create the file with `--write-baseline` once to record the baseline. `--write-baseline` publishes last, after the report and badge are written, and only when `--fail-on-new` did not fail: a run that exits `11` for new findings leaves the baseline file as it was, so rerunning the job fails again until the finding is fixed. To accept the new findings, run once without `--fail-on-new`. A baseline file written by an older release does not list the members of its groups, so a group in it that gained a member stays known until `--write-baseline` rewrites the file; review the duplicate and tag-drift findings before that first rewrite. A check that was skipped in a run (for example `--check-retractions` when Crossref is unreachable) keeps its previously recorded identities in the rewritten baseline and does not count them as resolved. A `--scope` that resolves to no mirrored item exits `9` when the run is gated or a badge (an unknown `item:` key exits `3`), instead of passing on an empty cohort. `--limit` trims the findings listed per kind only; live checks cover the whole cohort. On a first run there is no file, so skip `--fail-on-new` then (see the script below). An invalid `--fail-on` value exits `2` before any work.

A baseline file records the library it was written for. A `--baseline` of another library exits `2` when both libraries are known, so `--fail-on-new` cannot pass against the wrong library. When either library is unknown, the run continues with a warning on stderr. If the local mirror changes library during a run, `library health` stops with exit `9`; run `zotio sync` and retry.

## Without the action

Any CI system works. The action wraps these steps:

```bash
brew install orgmentem/tap/zotio          # or download a release binary
export ZOTERO_API_KEY=...                 # and ZOTERO_BASE_URL=https://api.zotero.org/users/<id>
zotio sync
baseline="${HOME}/.local/share/zotio/health-baseline.json"
gate=(--fail-on-new high)
[ -f "$baseline" ] || gate=()   # first run: no baseline yet, record one
zotio library health --for citation \
  --fail-on none \
  --baseline "$baseline" \
  --write-baseline "$baseline" \
  "${gate[@]}" \
  --report health-report.json \
  --badge > badge.json
```
