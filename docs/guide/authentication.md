# Authentication

You need a Zotero Web API key for Web API writes and Web-only reads such as `items bibliography`. Desktop reads, personal connector imports and supported local edits on Zotero 10 do not need a Web API key.

## Reads — no key for local reads

Local reads go to your Zotero desktop app at `localhost:23119`. No API key is required for these reads while Zotero is running. Web-only reads, such as every `items bibliography` format, need a key and fail without one. Enable the local API once:

**Zotero → Settings → Advanced → "Allow other applications to communicate with Zotero."**

## Connector creates

Creating new items in a personal library can run without a key through the local desktop connector (the channel the browser "Save to Zotero" button uses). With your personal library selected in Zotero, the commands whose connector route needs only a running Zotero desktop are `items create`, the `import` commands (`import doi`, `import url`, `import file`, `import pmid`, `import arxiv`, `import isbn`), `import pdf` (without `--to`, `--collection-name` or `--on-duplicate attach`), and, within `import apply`, `recognize` entries, `--fetch-pdf` and `--attach-mode stored`. Other `import apply` creates go to the Web API. An `items create` object that carries its own `key` goes to the Web API, because the connector cannot keep a caller's key. `items create` and `items new` also send child items, attachments, annotations, and items with relations to the Web API, and refuse them with `--via connector` or `--connector-target`. Zotero desktop stores the tags of a connector create as automatic tags, or drops them if it is set not to tag items automatically; use `--via web`, or `zotio auth local` (see below), to keep manual tags. `items new` needs a Web API key for the `/items/new` template, except with `--via local`. `attachments add` needs a Web API key. Only `--via connector`, which ends with an edit that moves the attachment to its parent, also accepts the permission from `zotio auth local`.

## Editing without a key — Zotero 10

Zotero 10 and later can take edits directly. Allow it once, with Zotero open:

```bash
zotio auth local       # Zotero shows a dialog: choose "Always Allow"
zotio items tags add ABCD2345 --tag read --via local --yes
```

The edit goes to the desktop app, works offline, and is visible to the next read. Zotero sends it to zotero.org when it syncs.

- `--via local` works with `items create`, `new`, `update`, `move`, `add-to-collection`, `delete`, `restore` and `trash empty`, `items tags add` and `remove`, `collections` create, update, move and delete, `tags rename`, `delete`, `prune` and `audit fix`, `creators rename` and `audit fix`, `reading-list`, and `journal undo`. Every other library write refuses it with exit 2, and nothing is sent to zotero.org instead.
- With `--via auto`, `items create` and `items new` use this permission for items with manual tags. The connector can change or drop those tags. An explicit connector target or `--fetch-pdf` keeps the connector route.
- `attachments add --via connector` uses this permission to move the attachment when you have no Web API key.
- "Allow" grants a single write, so zotio does not keep that answer.
- The local key is stored in `local-write-keys.toml` in the data directory, one per Zotero database. Revoke it in Zotero with **Settings → Advanced → "Clear Write Authorizations"**.
- Undo a run on the route it used: `zotio journal undo <run-id> --via local`.
- A profile can store `via=local`. Workflow steps do not receive `--profile`, so `workflow run`, `watch --workflow` and `tail --workflow` refuse such a `--profile` with exit 2. Set `ZOTERO_PROFILE` instead, or drop `--profile` and put `--via local` in the steps.

## Editing writes — key required

Without `--via local`, editing writes route to the Zotero Web API and need a key:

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
    Unless you pass `--via local`, zotio uses Zotero's local API for reads only, so mutations are auto-routed to the Web API (which syncs back down to your desktop). The [capabilities reference](../reference/capabilities.md) lists the write target and requirement for every command, and [Safe-by-default writes](../concepts/write-safety.md) covers the mutation engine.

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
- `unavailable without --via local (see local_writes); other writes go through the Web API: set ZOTERO_API_KEY`
- `available (Web API)`
- `needs ZOTERO_API_KEY (Web API)`

These values describe Web API writes. `local_writes:` tells whether `--via local` is set up. The separate connector check describes desktop connector availability.
