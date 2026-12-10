# ADR 0014 — `items enrich`: provider policy, match guards, and provenance

**Status:** Accepted (2026-12-10)

## Context

`items enrich` asks external providers for missing metadata. A run over 58
items without a DOI showed four defects.

- **Rate limits lost the run.** CrossRef answered HTTP 429 on 21 requests and
  Semantic Scholar on 47; the command exited 5 and printed no plan, although
  11 answers had arrived. Only the PubMed path was paced.
- **The providers changed.** OpenAlex meters by credits: without an API key a
  request draws on a daily budget shared by everyone on the caller's IP, and
  an exhausted budget answers 429 with a `Retry-After` of hours. CrossRef's
  polite pool advertises 3 requests per second and 3 in flight, and refuses
  27% of requests at that rate. Keyless Semantic Scholar refuses almost every
  request under load. OpenCitations moved to another host; zotio refuses a
  redirect to another host, so `collections gaps` failed for every item.
- **A title match is not an identity.** A preprint received the DOI of its
  published version. A work received the DOI of a different work with the
  same title by another first author.
- **The audit line polluted bibliographies.** Every apply appended
  `zotio: <fields> added via <provider> on <date>` to Extra. Zotero exports
  Extra as the `note` field of BibTeX, BibLaTeX and CSL JSON, and many styles
  print it.

## Decision

**One policy for every provider.**

- One limiter per provider for the whole run. The advertised rate is an upper
  bound: CrossRef runs at half of it and within its concurrency limit. Each
  429 or 503 doubles the interval (bounded); a streak of answers recovers it.
- `Retry-After` is honoured as a hold for every waiting worker. Three attempts
  per request. One minute of extra waiting per provider per run; then the
  provider is skipped for the run and named once.
- OpenAlex: the credit headers stop the provider before the next refusal;
  `OPENALEX_API_KEY` is sent only as a bearer header.
- Semantic Scholar without `SEMANTIC_SCHOLAR_API_KEY`: one attempt per lookup,
  dropped after three refusals in a row.
- `--providers` restricts the set, so a keyless run can still reach a definite
  answer from every provider it consults.
- Errors carry the provider, the operation and a cause class. They never
  quote a URL, the contact address or a key.

**Every item gets an outcome, and a partial read is exit 13.** `resolved`,
`not_found` (every consulted provider answered), `incomplete` (one answered,
another could not be consulted), `lookup_failed` (none answered), `guarded`,
`ambiguous`, `skipped`. Exit 0 when every answer is definite; 13 when some
items are incomplete or failed and others were answered (with `--yes` the
resolved items are still applied); 7 when rate limits blocked everything. An
apply error keeps its own code.

**Answers are cached.** Under the data directory, keyed by provider, kind and
the exact query sent (without contact parameters or keys): 30 days for an
answer that carries the requested field, 7 days otherwise; errors are never
cached. A plain preview fills the cache; an explicit `--dry-run` only reads.

**A DOI needs corroboration.** `--match guarded` (default): whole family name
of the first creator, year within one, compatible work type; a preprint takes
a DOI only with positive preprint evidence (work type, or the preprint form of
a shared DOI prefix); a DOI refused on one provider's evidence is not accepted
from another. `--match title` restores the old rule.

**Provenance lives in the journal.** The default writes no line to Extra. The
journal operation records provider, fields and date. `--provenance extra`
keeps the old line. `--strip-provenance` removes lines that earlier versions
wrote, and nothing else.

## Consequences

- The same 58 items: 6 resolved (each verified against the registry), 2 wrong
  candidates guarded, 50 not found, exit 0 with `--providers crossref`.
  365 abstract lookups met 2 refusals; 428 citation lookups met 3.
- A user without keys gets fewer abstracts and subjects than before OpenAlex
  metered access. The warning says how to get a separate budget.
- Guards can refuse a true match when the library's item type differs from
  the registry's. Such items show as `guarded` with the candidate DOI.
- Provenance no longer travels with the library to other machines. The trade
  is deliberate: a reference list must not carry tool notes.

## Alternatives rejected

| Alternative | Why not |
|---|---|
| Trust the advertised rate | The limit is shared per IP; the measured refusal rate at that pace was 27%. |
| Treat "fallback not consulted" as not found | It reports a definite answer that no one gave. |
| Keep the Extra line and prefix it differently | No Extra syntax is ignored by all of Zotero's exporters. |
| A child note for provenance | It adds an item per enriched parent and shows in the library. |
