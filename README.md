<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-wordmark-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/logo-wordmark.svg">
    <img alt="zotio" src="docs/assets/logo-wordmark.svg" width="200">
  </picture>
</p>

<p align="center">
  <strong>
    The trust-and-automation layer for
    <a href="https://www.zotero.org/">Zotero</a>
  </strong>
</p>

<p align="center">
  <a href="https://github.com/OrgMentem/zotio/actions/workflows/ci.yml"><img
    src="https://github.com/OrgMentem/zotio/actions/workflows/ci.yml/badge.svg"
    alt="CI"
  /></a>
  <a href="https://github.com/OrgMentem/zotio/actions/workflows/docs.yml"><img
    src="https://github.com/OrgMentem/zotio/actions/workflows/docs.yml/badge.svg"
    alt="Docs"
  /></a>
  <a href="https://go.dev/"><img
    src="https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white"
    alt="Go 1.26"
  /></a>
  <a href="LICENSE"><img
    src="https://img.shields.io/badge/license-MIT-blue"
    alt="MIT"
  /></a>
  <a href="https://glama.ai/mcp/servers/OrgMentem/zotio"><img
    src="https://glama.ai/mcp/servers/OrgMentem/zotio/badges/score.svg"
    alt="Glama score"
  /></a>
</p>

<p align="center">
  <strong>Docs:</strong>
  <a href="https://orgmentem.github.io/zotio/guide/install/"><strong>Get started</strong></a>
  &middot;
  <a href="https://orgmentem.github.io/zotio/reference/commands/"><strong>Commands</strong></a>
  &middot;
  <a href="https://orgmentem.github.io/zotio/guide/mcp-server/"><strong>MCP server</strong></a>
  &middot;
  <a href="https://orgmentem.github.io/zotio/concepts/write-safety/"><strong>Safe writes</strong></a>
  &middot;
  <a href="https://orgmentem.github.io/zotio/guide/workflows/"><strong>Workflows</strong></a>
</p>

<p align="center">
  <code>zotio</code> gives humans, scripts, and MCP agents local-first search
  and auditing, preview-first writes, and bounded, provenance-tagged context
  for Zotero libraries.
</p>

**Fast proof:** check a bundled library before trying zotio on your own data.

```bash
brew install orgmentem/tap/zotio        # or grab a binary from Releases (checksums are cosign-signed)
zotio demo                              # bundled library: 34 classic papers, one genuinely retracted
ZOTIO_DEMO=1 zotio items retract-check  # check every DOI against Retraction Watch data
```

```console
KEY         STATUS      TYPE        NOTICE DOI                     DATE        SOURCE            TITLE
WAKE2235   retracted   retraction  10.1016/s0140-6736(10)60175-4  2010-02-06  retraction-watch  Ileal-Lymphoid-Nodular Hyperplasia, Non-Speci...
WAKE2235   correction  correction  10.1016/s0140-6736(04)15715-2  2004-03-06  retraction-watch  Ileal-Lymphoid-Nodular Hyperplasia, Non-Speci...
FAIR222U  correction  addendum    10.1038/s41597-019-0009-6      2019-03-19  publisher         The FAIR Guiding Principles for Scientific Da...
Checked 21 DOI-bearing items; 3 update notices flagged; 2 DOI(s) not registered with CrossRef.
```

That is the bundled library catching the retracted Wakefield 1998 MMR paper,
with no Zotero install and no API key (the check queries Crossref live).
`zotio demo --reset` deletes and re-seeds the demo library, restoring it to its original state. To remove it, delete `demo.db` and its `-wal` and `-shm` siblings at the path the demo prints (`db_path` in JSON output).

Zotero itself red-flags a retracted item when you open it, from the same
Retraction Watch data. `zotio` adds what the desktop app does not: corrections
and expressions of concern, a report across a whole library that scripts can
consume, and an exit code CI can fail on.

**Point it at your real library:**

```bash
zotio init                                         # guided setup: detect Zotero, key, first sync, health check
zotio items retract-check                          # the same check, against your real library
zotio library health --for citation --fail-on high # fit to cite? (exit 11 if not)
zotio items bibcheck thesis.tex --fail-on-unknown  # every \cite{} resolves? (exit 11 if not)
```

<p align="center">
  <img src="docs/assets/demos/demo-tour.gif" alt="zotio demo tour: seeding the bundled sample library, full-text search cards, duplicate detection, library stats with bar charts, and resolving the goal 'retracted papers' to a command" width="740">
</p>

---

## Why zotio

Zotero's GUI is great for reading and citing. It is painful the moment you need to *operate* on a library at scale: find every article missing a PDF, catch duplicate `\cite{}` keys before a submission, export a week of highlights, keep an Obsidian vault in sync, or hand an AI agent trustworthy context. Existing CLIs and `pyzotero` give you raw API access — then you write the glue, and you own the risk.

`zotio` provides that glue with these properties:

- **Most reads are local.** Point `zotio` at your running desktop app for keyless reads, or use a synced mirror offline. Web-only reads such as every `items bibliography` format need a Web API key.
- **Library and vault writes are preview-first.** Without `--yes`, they show a plan instead of applying it. Gates cap blast radius; irreversible ops require an explicit opt-in; an append-only journal lets you undo the reversible ones.
- **Context is bounded and provenance-tagged.** The `{meta, results}` provenance envelope reports the source in `meta.source` and includes freshness when available. `zotio` **never calls an LLM**; it assembles and budgets the context, then hands it to the model.

It is the tool you reach for when the GUI gets too manual: **find the problems that bite downstream, fix them safely, ingest with review, and give agents a surface they can trust.**

---

## How it works

Most reads stay on your machine; Web-only reads such as `items bibliography` need a Web API key. **Eligible new personal-library items prefer the desktop connector** (`localhost:23119`, no key). `items new` needs a Web API key for its template even on the connector route, but `--via local` uses the desktop schema instead. `import file` uses the Web API unless you pass `--via connector`. `import apply` also creates through the Web API, except for `recognize` entries, `--fetch-pdf` and `--attach-mode stored`, which can use the connector.

**Edits use the Web API by default.** On Zotero 10 or later, run `zotio auth local` once to enable supported edits with `--via local`, including edits to writable groups. With that permission, `items create` and `items new` can switch from the connector to the local API under `--via auto` to keep manual tags. Library writes preview by default. `items update` reads its version from the write target at apply time. Supported changes update an existing local mirror without another sync.

![zotio hybrid routing architecture](docs/assets/architecture.svg)

| Plane | Backend | Needs a key? |
|---|---|---|
| **Read** | Local Zotero API (`localhost:23119`) + synced SQLite mirror; Web API for Web-only reads such as `items bibliography` | No, except Web-only reads |
| **Write — new item** | Desktop connector for eligible personal creates; Web API or Zotero 10 local API otherwise | `items new` needs a Web API key unless you use `--via local`. Most `import apply` creates need one. |
| **Write — edits and vault notes** | Zotero Web API (`api.zotero.org`) by default | Yes, except for [supported local edits](docs/guide/authentication.md#editing-without-a-key-zotero-10) |
| **External** | CrossRef · OpenAlex · Semantic Scholar · Unpaywall · OpenCitations | No (feeds enrich/import) |
| **Local-only** | Files, desktop launch, vault file sync, introspection | No |

Run `zotio doctor` to check connectivity and cache freshness. The `writes:` line reports Web API key status, not write permission.

---

## The flagship: `library health`

One command that answers a real question — *"is this library fit for the next thing I'm going to do with it?"* — in place of six separate audits.

![library health diagnostic and CI gate](docs/assets/library-health.svg)

`library health` composes the checks that already exist (citekey conflicts, duplicates, missing metadata, tag drift, broken attachments) into **one ranked, finding-typed report**. You pick what "ready" means with `--for`:

| `--for` | Prepares for | Checks |
|---|---|---|
| `quick` *(default)* | anything obviously broken | citekey conflicts, duplicates, broken attachments |
| `citation` | a manuscript bibliography | missing/duplicate citekeys, citation-core fields, duplicates |
| `systematic-review` | a PRISMA screening corpus | duplicates, missing abstracts, missing full-text PDFs, broken attachment files (with `--verify-files` and a reachable desktop) |
| `vault` | a trustworthy Obsidian/PKM vault sync | missing/duplicate citekeys (note filenames), citation-core fields |
| `all` | a full sweep | every registered check |

```console
$ zotio library health --for quick
Health: needs attention
Scope: library · 846 top-level items (2103 mirrored rows) · source local · synced 1d ago · preset quick

High (13)
  [duplicate_candidates] doi="10.1002/bdm.2118" (2 items)
  [duplicate_candidates] title="Social psychology" (3 items)
  ... 11 more

Skipped (precondition unmet)
  broken_attachment_file — live check (needs Zotero desktop running); off by default.
    Fix: zotio library health --for quick --verify-files

Remediation plan (preview-first)
  duplicate_candidates — zotio items duplicates resolve --doi (preview first; the apply also needs --allow-destructive)
```

Three properties make it suitable for gating:

- **It gates CI.** `--fail-on critical|high|info|any|none` exits **`11`** when the bar isn't met — drop it in a pre-submission hook. `--require-fresh 24h` exits **`12`** if your local mirror is stale.
- **It reports what it could not check.** A check that needs the desktop app (broken attachments) becomes a **loud skip with a remedy**. If that skip is gate-relevant, the run exits **`9`** (setup required) instead of passing. When zotio talks only to the Web API, as on every CI runner, that check is reported as `not_applicable` with a reason instead, and the gate passes or fails on the findings.
- **It points at the real fixer.** Findings carry a `recommended_action` naming the exact existing command (`items enrich`, `items duplicates resolve`, `tags audit fix`). `library health` reports problems; the named commands fix them.

### CI for your bibliography

`--badge` renders any health run as a [shields.io endpoint](https://shields.io/badges/endpoint-badge) JSON artifact — `healthy` green, findings yellow, gate-failure red, `setup required` orange, and grey `no findings (N checks skipped)` when a check was skipped:

```yaml
# .github/workflows/bibliography.yml (excerpt)
# job env: ZOTERO_API_KEY, and ZOTERO_BASE_URL=https://api.zotero.org/users/<id>
- run: zotio sync
- run: zotio library health --for citation --fail-on high --badge > badge.json
  # exit 11 fails the job when the bar isn't met; badge.json says why
# publish badge.json anywhere shields can reach (gh-pages, gist, artifact host), then:
#   https://img.shields.io/endpoint?url=https://<you>.github.io/<repo>/badge.json
```

Your thesis or review repo gets a live `bibliography | healthy` badge — and a failing build the moment a citekey conflict or duplicate slips in. Add `--check-retractions` to extend the gate to **retracted papers** (Crossref's Retraction Watch data), and gate the manuscript itself with `zotio items bibcheck paper.tex --fail-on-unknown`. The [zotio-action](https://github.com/marketplace/actions/zotio-bibliography-health-for-zotero) packages this — install, sync, gate, and diff against a baseline so it fails only on *new* problems ([guide](https://orgmentem.github.io/zotio/guide/ci/)).

See it running for real: zotio's own docs deploy publishes a [live badge](https://orgmentem.github.io/zotio/bibliography-badge.json) off the maintainer's real Zotero library ([workflow](https://github.com/OrgMentem/zotio/blob/main/.github/workflows/docs.yml), [guide](https://orgmentem.github.io/zotio/guide/ci/)).

---

## Safe by default: the write engine

Mutation-envelope writes — `items enrich`, `tags audit fix`, `items duplicates resolve`, `items preprint-check fix`, `items create/update/move/delete/add-to-collection`, `collections create/update/delete/move`, `import apply`, and `import snapshot` — share one plan and result format.

![preview-first write lifecycle with journal and undo](docs/assets/write-safety.svg)

- **Preview is the default.** You get a plan/result envelope with zero changes. `--yes` applies; `--dry-run` always wins.
- **A preview checks the plan.** It evaluates `--max-changes`, `--allow-destructive` and local input checks. A failed mutation gate prints `ok:false` with `error:{code,message}` in JSON and exits with the gate error. A successful preview does not guarantee write access. The apply can still fail, for example if a Web API key is missing or the item changed.
- **`--dry-run` suppresses command writes.** No Zotero write, command output file or its `.lock` sibling, config save, or mirror write-through. Reads still run. Delivery is separate: `--deliver file:<path>` still locks and writes its target, and webhook delivery still sends the output, except in the steps of a `workflow run` preview. `sync`, `workflow archive`, `watch`, `tail`, and `init` cannot preview and reject `--dry-run` with exit 2.
- **`--agent` does *not* auto-apply.** Agent mode sets JSON + non-interactive defaults, but a library or vault write still needs an explicit `--yes`.
- **Gates cap the blast radius.** `--max-changes` defaults to 500 (50 under `--agent`); irreversible ops (merge, permanent delete, collection delete, `import snapshot` updates, `creators rename`, `creators audit fix`, `vault resolve --keep-vault|--keep-remote`) refuse to run without `--allow-destructive`.
- **Read-your-writes.** Supported mutation-envelope writes update an existing local mirror when they apply; a follow-up mirror read can see the change without another `sync`.
- **Journaled + reversible.** Each applied mutation-envelope run is recorded append-only (`journal list` / `journal show`) in the journal. `journal undo` checks the recorded library identity and refuses a mismatch. Local API writes identify the desktop database and library, and undo needs `--via local`. `journal undo <run-id>` reverses the reversible ops (individual tag and collection membership changes, supported tag renames, URL repairs by `attachments strip-write-markers`, `items enrich` DOI/abstract/citation-field/tag writes — which also takes out a provenance line the run added to Extra — and supported item creates with recorded keys (not `import pdf`), reversed by trashing the created item unless it now has children the run did not create; `items delete` trashes and `items restore` runs are reversed by the opposite toggle) and **loudly refuses** the rest (merges, permanent deletes, whole-list replacements by `items update`, other field overwrites) rather than guessing. `--batch` trashes or restores up to 50 items per request, for a large import. Vault writes use the same `--yes` approval gate but have a separate per-note report and no journal entry.
- **Local-state commands.** Commands that destroy local state preview by default and apply with `--yes`: `auth logout` and `profile delete`. Commands that only create local state apply directly: `auth set-token` and `profile save`.

---

## Import without making a mess

Bulk-import references through a review checkpoint. `import apply` writes only after you review and, if needed, edit the manifest.

![reviewable import pipeline: scan, resolve, apply](docs/assets/import-flow.svg)

```bash
zotio import scan ~/Downloads/papers          # read-only: triage new vs duplicate vs attach-candidate
zotio import resolve ~/Downloads/papers > manifest.json   # resolve DOIs → editable manifest
#   ... review and edit manifest.json ...
zotio import apply manifest.json --dry-run     # preview the writes
zotio import apply manifest.json --yes         # schema-valid creation via the Web API
```

- **Scan** classifies a folder of PDFs against your existing library — extracting DOIs from filenames or the PDF bytes, and comparing the file with your stored PDFs when no DOI matches — so you do not re-import what the synced mirror already holds.
- **Resolve** turns findings into an editable JSON manifest, enriching create-entries from CrossRef or DataCite. This is the human touchpoint.
- **Apply** creates schema-valid items, preview-first, with an explicit `--attach-mode none|linked-file|stored` contract. `stored` uploads the file bytes: `--via connector` hands the item and its file to Zotero desktop in one session, while the direct Web API route is guarded by the file-storage precondition (`--allow-zotero-cloud` to override).
  After an interrupted stored connector import, reconcile existing items and attachments before using `import apply --reimport` to permit another create. Older versions added a `#zotio-write-…` marker to the URL of each stored PDF; `zotio attachments strip-write-markers` removes those markers (preview first, `--yes` to apply, `journal undo` to put them back).
- **`import discover`** follows backward or forward citations from `--scope` into a reviewable manifest at `--output`. Use `--direction backward|forward|both` and `--min-count` to control selection.
- **`import monitor`** queries OpenAlex with `--author` or `--query`, plus `--since`, and writes a manifest at `--output`. It excludes works already in the synced mirror by DOI or normalized title. It keeps no saved state: overlap date windows between runs. Publication-date filters can miss newly indexed or backdated works, and works without DOIs are omitted.

Pass either discovery manifest through `import resolve`, review the result, then use `import apply`.

`resolve` fetches metadata by DOI (CrossRef, then DataCite, with an arXiv-to-DOI lookup for preprint PDFs); it does not resolve PMIDs or ISBNs. The one-shot importers take those identifiers directly: `import doi|pmid|arxiv|isbn|url|file|pdf`. They take the destination collection key with `--to`.

---

## Conflict-safe vault round-trip

Keep an Obsidian or Logseq vault in step with Zotero **in both directions** — without ever clobbering your prose.

![conflict-safe Obsidian/Logseq vault round-trip](docs/assets/vault-roundtrip.svg)

```bash
zotio vault sync              # preview: shows the notes it would write
zotio vault sync --yes        # Zotero → one Markdown note per item (idempotent)
zotio vault push --dry-run    # your ## Notes region → a managed Zotero child note
zotio vault pull --dry-run    # remote note edits → your ## Notes region (fast-forward only)
```

Each note has a **managed region** (frontmatter plus fenced title, abstract, and annotations blocks, refreshed on every sync) and **your region** (`## Notes`, prose preserved untouched). Write-back is fast-forward only: if both sides changed, `zotio` never merges blindly — it writes a **reviewable conflict artifact** under `_vault-zotero-conflicts/` and reports it, so divergence becomes something you resolve on purpose (`vault resolve --keep-vault | --keep-remote | --recreate`), never a silent overwrite. Run `vault audit` for a read-only preflight before any push.

Configure the vault once in `~/.config/zotio/config.toml` (the `--vault` flag overrides it):

```toml
[vault]
root = "~/Vaults/dev"    # ~ is expanded; base output dir
notes_dir = "Zotero"     # notes land in <root>/<notes_dir>
format = "obsidian"      # or "logseq"
```

---

## More that the GUI and `pyzotero` don't give you

### Library hygiene, integrity & analytics

- **`items retract-check`** — check every DOI against **Crossref's Retraction Watch data**: retractions, expressions of concern, and corrections, with notice DOIs and dates. Opt into the `library health` gate with `--check-retractions`. *(This one reads the network.)*
- **`collections gaps`** — citation-graph gap analysis: rank the papers your collection cites most that are **missing from your library** (OpenCitations + Semantic Scholar), then `import doi` them. *(Network too.)*
- **`items bibcheck <manuscript>`** — parse `\cite{}`/`@citekey` from `.tex` or pandoc Markdown, or read the Zotero citation fields in `.docx` and `.odt` files, and resolve every key against your library — unknown and ambiguous keys flagged, and an unknown key carries the closest keys in your library as an advisory suggestion when one is close enough to name, so a one-character typo is a named fix rather than a hand-grep of the `.bib`. `--fail-on-unknown` exits 11 for CI. `--check-retractions` also looks up the DOI of each cited item at CrossRef (network) and reports retractions (critical) and expressions of concern (high) at the citing line; a failed lookup counts as skipped. With a severity gate, a skip exits 9 unless a finding already fails the gate (exit 11).
- **`tags audit`** — group tags that differ only by case or whitespace, with item counts and **ready-to-run merge commands**. On a real 840-tag library it surfaced 53 duplicate groups in one pass.
- **`library stats`** — a one-command dashboard: items by type and year, top venues, PDF coverage, and optional intake buckets with `--added-by month|year`.
- **`items audit`** — count and list items missing PDFs, abstracts, DOIs, tags, or citation-core fields; `--verify-files` checks PDFs actually exist on disk.
- **`attachments restore <attachment-key> <backup-file>`** — preview recovery of a missing stored file. Use the attachment key from `items audit --verify-files`, not the parent key. Zotero desktop must supply the path and a matching MD5 checksum. Add `--yes` to copy the file into its existing folder. This never replaces a file or edits metadata.
- **`items duplicates`** — detect likely duplicates by DOI or title (attachments and notes excluded). `items duplicates resolve` acts on all eligible groups, with no key selector. By default it requires a valid matching DOI and the same normalized title. `--title` matches equal titles and can group different works. The merge fills empty fields only for items of the same type. It adds tags and collections, keeps related-item links outside the group, and records the duplicate under `dc:replaces`. It moves notes and attachments, except matching attachment copies it verifies have no notes or annotations. It trashes the duplicate last. Every merge needs `--allow-destructive`, a Zotero library ID, and an API key that can read notes.
- **`items citekey-conflicts`** — find missing or duplicate Better BibTeX keys before they break a LaTeX build.
- **`items find`** — resolve a DOI, ISBN, PMID, arXiv ID, citation key, URL, OpenAlex work ID, or exact title against the local mirror before importing a duplicate. A title matches whatever its case, whitespace, quote and dash styling, or trailing full stop, so a title pasted from a reference list resolves. If no selector matches, the command lists any close titles or citation keys it finds separately with a score. These are suggestions, not matches. The title search ranks up to 50 candidates, so no suggestions does not prove the paper is absent. The selectors are OR-ed, so a run that matched on another selector reports no near rows for the one that missed.

### Reading & synthesis

- **`items summarize`** — assemble a bounded, synthesis-ready bundle for an item or collection (citation + abstract + your annotations + a capped fulltext excerpt + known metadata gaps + a synthesis prompt) and hand it to any LLM. `zotio` does the budgeting; it never calls the model. Ask a question with `--focus "TERMS"` and each item instead carries the ranked PDF-text passages and annotations that match, with item and attachment keys — `--max-chars` caps the passages and `--max-annotations` the annotations — so a finding on page 30 beats the introduction. An item with no synced PDF text says so rather than reporting "no match".
- **`annotations export` · `annotations timeline` · `annotations search`** — pull highlights and notes as Markdown or JSON (`annotations export --output|-o` writes a file): exported per paper in reading order, listed by date, or searched by text.
- **`reading-list`** — a `to-read` tag queue with an `add` → `start` → `done` lifecycle for triaging what to read next.
- **`items note-template`** — generate a pre-filled Obsidian/Logseq reading note for an item.
- **`items open`** — print or launch a `zotero://` deep link to an item, collection, or PDF (cross-platform).
- **`library wrapped`** — your Zotero year in review: hero counts, monthly rhythm with peak highlight, a type-mix ratio bar, highlights (busiest day, longest streak, deep cut, most-annotated paper, top tag), top venues and full author names, PDF coverage — plus a shareable SVG card in four layouts via `--card-style overview|rhythm|picks|cycle` (the card below is `cycle`, crossfading through all three):

<p align="center">
  <img src="docs/assets/demos/wrapped-card.svg" alt="zotio library wrapped share card, animated: crossfades between an overview layout (hero count, type mix, highlights, monthly rhythm), a rhythm layout (streak, busiest day, favorite weekday, large month chart), and a picks layout (deep cut, most annotated, top tag, top venues and authors)" width="640">
</p>

### Enrichment (reads external APIs, writes Zotero)

- **`items enrich`** — fill missing DOIs and abstracts from **CrossRef → OpenAlex → Semantic Scholar**; fill missing citation fields from **CrossRef**; attach open-access PDFs from **Unpaywall**. The run journal records the fields written, the provider and the date for each item (`zotio journal show <run-id>`); nothing goes into Extra unless you pass `--provenance extra`, because Zotero exports an Extra line as the `note` of BibTeX and CSL JSON. `--strip-provenance` removes the provenance lines that older versions wrote. Each provider is paced for the whole run, and answers are cached for up to 30 days, so apply can reuse answers from a plain preview. An explicit `--dry-run` reads the cache without filling it. `--refresh` asks again, and `--providers crossref` limits a run to the providers you name. `--missing-citation` fills only blank fields supported by the item type, including provider-backed volume, issue, and pages. `--missing-mesh` proposes PubMed MeSH descriptors as automatic `mesh/<descriptor>` tags for items with a PMID or a DOI that PubMed knows, previews by default, and reports a PubMed outage as an error. `--validate` reports title, year, and render-field discrepancies against CrossRef, plus DOI registration failures from OpenCitations, without writing.
- **`items preprint-check`** — find arXiv preprints that now have a published CrossRef record; `preprint-check fix` upgrades them with the journal DOI — preview-first, journaled, and it never overwrites a conflicting DOI.

### Export & reproducibility

- **`items bibliography`** — render a shared scope with a CSL style, or export it as CSL-JSON, BibTeX, BibLaTeX, or RIS. Every format needs a Web API key for server-side rendering at `api.zotero.org`. CSL-JSON uses unique Better BibTeX citation keys for Pandoc and Quarto. `--manuscript paper.tex` (or a `.docx`/`.odt` written with the Zotero plugin) exports only the items a manuscript cites — in first-citation order for the export formats, while a CSL-rendered `bib` keeps its style's sort — and refuses (exit 11) on unknown or ambiguous citekeys. `--scope` accepts AND-joined cohorts such as `collection:KEY AND tag:NAME`.
- **`collections export`** — a whole collection and all its subcollections as one BibTeX, RIS, or CSL-JSON file. Items from the subtree are included recursively; the file does not encode collection hierarchy.
- **`export snapshot`** — a reproducible, resumable, fully paginated export (JSONL by default; `--format bibtex|ris|csljson`) with a `<output>.manifest.json` content manifest (sorted key+version + sha256) for drift detection and clean review handoffs. The manifest names the source library, and a JSONL snapshot also holds the collections and saved searches. With `--data-source local` a JSONL snapshot works offline from the synced mirror.
- **`import snapshot`** — restore a library from a JSONL snapshot, or copy it into another library or group, by Zotero key over the Web API. It creates what is missing under its archived key, updates what differs only with `--allow-destructive`, and never touches objects that exist only in the target. Attachments arrive as metadata without file bytes (`--attachments skip` leaves them out). It previews first; `--yes` applies.

### Freshness & schema

- **`sync` · `watch` · `tail`** — populate the mirror, keep it fresh with periodic incremental syncs, or stream live changes. An incremental sync against the Web API reads Zotero's deletion feed, so items, collections, and saved searches deleted elsewhere leave the mirror too. `watch --health` diffs `library health` between cycles and reports **new findings** to stdout or a webhook — hear about drift the cycle it appears. Add `--health-check-preprints` to also watch the library's arXiv preprints: a preprint that gains a published record is reported once as a `preprint_published` finding. Answers are cached for `--health-preprint-recheck` (default `7d`, at least `1h`), and a provider failure is logged as a skip, never an all-clear.
- **`schema drift`** — after a Zotero upgrade, detect item-type / field / creator-field changes against a saved baseline.

---

## Built for agents

`zotio` publishes a machine-readable trust model so an MCP host, CI job, or shell script can discover what's safe, fresh, and writable *before* it acts.

- **`--agent`** on any command: JSON + compact + non-interactive + no color, in one flag. (It never auto-applies writes.) Under `--json`/`--agent` a typed error without a command result or report prints one flat JSON object `{kind, code, message, hint?}` on stdout; a failed mutation keeps its `ok:false` envelope, and a `which` miss prints `{"matches":[]}` and exits 2.
- **`capabilities`** — the full command registry, each tagged with `operation`, `data_sources`, `write_target`, `destructive`, and `requires` preconditions. Commands with several write routes also list each route's target and preconditions.
- **`agent-context`** — a structured description of the whole CLI, embedding the registry and discovery hints, the `exit_codes` table, the `global_flags` (listed once, not per command), and `annotation_semantics`, which explains the three-state `mcp:read-only` annotation.
- **`which "<capability in your words>"`** — resolve a natural-language query to the command that does it.
- **Stable envelopes** — one mutation plan/result shape, one finding shape, and one exit-code contract across commands.

**Scope grammar** — one selection vocabulary across reads, audits, exports, enrich, and full-text search (`search QUERY --fulltext --scope collection:KEY` ranks and limits inside the cohort):

```
collection:KEY   tag:NAME   query:TEXT   item:KEY   saved-search:KEY
<arm> AND <arm>   # intersection, e.g. collection:KEY AND tag:NAME
```

Join arms with ` AND ` (capital letters, a space on each side) to select only the items that match every arm, for example `zotio items enrich --missing-doi --scope 'collection:ABCD2345 AND tag:include'`. The text splits only where ` AND ` is followed by another arm, so `query:trust AND safety` stays one query. `library` cannot be an arm of an intersection (exit 2). A saved-search arm that cannot be evaluated refuses with exit 9 instead of counting as empty.

`saved-search:KEY` is evaluated by Zotero desktop when it answers. When the desktop is not reachable or refuses local API access, zotio evaluates the synced search definition against the local mirror and prints a `notice:` line; `--data-source live` turns the fallback off. The local evaluator supports text fields, creator, tag, collection, item type, and date conditions with any/all join and the child-item flags. A search that uses any other condition (full text, notes, nested searches) exits 9 naming the condition.

**Exit codes** (the same table is in `SKILL.md` and under `exit_codes` in `agent-context --json`):

| Code | Meaning |
|------|---------|
| 0 | Success |
| 1 | General error: anything without a typed code, a write conflict, or a write where nothing applied for different reasons |
| 2 | Usage error: bad flag value, wrong argument count, invalid key, invalid enum or limit, mutually exclusive flags, missing input file; also a `which` miss and `--dry-run` on `sync`/`watch`/`tail`/`init`/`workflow archive` |
| 3 | Resource not found: the key or name does not exist |
| 4 | Authentication required |
| 5 | API error (upstream issue), or a metadata provider that `import` cannot reach |
| 7 | Rate limited (wait and retry) |
| 9 | Precondition unmet: unsynced store, a `sync` that would mix two libraries in one mirror, Zotero or the Web API unreachable when required, a writer lock is held, or the journal could not record a write that landed (the run held back its later writes; the writes it lists as applied landed, so read them before retrying) |
| 10 | Config error |
| 11 | Quality gate failed (`library health --fail-on`/`--fail-on-new`, `items bibcheck --fail-on`/`--fail-on-unknown`, `doctor --fail-on`, `export snapshot verify --fail-on-drift`, `schema drift --fail-on-drift`), or a manuscript has unresolved citekeys or includes (`items bibliography --manuscript`, `--follow-includes`) |
| 12 | Stale data (`--require-fresh`, `doctor --fail-on stale`, or a `saved-search:KEY` scope returns items the mirror lacks); run `zotio sync` and retry |
| 13 | Incomplete — a read was incomplete or a write partly failed for a non-conflict reason. A saved item with `filing_failed` also exits 13. If `filing_outcome` is `unknown`, check the collections first. Do not create the item again. |
| 14 | Timed out — `desktop wait --timeout` ended before Zotero's connector answered; wait again |
| 15 | Zotero is open but its connector is hung or off (`desktop wait`); tell the user rather than wait |
| 130 | Interrupted: Ctrl-C, SIGTERM or SIGHUP stopped the run (a write that landed in part exits 13; `watch` and `tail` in follow mode stop with 0) |

An explicit `--help` exits 0.

---

## Install

`zotio` comes in three pieces you can install independently: the **CLI** (the engine — everything runs through it), the **agent skill** (drives the CLI inside coding agents), and the **MCP server** (exposes the CLI to MCP hosts like Claude Desktop). Most people want the CLI; add the skill or MCP server for your agent of choice.

### 1. The CLI — `zotio`

**Homebrew (macOS):**

```bash
brew install orgmentem/tap/zotio
```

This installs both `zotio` and the `zotio-mcp` MCP server; `brew upgrade` tracks new releases.

**Linux (deb / rpm / apk):** there is no apt/dnf/pacman repository — the packages
are [GitHub release](https://github.com/OrgMentem/zotio/releases) assets. Install
with `dpkg -i`, `rpm -i`, or `apk add --allow-untrusted`; the
[install guide](https://orgmentem.github.io/zotio/guide/install/) has a snippet
that resolves the latest version and your architecture.

**Windows (WinGet / Scoop):** `winget install OrgMentem.zotio`, or
`scoop bucket add orgmentem https://github.com/OrgMentem/scoop-bucket && scoop install zotio`.
Both install `zotio` and `zotio-mcp`. WinGet can serve the previous version for
a short window after a release while Microsoft merges the version bump; Scoop
updates immediately.

**Prebuilt binaries:** every [GitHub release](https://github.com/OrgMentem/zotio/releases) ships archives for macOS, Linux, and Windows (amd64/arm64) with cosign-signed checksums and SBOMs. Unpack and put `zotio` on your `PATH`; on macOS clear the Gatekeeper quarantine (`xattr -d com.apple.quarantine zotio`), on Unix `chmod +x zotio`.

**From source:**

```bash
git clone https://github.com/OrgMentem/zotio && cd zotio && go build -o zotio ./cmd/zotio
```

Then let the CLI walk you through setup — Zotero detection, the local-API toggle, an optional Web API key, first sync, and a health check:

```bash
zotio init
```

### 2. The agent skill

A focused skill — bundled in this repo as [`SKILL.md`](SKILL.md) — that teaches a coding agent to drive the CLI directly (the most efficient path; no MCP server in the middle).

**Recommended — the [`skills` CLI](https://skills.sh)** (works across Claude Code, Cursor, Codex, Cline, opencode, and 40+ agents):

```bash
npx skills add OrgMentem/zotio          # detect your agents and install
npx skills add OrgMentem/zotio --list   # preview without installing
npx skills add OrgMentem/zotio -g       # install globally (all projects)
```

**Manual:**

- **Claude Code:** copy `SKILL.md` into `~/.claude/skills/zotio/SKILL.md` (or your project's `.claude/skills/zotio/`).
- **Any other agent:** point it at the raw file — `https://raw.githubusercontent.com/OrgMentem/zotio/main/SKILL.md` — or paste it into your agent's skill store.

### 3. The MCP server — `zotio-mcp`

`zotio-mcp` ships alongside the CLI — the macOS Homebrew cask and every release archive include both binaries. Register it:

```bash
# Claude Code
claude mcp add zotero zotio-mcp -e ZOTERO_API_KEY=<your-key>
```

For Claude Desktop, every [release](https://github.com/OrgMentem/zotio/releases) ships per-platform [MCPB](https://github.com/modelcontextprotocol/mcpb) bundles — download the `.mcpb` for your platform, double-click it, and Claude Desktop walks you through the install.

<details>
<summary>Claude Desktop manual JSON config (advanced)</summary>

Install the `zotio-mcp` binary and add to `~/Library/Application Support/Claude/claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "zotero": {
      "command": "zotio-mcp",
      "env": { "ZOTERO_API_KEY": "<your-key>" }
    }
  }
}
```

</details>

Desktop reads and eligible connector creates need no Web API key. Set `ZOTERO_API_KEY` for Web API edits and Web-only reads such as `items bibliography`. On Zotero 10 or later, run `zotio auth local` in the CLI to allow supported edits with `--via local`, including edits to writable groups. `items new` needs a Web API key unless you use `--via local`.

---

## Authentication

**Desktop reads** go to your Zotero desktop app at `localhost:23119` — no API key required while Zotero is running. First enable the local API in Zotero: **Settings → Advanced → "Allow other applications to communicate with Zotero."**

**Creating** a new personal-library item and saving its attachments together can work keyless through the local desktop connector. `attachments add --via connector` saves the file through the desktop, then moves it to an existing item. The move uses a Web API key if configured, or the permission from `zotio auth local` otherwise.

**Editing writes** (`items update`/`delete`/`move`, `tags` mutations) use the Web API by default. `items enrich` writes and most `import apply` creates need a Web API key. Writing a vault note to Zotero needs a Web API key. With a local base and no key, `vault push` previews, `vault pull`, and `vault resolve --keep-remote` can read notes from the desktop. For notes with `zotero_library: users/<id>`, zotio must know the matching user ID (`ZOTERO_USER_ID`). Otherwise `push` and `pull` skip those notes, and `resolve` exits 9. Configure the Web API key once:

```bash
printf %s "$ZOTERO_API_KEY" | zotio auth set-token --stdin     # or export ZOTERO_API_KEY=<key>
```

With Zotero 10 or later you can edit without a zotero.org key, also offline: run `zotio auth local` once, choose "Always Allow" in Zotero, and add `--via local` to the write command. See [Authentication](docs/guide/authentication.md) for the commands that support it.

Generate a key at <https://www.zotero.org/settings/keys>. The first Web API write prints a one-time stderr notice naming the target. To read while the desktop app is closed, set a key and `ZOTERO_BASE_URL=https://api.zotero.org/users/<id>`. Supported `--data-source local` reads use a synced mirror without the desktop app or a key. Run `zotio doctor` to see `writes:` for Web API key status and `local_writes:` for the desktop setup. A configured key does not prove write permission.

---

## Use

### Use the CLI directly

```bash
# 1. Verify Zotero is running and reachable
zotio doctor

# 2. Sync your library to local SQLite for offline search + analytics (--fulltext adds PDF text)
zotio sync --fulltext

# 3. See the shape of your library
zotio library stats

# 4. Certify it for a citation handoff (exit 11 if it fails the bar)
zotio library health --for citation --fail-on high

# 5. Search offline
zotio search 'automation trust' --fulltext --data-source local --json

# 6. Export annotations since a date as JSON for synthesis
zotio annotations timeline --since 2026-05-01 --limit 0 --json > since-may.json   # the default stops at 50
```

### Use the skill in a coding agent

Once installed (above), invoke `/zotio <query>` in Claude Code. The skill drives the CLI directly — the most efficient path, no MCP server in the middle.

### Use the MCP server in an agent host

Once registered (above), the MCP server exposes a **command-orchestration facade** (`command_search` / `command_run`) rather than one tool per endpoint — agents discover and drive the CLI the same way a human would (see [`dev/adr/0001-mcp-command-surface.md`](dev/adr/0001-mcp-command-surface.md); switch surfaces via `ZOTIO_MCP_SURFACE`). Commands that write local files expose `--dry-run`, and `annotations search` is available. Tool hints come from the capability registry: `destructiveHint` is true only for destructive commands and local file writers, and commands that read only the local mirror report `openWorldHint: false`. It also serves Zotero context as **resources** — `zotero://context`, `zotero://agent-context`, `zotero://status`, `zotero://schema`, `zotero://freshness`, `zotero://health/{scope}`, `zotero://capabilities`, and bounded graph resources (`collections/{key}/tree`, `items/{key}/children|attachments|context`) — plus guided **prompts** (prepare-library-health, prepare-import, sync-vault-safely, inspect-library, export-reading-notes, prepare-citation-export, synthesize).

---

## Output formats

```bash
zotio collections list                       # human table (JSON when piped)
zotio collections list --json                # JSON for scripting and agents
zotio collections list --json --select key,data.name   # only the fields you need
zotio collections list --dry-run             # no write of any kind; reads like this one still run
zotio collections list --agent               # JSON + compact + non-interactive + no color
```

Also available: `--csv`, `--plain` (`annotations export` and reports such as `library health` reject both with exit 2), `--quiet` (print nothing on stdout; the exit code is the answer, the CLI suppresses its usual error line too), `--compact`, and `--deliver stdout|file:<path>|webhook:<url>`. `--deliver` routes the command's output, also under `--dry-run`. `--select` exits 2 when none of its names match a field in a nonempty set of records. An empty result is not an error.

---

## Health check & troubleshooting

```bash
zotio doctor            # config, credentials, connectivity, cache freshness, write setup
zotio desktop status    # is Zotero desktop running, and does its connector accept imports?
```

- **`doctor: connection refused`** — open Zotero desktop and enable **Settings → Advanced → "Allow other applications to communicate with Zotero."**
- **`items missing-pdf` / analytics / any mirror reader fail with exit 9** — the local mirror is not synced. Run `zotio sync` first; the `synced_store` precondition envelope says so.
- **`annotations export` outputs empty sections** — PDF annotations must be made in Zotero's built-in PDF reader, not an external app.
- **`citekey-conflicts` finds no keys** — install the Better BibTeX extension. zotio reads its `citationKey` field through the local API, then falls back to pinned keys in `Citation Key:` lines in Extra.
- **Authentication errors (exit 4)** — Check the credential source with `zotio auth status`. Check the key and its permissions at <https://www.zotero.org/settings/keys>.

---

## Configuration

Config file: `~/.config/zotio/config.toml`. Static request headers can be set under `[headers]`; per-command overrides take precedence.

An explicit `--config` path must exist, or the command exits 10. Exceptions are `init`, `auth set-token`, `auth logout`, help, version, and completion.

| Variable | Default | Description |
|---|---|---|
| `ZOTERO_API_KEY` | unset | Required for writes that go to the Zotero Web API and for Web API reads (see `ZOTERO_BASE_URL`). Local desktop reads need no key. Configure once by piping the token into `zotio auth set-token --stdin`. |
| `ZOTERO_USER_ID` | from config | Overrides the Web API user ID, so writes route without a `keys/current` lookup. |
| `ZOTERO_BASE_URL` | config value | Overrides the API base URL. Set `https://api.zotero.org/users/<id>` to read from the Web API while the desktop app is closed. A `/groups/<id>` base selects the group's mirror and journal. Run `zotio sync` to fill the group mirror after an upgrade. An address outside these Web API paths or this machine's `http://` addresses exits 10. |
| `ZOTERO_CONFIG` | `config.toml` in the config directory | Path of the config file to load. |
| `ZOTERO_PROFILE` | unset | Profile name; the `--profile` flag takes precedence. `zotio-mcp` also reports it at startup. |
| `ZOTERO_PROFILE_DIR` | auto-discovered | Pins the Zotero desktop profile directory instead of discovering it. |
| `ZOTERO_GROUP` | unset | Group library ID; the `--group` flag takes precedence. It replaces the group of a `--profile`, except in a workflow step that names its own profile. `zotio-mcp` requires a numeric ID. |
| `ZOTERO_QUEUE_TAG` | `to-read` | Tag that `reading-list` uses as its queue. |
| `ZOTERO_CONFIG_DIR`, `ZOTERO_DATA_DIR`, `ZOTERO_STATE_DIR`, `ZOTERO_CACHE_DIR` | platform default | Absolute directory for that kind of file. Each takes precedence over `ZOTERO_HOME` and the XDG variables. |
| `ZOTERO_HOME` | unset | Absolute base directory; `config`, `data`, `state`, and `cache` subdirectories live under it. |
| `ZOTIO_DEMO` | unset | Any value other than empty or `0` selects the bundled demo store and ignores your config, API key and `ZOTERO_BASE_URL`. `--data-source auto` means `local`; `--data-source live`, `sync`, `watch`, `tail` and applied library writes refuse with exit 9. `init`, `auth set-token`, and `auth logout` refuse with exit 10 while it is set. |
| `UNPAYWALL_EMAIL` | unset | Contact email that `items enrich` uses for Unpaywall lookups. |
| `OPENALEX_API_KEY` | unset | OpenAlex key for `items enrich`. Without it, requests share a free daily budget; when that is spent, OpenAlex is skipped and the warning says when the budget resets. |
| `SEMANTIC_SCHOLAR_API_KEY` | unset | Semantic Scholar key for `items enrich`. Without it, Semantic Scholar is tried once per lookup and skipped after three refusals in a row. |
| `ZOTIO_MCP_SURFACE` | `facade` | `mirror` registers one MCP tool per command; any other value keeps the `command_search` and `command_run` pair. |
| `ZOTIO_MCP_TRANSPORT` | `stdio` | Transport for `zotio-mcp` (`stdio` or `http`). |
| `ZOTIO_MCP_TOKEN` | generated per run | Bearer token that the `zotio-mcp` HTTP transport requires. `--mcp-auth-token-file` takes precedence. When neither is set, the server generates a token for each start and writes it to a private file in the state directory. |
| `ZOTERO_FEEDBACK_ENDPOINT` | unset | Public `https://` URL that receives `zotio feedback` entries as JSON. Entries always go to `~/.zotio/feedback.jsonl` first; they are posted only with `--send` or `ZOTERO_FEEDBACK_AUTO_SEND`. |
| `ZOTERO_FEEDBACK_AUTO_SEND` | off | `1`, `true`, or `yes` posts each feedback entry to the endpoint without `--send`. A failed automatic send prints a warning and the command still exits 0. |

---

## Command reference

Run `zotio --help` for the full command list, or `zotio <command> --help` for any subcommand. Ask the CLI directly when you know the goal but not the command:

```bash
zotio which "export bibtex for a collection"
```

<details>
<summary>Top-level commands</summary>

`agent-context` · `analytics` · `annotations` · `attachments` · `auth` · `capabilities` · `collections` · `completion` · `creators` · `demo` · `desktop` · `doctor` · `export` · `feedback` · `groups` · `import` · `init` · `items` · `journal` · `library` · `profile` · `reading-list` · `schema` · `search` · `searches` · `sync` · `tags` · `tail` · `vault` · `version` · `watch` · `which` · `workflow`

</details>

## Sister project: *papio*

zotio manages and safeguards your Zotero library. [*papio*](https://github.com/orgmentem/papio) is the acquisition side: it finds and downloads validated, provenance-tracked PDFs from open access and your own institutional subscriptions through your normal browser, then hands them to zotio for preview-first import. If your library has items without PDFs, *papio* fills them.

---

## Sources & inspiration

Built by studying these projects and resources:

- [**cli-anything-zotero**](https://github.com/PiaoyangGuohai1/cli-anything-zotero) — TypeScript
- [**54yyyu/zotero-mcp**](https://github.com/54yyyu/zotero-mcp) — Python
- [**pyzotero**](https://github.com/urschrei/pyzotero) — Python
- [**kujenba/zotero-mcp**](https://github.com/kujenba/zotero-mcp) — Python
- [**jbaiter/zotero-cli**](https://github.com/jbaiter/zotero-cli) — Python
- [**dhondta/zotero-cli**](https://github.com/dhondta/zotero-cli) — Python
- [**Combjellyshen/ZoteroBridge**](https://github.com/Combjellyshen/ZoteroBridge) — TypeScript
- [**RaulSimpetru/zotero-library-mcp**](https://github.com/RaulSimpetru/zotero-library-mcp) — Python
- [**introfini/mcp-server-zotero-dev**](https://github.com/introfini/mcp-server-zotero-dev) — TypeScript
- [**piiinpiiins/zotero-mcp-local**](https://github.com/piiinpiiins/Zotero-MCP-lite) — Python
- [**mcp-for-zotero**](https://mcpforzotero.alejandroarnaud.dev) — hosted service

---

Licensed under MIT.

Zotero is a registered trademark of the [Corporation for Digital Scholarship](https://digitalscholar.org/). zotio is an independent project and is not affiliated with or endorsed by Zotero or the Corporation for Digital Scholarship.
