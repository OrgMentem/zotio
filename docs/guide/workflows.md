# Workflows & triggers

A **workflow** chains several `zotio` steps into one reviewed run with one preview, one approval, and a shared run ID for journaled writes (vault steps use their own reports instead of journal entries), with data flowing between steps, conditionals, and resume. It is the automation counterpart to [safe-by-default writes](../concepts/write-safety.md): the same preview-first, one-`--yes` contract, stretched from a single command to a whole plan. Steps run in order with no rollback, so a later failure leaves earlier successful writes applied.

## What you'd use it for

**Fill missing DOIs in one reviewed pass.** Check the library, then enrich the missing-DOI queue in one scope — as a single operation you approve once:

```json
{ "steps": [
  { "name": "diagnose", "args": ["library", "health", "--for", "all", "--json"] },
  { "name": "fix", "args": ["items", "enrich", "--missing-doi", "--scope", "collection:ABCD2345"] }
]}
```
```bash
zotio workflow run fix-dois.json          # see exactly what it would change
zotio workflow run fix-dois.json --yes    # apply it all on one approval
```

The diagnose step reports the gaps; the fix step selects its own missing-DOI queue inside the scope rather than consuming the health output. `items enrich` requires at least one category flag; select the matching flags for other gaps (`--missing-abstract`, `--missing-pdf`, and the rest). The preview shows the whole plan; one `--yes` runs it.

**Prove a bibliography is submission-ready.** Chain the checks that gate a paper so one command says pass or fail. `--fail-on-unknown` makes the bibcheck step exit 11 when a cited key is unknown or ambiguous; without it bibcheck only reports findings. Record the baseline first with `zotio export snapshot --output corpus.jsonl`, which writes the `corpus.jsonl.manifest.json` sidecar the verify step reads:

```json
{ "steps": [
  { "args": ["items", "bibcheck", "thesis.tex", "--fail-on-unknown"] },
  { "args": ["export", "snapshot", "verify", "corpus.jsonl.manifest.json", "--fail-on-drift"] }
]}
```

**Keep the library tidy automatically.** Attach a hygiene workflow to the sync loop — it runs when the library changes and stays quiet when it doesn't:

```bash
zotio watch --workflow nightly-hygiene.json --workflow-on-change
```

!!! tip "Just one command?"
    Run a single command directly. Use a workflow when steps feed each other or must apply together.

## Select cohorts, enrich MeSH terms, watch preprints

**Combine cohorts with AND.** Join two or more `--scope` arms with ` AND ` (capital letters, a space on each side) to select only the items that match every arm. It works wherever `--scope` works, including `library health`, `items audit`, `items enrich`, `items summarize`, `items bibliography`, and `vault sync`:

```bash
zotio library health --scope 'collection:ABCD2345 AND tag:include' --fail-on high
zotio items enrich --missing-doi --scope 'collection:ABCD2345 AND tag:include'
```

The text splits only where ` AND ` is followed by another arm (`collection:`, `tag:`, `item:`, `query:`, `saved-search:`). So `query:trust AND safety` stays one query, and lowercase `and` never splits. `library` cannot be an arm (exit 2). A saved-search arm that cannot be evaluated refuses with exit 9; it never counts as empty.

**Saved searches without the desktop.** Zotero desktop evaluates `saved-search:KEY` when it answers. When the desktop local API is unreachable or refuses access, zotio evaluates the synced search definition against the local mirror and prints a `notice:` line. `searches run KEY` does the same, and `--data-source local` forces the local evaluation; `--data-source live` turns the fallback off. The local evaluator supports text fields (title, publication title, publisher, DOI), creator, tag, collection, item type, and date conditions, with any/all join and the child-item flags. A saved search with any other condition (full text, notes, nested searches) exits 9 and names the condition; zotio never returns a partial result.

**Tag biomedical items with MeSH terms.** `items enrich --missing-mesh` reads an item's PMID (the PMID field or a `PMID:` line in Extra), or looks up its DOI in PubMed, and proposes the record's MeSH descriptors as automatic `mesh/<descriptor>` tags, for example `mesh/Neoplasms`. A DOI match is accepted only when the PubMed record lists the same DOI. Items that already carry a `mesh/` tag are skipped, and so are records PubMed has not indexed yet. It previews by default and writes only with `--yes`. `--email` (or `UNPAYWALL_EMAIL`) is optional here; it gives NCBI a contact address. If PubMed is down or rate-limits, the command exits with an error. The items whose lookup failed get no MeSH terms; with `--yes`, the items whose lookup succeeded are still tagged.

```bash
zotio items enrich --missing-mesh --scope collection:ABCD2345 --email you@example.org          # preview
zotio items enrich --missing-mesh --scope collection:ABCD2345 --email you@example.org --yes    # apply
```

**Watch for preprints that get published.** `zotio watch --health --health-check-preprints` also watches the arXiv preprints in the library. Each cycle it looks up in arXiv and CrossRef the preprints whose last answer is older than `--health-preprint-recheck` (default `7d`; accepts `168h`, `7d`, or `2w`; at least `1h`). When a preprint gains a published record, the watch output and the `--health-webhook` payload carry one new `preprint_published` finding, once. The finding points at `zotio items preprint-check fix`, which previews the update before it writes. `--health-check-preprints` requires `--health`, and `--health-preprint-recheck` requires `--health-check-preprints` (exit 2 otherwise). `--health-scope` limits the preprints that are checked. Answers are cached in the state directory (`watch-preprints.json`). A provider failure is a logged skip that keeps the last known answer. Each cycle makes at most 50 lookups, so a large library is covered over several cycles.

```bash
zotio watch --health --health-check-preprints --health-webhook https://example.org/hook
```

## Back up, restore, or copy a library

A JSONL `export snapshot` holds a library's items, collections, and saved searches, and its manifest names the library it came from. `import snapshot` is the inverse: it reconciles a library with the snapshot by Zotero key, over the Web API, so it needs a Web API key with write access.

```bash
zotio export snapshot --output library.jsonl                     # writes library.jsonl and library.jsonl.manifest.json
zotio import snapshot library.jsonl --max-changes 6000           # preview: names both libraries and lists the writes
zotio import snapshot library.jsonl --max-changes 6000 --yes     # apply
zotio sync                                                       # refresh the local mirror
```

- **Missing objects are created under their archived keys.** Collections come first, parents before children, then items, child items, and saved searches, at most 50 objects per request. Raise `--max-changes` to the number of creates and updates in the plan.
- **Changed objects are updated only with `--allow-destructive`.** The update is field by field, and it removes the fields, tags, and collection memberships that the archived record does not have. Changing an item's trash state also hides or shows its children.
- **Objects that exist only in the target are never touched.** A restore does not delete what you added after the snapshot.
- **No file bytes.** Attachments arrive as metadata, with their annotations (`--attachments metadata`, the default); `--attachments skip` leaves them out.
- **Interrupted runs.** Run the same command again. It reads the target's current state, checks versions before each write, and leaves records that already match.

To copy a library into another one, point the command at the target: `--group <id>` for a group, or the key of another account. A copy keeps merge links (`dc:replaces`) and rewrites related-item links between the copied items to the target library. A group target skips linked-file attachments. If the manifest does not name its source library, pass it with `--source-library users/<id>` or `--source-library groups/<id>`.

Items that the run created are journaled, so `journal undo <run-id>` trashes them again.

## Preview, then apply

```bash
zotio workflow run workflow.json          # preview: write steps run --dry-run, non-previewable steps are skipped, read-only steps run
zotio workflow run workflow.json --yes    # apply the whole workflow on a single approval
```

Without `--yes`, the runner injects `--dry-run` into every step that writes to Zotero, writes a local file, or declares its own `--dry-run`, while read-only steps run normally, so the plan reflects real data and a preview never rewrites an export, report, or baseline. A step that cannot preview, such as `sync`, is skipped with the reason `not previewable; runs only on apply`. `--yes` approves the workflow; destructive steps also require invocation-level consent. Each journaled mutation gets its own journal `run_id`, and all of them share one `workflow_run_id`. Vault steps are not journaled, so `journal list --workflow <id>` does not show them. There is no rollback: if a later step fails, earlier successful writes stay applied.

Steps inherit `--config` and `--group` from the invocation unless they set their own; a group stored in a step's `--profile` counts as its own. `--max-changes` on `workflow run`, `watch --workflow`, or `tail --workflow` caps each mutation; a step can only lower that cap. A step that names no runnable command fails.

A preview also withholds `--deliver`: the step runs, but its output goes to no file or webhook, and the step report gives the reason `--deliver file runs only on apply` (or `webhook`). This also applies to `watch --workflow` and `tail --workflow` without `--yes`: a scheduled workflow whose steps post reports needs `--yes`. The `--deliver` of the `tail` invocation itself is not a step and still delivers.

A step may declare `--allow-destructive`, but that declaration does not approve the workflow. Apply also requires `zotio workflow run workflow.json --yes --allow-destructive`. Without that invocation flag, the runner exits 9 before any step runs and names the steps that require consent. The human preview marks destructive steps and shows their plans, even when a step suppresses its normal output. MCP `workflow_submit` uses the same rule: set its top-level `allow-destructive` to `true`, along with `yes`, to approve destructive steps. A step's flag alone cannot approve them.

Invocation-level consent does not add `--allow-destructive` to every step. Declare it only on steps that need it, so read-only steps retain their normal flags. For triggered workflows, pass `--yes --allow-destructive` to `watch --workflow` or `tail --workflow`. `tail` rejects `--allow-destructive` without `--workflow`.

The runner syncs each checkpoint file and its containing directory before executing the next step. Windows skips the directory sync because the platform does not support it.

```bash
zotio journal list --workflow <id>    # the entries that run created
zotio journal undo <run-id>           # preview the reversal of one entry's reversible parts
zotio journal undo <run-id> --yes     # apply it, as with any write
```

The workflow ID is not an undo handle: `journal undo` and `journal show` take the `run_id` of one entry, so undo each listed entry in turn. `journal undo` reverses only the reversible operations and reports the rest as refused, so review the run's journal entries before assuming everything came back.

Undo checks the recorded library identity. Web writes use the numeric Zotero library. Local API writes use the desktop database and library, and undo needs `--via local`. For a single recorded library, undo exits 2 on a mismatch and 9 if it cannot confirm the library. For a run with mixed library evidence, undo checks each change it would reverse. It exits 9 if any such change lacks a verified library or belongs to another library. For a run with no library evidence, undo checks the label and warns you to confirm the account. Undo of a create leaves an item live, and reports a conflict that names the children, when the item now has notes or attachments that the run did not create. To undo a large import faster, add `--batch`: it trashes or restores up to 50 items per request, each item still reports its own status, and the undo continues past a failure.

!!! note "Rules the runner enforces"
    - `--dry-run` wins over `--yes` for a new run. `--resume` requires `--yes` without `--dry-run`.
    - The workflow owns approval: steps that embed their own `--yes`, `--dry-run`, or `--resume` are rejected.
    - A step's `--allow-destructive` declaration requires `--allow-destructive` on `workflow run` itself before apply.
    - Steps inherit `--group`, `--config`, `--max-changes`, `--agent`, and `--no-input`. `workflow run` refuses `--data-source`, `--via`, `--connector-target`, `--timeout`, `--rate-limit`, `--no-cache`, `--continue-on-error`, `--max-failures`, `--ignore-missing`, and `--allow-zotero-cloud` (exit 2), because the steps do not get them: put them in the `args` of each step that needs them. `watch --workflow` and `tail --workflow` refuse them too, except `--timeout` and `--rate-limit`, which apply to their own requests and not to the steps, and `watch --data-source` with `--health-scope`.
    - A `${...}` placeholder is *data* — it fills a flag's value but can't build a flag name or redirect a step to another command.

## How it works

A workflow is a JSON file: an optional `vars` map, an optional `continue_on_error`, and an ordered list of `steps`. Each step is a named `zotio` argument vector, optionally with `stdin_from` (plus `stdin_select`), `stdin_trigger`, and `when`.

A key the runner does not know, such as `if` instead of `when`, is refused with exit code 2 before any step runs; the message names the step and the accepted keys. `watch --workflow` and `tail --workflow` refuse the file at start. To annotate a workflow, use `description`, `$comment`, or `$schema`: they are accepted at the top level, in a step, and in `when`, and the runner ignores them.

### Variables

Declare `vars` and reference them as `${vars.NAME}` in any step argument; override per run with repeatable `--var`:

```bash
zotio workflow run workflow.json --var PROJECT=demo
```

An undeclared `--var` name is rejected (a typo guard).

### Data flow between steps

A named step's output is addressable downstream:

- `${steps.NAME.output}` — the trimmed stdout of an earlier step, substituted into a later step's arguments.
- `${steps.NAME.json:PATH}` — one string, number, or boolean selected from an earlier step's JSON output, substituted into a later step's arguments.
- `"stdin_from": "NAME"` — pipe an earlier step's raw stdout into this step's stdin.
- `"stdin_from": "NAME", "stdin_select": "PATH"` — pipe the values selected from that step's JSON output instead, one per line. This is the form `--keys-from -` reads.

That is how one step's findings become the next step's input. Only stdout flows into data; stderr never does. In preview mode the substituted values are the *preview* outputs.

#### Selecting JSON fields

A selector `PATH` walks the step's JSON output. Separate fields with dots. After a field, brackets work on an array:

| Selector part | Selects |
| --- | --- |
| `result.key` | the `key` field of the `result` object |
| `findings[0]` | element 0 of the `findings` array |
| `findings[]` | every element of the array |
| `findings[kind=missing_doi]` | the elements whose `kind` field equals `missing_doi` |
| `[0].key` | the `key` of element 0 when the output itself is an array |

Field names use letters, digits, `_`, and `-`. A selector has at most 256 characters and 32 parts. This workflow enriches only the items that `library health` reports as missing a DOI:

```json
{ "steps": [
  { "name": "diagnose", "args": ["library", "health", "--for", "all", "--json"] },
  { "name": "fix", "args": ["items", "enrich", "--missing-doi", "--keys-from", "-"],
    "stdin_from": "diagnose", "stdin_select": "findings[kind=missing_doi].item_key" }
]}
```

The runner checks every selection and fails closed:

- The step fails if the output is not exactly one JSON value, a field is missing, an index is out of range, or a value has the wrong type.
- An argument takes exactly one string, number, or boolean. A selector that can return a list (`[]` or `[field=value]`) is rejected when the spec loads.
- `stdin_select` writes each selected string, number, or boolean on its own line, and a selected array contributes its elements. Objects, `null`, and values with line breaks fail the step.
- A selection with no values skips the step (reason `stdin_select selected no values`). The step never gets an empty key list.
- A selected value fills an argument value only. The runner checks the command and the flag names after substitution, so a value such as `--yes` or a subcommand name is refused.

The checkpoint stores each step's raw output, so `--resume` selects the same values again.

### Conditionals

Run a step only on an earlier step's outcome with `when`:

```json
{ "name": "notify", "args": ["...", "..."], "when": { "step": "fix", "is": "failed" } }
```

`is` is one of `ok`, `failed`, or `skipped`. By default a failed step stops the run; set `"continue_on_error": true` so the workflow proceeds and `when` branches (a cleanup or notify step) can react.

## Interrupted runs resume

An applied run records its progress in `<spec>.checkpoint.json` for a personal library or `<spec>.group-<id>.checkpoint.json` for a group. A base URL that ends in `/groups/<id>` selects the group checkpoint even without `--group`. If both libraries are known, `--resume` refuses another library's checkpoint (exit 2). To continue an interrupted run:

```bash
zotio workflow run workflow.json --yes --resume
```

Resume is spec-hash- and variable-verified: it refuses if the spec or the resolved `--var` set changed since the checkpoint (exit 1), if `--config` differs (exit 9), or if a step's `--profile` now selects another group (exit 2). A step whose completion is uncertain is **not** silently replayed: a failed step that created objects, or may have, blocks the resume. A `when` skip is decided again if the step it names runs again. A run started by a trigger also keeps its change batch in the checkpoint, and resume uses that batch. Re-running `--yes` while a checkpoint exists is refused — resume it, or delete the sidecar to start over. A successful run removes the sidecar. A run that an older version approved with an unknown key in its file still resumes, with a warning; resume it before you correct the file, because an edited file no longer matches the checkpoint.

Older versions could leave a shared checkpoint without a library name. If a group run finds one, it stops with exit 9. For a personal run, select the personal base URL, unset the group and finish the run with `--yes --resume`. Otherwise, check the writes of each completed step before you remove the checkpoint. Do not repeat a step that already wrote its changes.

## Triggers

If `tail` finds the group's position in the old personal mirror, it stops instead of skipping earlier deletions. Use `--db` with the old path to continue from that position. To start from the current records, use `--db` with the group path once. The error gives both paths. If a workflow still needs an earlier batch of events, process it first with the old path and `--follow=false`.

Run a workflow automatically when the library changes by attaching it to the sync loop:

```bash
zotio watch --workflow workflow.json          # after every successful sync cycle
zotio watch --workflow workflow.json --workflow-on-change   # only after a cycle that changed the mirror
zotio tail items --workflow workflow.json     # once after a poll cycle that emitted change events
```

`tail` follows `collections`, `items`, `searches`, or `tags`; any other name exits 2. Use the Web API for a complete feed: set `ZOTERO_BASE_URL=https://api.zotero.org/users/<id>` and an API key. Zotero desktop reports no deletions, and `tail tags` refuses it (exit 9). On Zotero 7 to 9, each poll reads the whole listing, because a filtered one leaves out local changes that Zotero has not uploaded. `tail` rejects `--dry-run`, because each poll delivers its events and moves the cursor.

`watch --workflow` fires after each successful sync; `tail --workflow` fires only on cycles that saw events, or that still owe a failed run (quiet otherwise). Triggered runs follow the same contract: they **preview unless the `watch`/`tail` invocation itself carries `--yes`**. With `watch`, a trigger failure is logged and the loop continues. After a complete `tail` poll, zotio delivers the events and advances the cursor before the workflow runs, and the events the workflow has not run for are recorded next to the local database. A failed trigger is retried on the next poll, alone and together with any newer events, without delivering the earlier events again; with `--follow=false`, `tail` exits with an error and the next run retries it. Workflows must be idempotent: a crash after a successful run can repeat it. A failed *applied* trigger leaves its checkpoint (in either command) — later applied triggers refuse until you resume or delete it (`zotio workflow run workflow.json --yes --resume`).

Add `--workflow-on-change` (it requires `--workflow`) to run the workflow only after a cycle that changed the local mirror. A change is a row that sync stored, rewrote with different content, or reaped because the object is gone upstream (an erased collection or a purged trash row). Tags and schema rows that come back unchanged are not changes. Changes to the watched resources that another zotio process synced since the last cycle (a manual `zotio sync`, an MCP client, `workflow archive`) count too, also across a restart of `watch`. The first cycle of a workflow has no earlier cycle to compare with, so it counts only its own changes. These do not count: local writes that no sync brought in, full text from `sync --fulltext`, a sync into another `--db`, and a sync that the workflow itself runs. An unchanged cycle logs `workflow skipped: library unchanged`. A cycle whose sync failed, or in which any resource failed, never runs the workflow; its changes wait for the next complete cycle.

### Changed keys from `tail`

A workflow that `tail` starts can read the change batch of that poll cycle. The batch is this JSON document:

```json
{ "source": "tail", "resource": "items",
  "events": [ { "event": "upsert", "resource": "items", "key": "AAAA2222" },
              { "event": "trash", "resource": "items", "key": "TTTT2222" },
              { "event": "delete", "resource": "items", "key": "DDDD4444" } ],
  "upsert_keys": ["AAAA2222"],
  "trash_keys": ["TTTT2222"],
  "delete_keys": ["DDDD4444"] }
```

Read it with the same selectors: `${trigger.json:PATH}` in an argument, or `"stdin_trigger": "PATH"` for stdin. `"stdin_trigger": "upsert_keys"` feeds `--keys-from -` with only the changed records:

```json
{ "steps": [
  { "name": "tag-new", "args": ["items", "tags", "add", "--tag", "to-read", "--keys-from", "-"],
    "stdin_trigger": "upsert_keys" }
]}
```

```bash
zotio tail items --workflow tag-new.json          # preview each change batch
zotio tail items --workflow tag-new.json --yes    # apply each change batch
```

- `upsert_keys` lists each upserted key once. Deleted keys are only in `delete_keys`, also when the same key was upserted earlier in the batch.
- `trash_keys` lists items that changed and are in the trash. They are not in `upsert_keys`. A restored item is an upsert, and a permanently deleted item is in `delete_keys`. Trashing a parent item reports the parent only, not its children. The Zotero desktop can leave trashed items out of its answer; use the Web API to get them.
- A batch without upserts skips the `upsert_keys` step (reason `stdin_trigger selected no values`). The step never runs with an empty key list, so it cannot select the whole library.
- The batch is data. It never approves a write: the run previews unless `tail` itself has `--yes`.
- A successful preview uses up its batch. A later `tail … --yes` does not apply the changes that an earlier preview showed; it applies only the changes that arrive after it. To write the previewed keys, run the command directly on them.
- The first poll (no stored cursor) lists the current records, not changes. So does a poll that finds a library version lower than the cursor, for example after an upgrade to Zotero 10. `tail` skips a workflow that reads trigger values on such a poll and logs `workflow skipped`.
- A cycle with more than 500 events also skips that workflow and logs the count. A partial key list would leave changed records out, so the runner does not cut the batch. The cursor still advances; run the workflow over an explicit scope to cover those records.
- `stdin_trigger` cannot be combined with `stdin_from`.
- A workflow that reads no trigger values runs exactly as before, on every cycle with events.
- A spec that reads trigger values cannot run without a batch: `zotio workflow run` refuses it with exit code 9. `watch --workflow` passes no batch, so such a spec fails there too. Only `--yes --resume` of an interrupted triggered run can continue it, with the stored batch.

## From an agent — `workflow_submit`

Over MCP, an agent submits a workflow inline through the dedicated `workflow_submit` tool rather than the local-file `workflow run` runner (which stays CLI-only). Each submitted step names a mirrorable command and is validated against the **same per-command safe-flag allowlist as `command_run`**, then executed through the same preview-first runner — previewing unless the submission sets `yes`. Steps accept `stdin_from` with `stdin_select`, and the runner validates the selector exactly as for a local spec. See the [MCP server guide](mcp-server.md) and the [MCP tools reference](../reference/mcp-tools.md).

## See also

- [Safe-by-default writes](../concepts/write-safety.md) — the mutation contract workflows extend.
- [Command reference › `zotio workflow`](../reference/commands.md) — every flag, generated from the binary.
