# Zotero API behavior

`zotio` talks to Zotero over its **local HTTP API** (`http://localhost:23119/api`) — the same native API the desktop app exposes, not Better BibTeX's JSON-RPC. That choice is what makes the CLI durable across Zotero major versions, but it comes with a few behaviors worth understanding.

## Two backends, split by intent

```mermaid
flowchart LR
    U[zotio command] --> K{read or write?}
    K -->|read| L[Local API<br/>localhost:23119<br/>· no key ·]
    K -->|new item| C[Desktop connector<br/>localhost:23119<br/>· no key ·]
    K -->|edits by default / enrich| W[Zotero Web API<br/>api.zotero.org<br/>· key required ·]
    K -->|supported edits with local permission| L
    L --> M[(local SQLite mirror)]
    W -. syncs down to .-> D[Zotero desktop]
```

- **Reads** are served locally and are **keyless**, except Web-only reads such as `items bibliography`, which need a key. `zotio` also keeps a synced SQLite mirror so reads can run offline — see [Local read parity](local-read-parity.md).
- **New items** in a personal library generally prefer the keyless desktop connector. `items new` needs a Web API key for `/items/new` even on the connector route. With `--via local` it builds the template from the desktop schema instead. `import file` uses the Web API unless you pass `--via connector`. `import apply` creates items through the Web API except for `recognize` entries, `--fetch-pdf` and `--attach-mode stored`, which can use the connector.
- **Other writes** use the Zotero **Web API** by default. Enrichment and vault note write-back always need a Web API key.

## Edits through the local API

Zotero 10 and later accept supported edits with `--via local` after you run `zotio auth local`. With that permission, `items create` and `items new` can switch from the connector to the local API under `--via auto` to preserve manual tags. `attachments add --via connector` saves bytes through the desktop, then moves the attachment to an existing item. The move uses the Web API if you have a Web API key, or the local permission otherwise. See [Authentication](../guide/authentication.md#editing-without-a-key-zotero-10).

- With a Web API key configured, edits **auto-route** by default to `api.zotero.org` (ordinary library reads stay local; `vault push` reads its managed note from the Web write target). A one-time notice on stderr names the target. Web API writes sync back down to your desktop.
- With **no** key, a Web API apply that needs to write fails with an exit-9 precondition naming `ZOTERO_API_KEY` and `zotio auth set-token --stdin`. Keyless previews still read the local plane, and no-op applies can succeed. A new-item create that qualifies for the keyless desktop connector route above still applies locally.

!!! tip "Check write setup"
    `zotio doctor` reports the Web API key status under `writes:`. This does not confirm write permission. With the desktop API, `local_writes:` reports the setup for `--via local`.

!!! warning "Version conflicts"
    `items update --yes` reads the item from the write target, builds its plan, and sends the version it read. An edit after that read causes a conflict, not an overwrite. A preview reserves nothing: the later `--yes` run reads the item again. To protect the version you previewed, pass its `expected_version` as `version` in the `--stdin` body. A version conflict (`412`) means an intervening write won the race or the request supplied an outdated explicit version. Review the current item and retry. `sync` refreshes the local mirror but does not clear the precondition by itself.

## Enable the local API

Desktop reads require the local API; keyless item creation uses it to confirm the new item. Turn it on once:

**Zotero → Settings → Advanced → "Allow other applications on this computer to communicate with Zotero."**

Without it, requests return `403`.

## Schema endpoints are global

Item-type and field schema endpoints (`itemTypes`, `itemFields`, …) are served globally, not under your library. `zotio`'s `schema` commands and `schema drift` handle the routing for you — you don't need to think about it. After a Zotero upgrade, run:

```bash
zotio schema drift        # detect new/removed item types & fields
```

## Keeping up with Zotero releases

Zotero now ships every 6–10 weeks. New releases almost always add *fields and data* rather than endpoints, so `schema drift` is the tool to catch what changed. The Web API v3 surface is stable and versioned; the local API is the evolving one.

!!! note "For maintainers"
    The full endpoint coverage matrix, known gaps, and the refresh procedure to re-run after a Zotero upgrade live in the repo at `dev/zotero-api-coverage.md`.
