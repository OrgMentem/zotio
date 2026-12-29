---
template: home.html
---

`zotio` is **the trust-and-automation layer for Zotero**: local-first search and auditing, preview-first Web API writes for safe change, and bounded, provenance-tagged context for humans, scripts, and MCP agents. Use it to prove a library is ready, fix it safely, ingest material with review, or give agents and vaults trustworthy context.

## How it works

Most reads stay on your machine. `items bibliography` and `items cite` with a custom `--style` need a Web API key for server-side rendering. **Creating a new item** in a personal library generally prefers the local desktop connector (`localhost:23119`, no key). **Edits** use the Web API by default. On Zotero 10 or later, `zotio auth local` lets you make supported edits with `--via local`. `attachments add --via connector` moves the attachment to an existing item with a Web API key or, without one, that local permission. Writes are preview-first. Item updates read their version from the write target at apply time, and supported changes update an existing local mirror.

<div class="zotio-diagram-wrap">
--8<-- "docs/assets/architecture.svg"
</div>

| Plane | Backend | Needs a key? |
|---|---|---|
| **Read** | Local Zotero API (`localhost:23119`) + synced SQLite mirror | No (Web API-only reads such as `items bibliography` need one) |
| **Write — new item** | Desktop connector for eligible personal creates; Web API or Zotero 10 local API otherwise | `items new` needs a Web API key unless you pass `--via local`. Most `import apply` creates need one. |
| **Write — edits** | Zotero Web API (`api.zotero.org`) by default | Yes, except for [supported local edits](guide/authentication.md#editing-without-a-key-zotero-10) |
| **External** | CrossRef · OpenAlex · Semantic Scholar · Unpaywall · OpenCitations | No (feeds enrich/import) |
| **Local-only** | Files, desktop launch, vault file sync, introspection | No |
| **Vault push / resolve --keep-vault** | Zotero Web API note write-back | Yes — configured once |
| **Vault pull / resolve --keep-remote** | Local vault file writes; Web API note reads | Yes — configured once |

Run [`zotio doctor`](reference/commands.md) to check connectivity and cache freshness. The `writes:` line reports Web API key status, not write permission.

## Quickstart

```bash
zotio doctor                       # verify Zotero is running and reachable
zotio sync                         # mirror your library to local SQLite
zotio items retract-check          # check every DOI against Crossref's Retraction Watch data
zotio library health --for citation --fail-on high   # fit to cite? (exit 11 if not)
zotio items bibcheck paper.tex --fail-on-unknown     # every \cite{} resolves? (exit 11 if not)
zotio search 'automation trust' --data-source local --json
```

**No Zotero yet?** `zotio demo` seeds a bundled sample library — 34 classic papers, one genuinely retracted. `library health`, `items bibcheck`, `search`, and `items retract-check` run with no desktop app and no API key under `ZOTIO_DEMO=1`. `sync` and library writes need your own library. `ZOTIO_DEMO=1 zotio items retract-check` queries Crossref over the network to find the retracted paper:

![zotio demo tour](assets/demos/demo-tour.gif)

New here? [Install the CLI](guide/install.md), then [authenticate](guide/authentication.md) if you need writes.

## Missing PDFs?

If your library has items without PDFs, [*papio*](https://github.com/orgmentem/papio) finds and downloads validated, provenance-tracked PDFs from open access and your own institutional subscriptions through your normal browser, then hands them to zotio for preview-first import.

## Where to go next

<div class="grid cards" markdown>

- **[Install](guide/install.md)** — the CLI, the agent skill, and the MCP server.
- **[Authentication](guide/authentication.md)** — keyless reads; when you need a Web API key.
- **[Obsidian / Logseq vault](guide/vault.md)** — conflict-safe, two-way note round-trip.
- **[Command reference](reference/commands.md)** — every command, generated from the binary.
- **[CI for your bibliography](guide/ci.md)** — gate a paper or thesis repo on library health, with a live badge.
- **[Workflows & triggers](guide/workflows.md)** — chain steps into one previewed, one-approval, resumable run; fire them automatically on library changes.
- **[Use in a coding agent](guide/agent-skill.md)** — drive the CLI from Claude Code or any agent (or via MCP).
- **[Highlights](reference/highlights.md)** — the hero features `zotio which` resolves against.
- **[Capabilities & trust model](reference/capabilities.md)** — read/write classification for every command.
- **[Zotero API behavior](concepts/zotero-api.md)** — local vs. Web API, writes, schema.
- **[Safe-by-default writes](concepts/write-safety.md)** — how the mutation engine protects your library.

</div>
