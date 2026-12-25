# Authentication

`zotio` is keyless for the common case and only needs a Zotero Web API key when a write can't go through the local desktop connector, or for the few reads that only the Web API serves, such as `items bibliography`.

## Reads — no key for local reads

Local reads go to your Zotero desktop app at `localhost:23119`. No API key is required for these reads while Zotero is running. Web-only reads, such as every `items bibliography` format, need a key and fail without one. Enable the local API once:

**Zotero → Settings → Advanced → "Allow other applications to communicate with Zotero."**

## Connector creates

Creating new items in a personal library can run without a key through the local desktop connector (the channel the browser "Save to Zotero" button uses). With your personal library selected in Zotero, the commands whose connector route needs only a running Zotero desktop are `items create`, the `import` commands (`import doi`, `import url`, `import file`, `import pmid`, `import arxiv`, `import isbn`), `import pdf` (without `--to`, `--collection-name` or `--on-duplicate attach`), and, within `import apply`, `recognize` entries, `--fetch-pdf` and `--attach-mode stored`. Other `import apply` creates go to the Web API. An `items create` object that carries its own `key` goes to the Web API, because the connector cannot keep a caller's key. `items create` and `items new` also send child items, attachments, annotations, and items with relations to the Web API, and refuse them with `--via connector` or `--connector-target`. Zotero desktop stores the tags of a connector create as automatic tags, or drops them if it is set not to tag items automatically; use `--via web` to keep manual tags. `items new` always needs a Web API key, because it fetches the `/items/new` template from the Web API, which the local API does not serve. `attachments add` needs a key on every route, including `--via connector`, because the route finishes with a Web API write that moves the attachment to its parent.

## Editing writes — key required

Editing writes route to the Zotero Web API and need a key:

- `items update` / `delete` / `move`, `items enrich`, `attachments strip-write-markers`
- `tags` mutations, `collections` create/update/move/delete
- `vault push` / `pull` / `resolve`, most of `import apply`, `import snapshot`
- `items duplicates resolve`, `items delete --permanent` and `items trash empty`, whose key must also be able to read the library's notes (exit 9 otherwise)

Zotero hides notes from a key without notes access, so such a key would destroy them unseen. With such a key, `tags rename` and `tags delete` warn that notes may be left out, and `journal undo` leaves created items in place.

Configure it once:

```bash
printf %s "$ZOTERO_API_KEY" | zotio auth set-token --stdin     # or export ZOTERO_API_KEY=<key>
```

`auth set-token` saves immediately unless you pass `--dry-run`; it does not require `--yes`.
The key lives in `credentials.toml` in the data directory, separate from the config file.
An agentcookie-managed store keeps the key in its config file instead.

An `api_key` in a `--config` file is ignored while `credentials.toml` holds different credentials.
zotio warns about it on stderr, and the next config save removes the key from that file.
Set `ZOTERO_API_KEY` to use another key for one run.

Without a key, an apply that needs a Web API mutation fails with a precondition error (exit 9).
The error names `ZOTERO_API_KEY` and `zotio auth set-token`.
Previews that read the local plane and applies that need no mutation can still succeed without a key.
Commands that need Web API reads, including `vault push`, still require a key for those reads during preview.

Generate a key at <https://www.zotero.org/settings/keys>. The first Web API write prints a one-time stderr notice naming the target. To read live while the desktop app is **closed**, set a key and `ZOTERO_BASE_URL=https://api.zotero.org/users/<id>`; a key alone keeps reads on `localhost:23119`. Group libraries that the desktop app holds need no key to read; reads from an already synced local mirror (`--data-source local`) need no key.

!!! info "Why writes route to the cloud"
    zotio uses Zotero's local API for reads only, so mutations are auto-routed to the Web API (which syncs back down to your desktop). The [capabilities reference](../reference/capabilities.md) lists the write target and requirement for every command, and [Safe-by-default writes](../concepts/write-safety.md) covers the mutation engine.

## Check writability

```bash
zotio auth status       # show the credential source; this does not verify the key
zotio doctor           # report Web API writability and desktop connector reachability
zotio auth logout      # preview removal of stored credentials
zotio auth logout --yes # remove stored credentials
```

`auth logout` clears stored credentials; it does not revoke the key at Zotero or unset an environment variable.
Use Zotero's key settings to revoke a key.

The `doctor` report uses these `writes:` values:

- `available (auto-routed to Web API; reads stay local; the key itself is not checked here)`
- `unavailable (zotio writes through the Web API, not the local API; set ZOTERO_API_KEY)`
- `available (Web API)`
- `needs ZOTERO_API_KEY (Web API)`

These values describe Web API writes. The separate connector check describes desktop connector availability.
