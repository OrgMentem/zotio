# ADR 0002 — Local read parity is a first-class zotio subsystem

- **Status:** Accepted (2026-07-01).
- **Scope:** `internal/store/query.go` (the local query layer) and the `resolveLocal*` read path in `internal/cli/data_source.go`.
- **Deciders:** enieuwy.
- **Supersedes framing of:** a proposed generic planner layer for local read parity across resource workflows.

## Context

`zotio` targets Zotero's **local API** for reads and mirrors synced data into a local SQLite store so `--data-source local` (and `auto` fallback) work offline. The promise of offline mode is **parity**: a command that returns a key set live returns the same key set locally after sync, with the same scoping — not an accidental whole-library dump.

That parity is not free. The store is a generic `resource_type → JSON` cache; reproducing a live endpoint's semantics locally means replaying its filters/sort/pagination against JSON columns. This began as a Zotero-aware **item** query planner (`store.ItemQuery` + `QueryItemsContext`, curated FTS via `buildSearchDocument`/`SearchByTypeContext`). The current subsystem includes:

- `internal/store/query.go` provides Zotero-specific item scoping, sort-field mapping, and FTS document construction.
- `QueryItemsContext` consumers include `collections_bundle.go`, `import_scan.go`, `items_summarize.go`, `vault_sync.go`, and `internal/mcp/resources.go`. CLI and MCP search use `SearchContext`; they do not call `SearchByTypeContext`.
- `data_source.go` dispatches item, tag-list/tag-get, subcollection, and trash planners. `savedsearch_local.go` evaluates the supported saved-search subset for scope resolution and `searches run`.

The proposal that triggered this ADR promoted `ItemQuery` into a **broad generic query-planner layer with per-resource planner interfaces** for collections, tags, searches, children, saved-search results, and export scopes — routing *all* local reads through planner interfaces with provenance flags.

Two facts make the framing, not just the priority, wrong:

1. **The layer already exists and is load-bearing.** It is not a candidate abstraction to be *introduced*; it is an owned subsystem to be *named and bounded*. The open question was never "should there be a query layer" — there is one, with a dozen callers — but "is it deliberate, or an accident we keep patching."
2. **A generic per-endpoint translator is over-built.** Zotero read endpoints have genuinely different shapes (item scoping vs. tag name filters vs. saved-search condition evaluation). A uniform planner interface would abstract over differences that don't rhyme, to serve offline traffic most of which is item reads. That is exactly the speculative abstraction to resist.

## Decision

**Declare local read parity a first-class, deliberately-bounded zotio subsystem, and grow it per demonstrated per-resource need — not as a generic planner layer.**

Concretely:

1. **`internal/store/query.go` is the owned local read model.** New scoped local reads add a typed query (fields + one SQL builder) here, mirroring `ItemQuery`/`QueryItemsContext`. This is a hand-written Zotero read model, not a generated artifact — it is a subsystem, documented by this ADR.

2. **`resolveLocal` dispatches by path to per-resource planners.** Each planner returns `(data, handled, err)`. `handled=false` means the path belongs to another planner or the generic fallback. Recognized item-list paths with unsupported `--since-version` or `--format` return `handled=true` and an exit-9 precondition requiring the live API. They never fall through to an unscoped dump. Item, tag, subcollection, and trash planners preserve their resource-specific scope; saved-search evaluation uses its own bounded evaluator. The generic fallback applies pagination and warns about unreproducible filters on remaining paths. Top-level collections return an explicit unsupported-scope error.

3. **Provenance carries a scoped flag.** A planner-served read sets `prov.Scoped = true`; a generic-dump read does not. Callers and agents can distinguish "this local result reproduced the live scope" from "this is a best-effort dump." This is the requested *provenance flag* — kept, but as a boolean on the existing envelope, not a new interface layer.

4. **Grow by demonstrated value, one resource at a time.** No planner is built ahead of a real consumer. Precedence: item children (done — feeds offline annotation export) > generic pagination (done) > tag-resource filtering (done, see Amendments) > saved-search results (done as a scope fallback, see Amendments) > unifying `search` through `resolveRead` (deferred, cleanup).

### What we explicitly do NOT build

- A generic `Planner` interface abstracting over all resource shapes.
- Per-resource planners for endpoints with no offline consumer (speculative parity).
- Local evaluation of saved-search condition sets **beyond the supported operator subset**. Inside the subset it exists (see Amendments); outside it the evaluator refuses rather than approximates.

## Consequences

- **The subsystem is legible.** A reader/agent knows `query.go` + `resolveLocal*` is *the* local read model, owned here, with a fixed extension pattern — not a pile of endpoint patches.
- **`Scoped` provenance is a stable contract.** Offline/agent workflows can gate on "was this reproduced or dumped."
- **Bounded blast radius.** Each new resource is a typed query + a `resolveLocal<Resource>` + parity tests; it can't silently change item behavior.
- **The proposed generic planner layer is rejected as over-built** and split into per-resource follow-up work (tags and saved-search, both now done; unify search, deferred), each gated on its own demonstrated need. The umbrella stays deferred.
- **Tradeoff (accepted):** we forgo a single uniform read abstraction. Adding a resource is a small amount of near-duplicated builder code rather than implementing an interface. For a read model over heterogeneous Zotero endpoints, explicit-per-shape is more honest than a lowest-common-denominator interface.
- **Regeneration risk is now documented:** this ADR is the carry-forward record for the subsystem.

## Alternatives considered

| Option | Why not |
|---|---|
| **Generic query-planner layer** (proposal) | Over-built: uniform interface over heterogeneous endpoint shapes to serve mostly-item offline traffic. Speculative parity for endpoints with no consumer. |
| **Leave it unnamed** (no ADR) | The layer is already load-bearing (12 callers); leaving it unnamed guarantees drift and repeated "is this the right place" questions. |
| **Move parity upstream to cli-printing-press** | The generic *dump* + freshness plumbing is generic and could go upstream; the *Zotero-aware* scoping (item types, sort fields, saved-search operators, FTS document) is domain-specific and belongs to zotio. Generic mechanics may still be filed upstream separately. |
| **Per-resource planners, grown on demand (chosen)** | Matches the code that already exists, keeps the extension pattern fixed and testable, and refuses abstraction ahead of need. |

## Validation

- Consumer examples: `QueryItemsContext` in `collections_bundle.go`, `import_scan.go`, `items_summarize.go`, `vault_sync.go`, and `mcp/resources.go`; `SearchContext` in `search.go` and `mcp/tools.go`. `SearchByTypeContext` remains a store API, not a CLI/MCP consumer path.
- Slices A (item children) and B (generic pagination + warning scoping) implemented under this pattern, each with fixture-backed parity tests and mutation checks; `go build ./...` and `go test ./internal/cli/ ./internal/store/` green.

## References

- `dev/api-routing-contracts.md` (zotio uses the local API for reads only / evolving surface).

## Amendments

- **2026-07-08:** The generator was retired; this ADR is the carry-forward record for the local read parity subsystem.
- **2026-10-12:** Tag-resource filtering is implemented (`resolveLocalTagList` in `data_source.go`, covered by `data_source_local_query_planner_test.go`; commits `a443d2a`, `b8051a4`). Decision item 4 no longer lists it as deferred.
- **2026-10-12:** Saved-search evaluation is implemented as an offline fallback for `--scope saved-search:KEY` (`internal/cli/savedsearch_local.go`, wired into `resolveScopeLive` and `searches run`; covered by `savedsearch_local_test.go`). Decision item 4 no longer lists it as deferred, and the "do NOT build" line now bounds it instead of forbidding it. The decisions:
  - **Live stays authoritative.** Zotero evaluates every condition type, so a reachable desktop answers first. The mirror is consulted only when the desktop is not the configured base, does not answer, or refuses with HTTP 403; `--data-source live` disables the fallback. The result carries `scopeResult.LocalEvaluation` (which search, how fresh the mirror, why live was skipped) and a stderr notice.
  - **Explicit operator subset, no partial evaluation.** The evaluator replays Zotero's `search.js` semantics for text fields, `creator`/`author`/`editor`/`bookAuthor`, `tag`, `collection` (+ `recursive`), `itemType`, `date`/`dateAdded`/`dateModified` (`is`/`isNot`/`isBefore`/`isAfter`), `joinMode`, `noChildren`, and `includeParents`/`includeChildren`/`includeParentsAndChildren`. `anyField` is replayed only with an empty value, the row Zotero saves for an untouched new search: `contains ""` selects items that have any field value, tag, creator, or annotation text, and `doesNotContain ""` selects nothing (see the `anyField` entry in the `savedsearch_local.go` file comment for the source lines). A definition with any other condition, operator, or value (full text, notes, `anyField` with a value, nested saved searches, condition groups, `isInTheLast`, LIKE wildcards, a collection the mirror does not hold, a mirrored item date it cannot parse) is refused whole. The precondition detail names each offending part; the unmet `live_local_api` precondition (exit 9) is the outcome, never a smaller cohort.
  - **Deviation from the "typed query in `query.go`" pattern.** Zotero matches text after accent, case, quote, and dash folding (`normalizeForSearch`), which SQLite cannot reproduce over the JSON mirror. The evaluator therefore loads the mirrored items and evaluates in Go. `query.go` is unchanged.
  - **`searches run` uses it too.** `--data-source local`, and the auto fallback when the results endpoint cannot execute the search (network error or 404), evaluate the synced definition and print the matched item payloads plus the descendants the live endpoint adds (child attachments and notes of a match, and annotations of those attachments or of a matched attachment; trashed ones excluded) in item-list order. `--data-source live` never falls back. An unsupported condition keeps the `live_local_api` refusal. The capability entry became three routes (default declares nothing, `local` requires `synced_store`, `live` requires `live_local_api`), probed by `TestCapabilityRequiresMatchesOfflineBehaviour`.
- **2026-12-25:** The item-list planner changed in two ways.
  - **More refusals, and one evaluation in Go.** Besides `--since-version` and `--format`, it exits 9 for `sort=addedBy`, `sort=numItems`, and any `qmode` other than `titleCreatorYear`; an unknown sort field is a usage error. The quick search (`q`) is evaluated in Go (`data_source.go`), not in SQL, because it matches after Zotero's text folding; it passes the selected keys to the typed query.
  - **The desktop wins over api.zotero.org.** `itemType` and `tag` filters follow the desktop local API: negated alternatives are ORed, a negation never selects an annotation, and each filter also searches the children of the previous result, so a `/top` list can return a child.
