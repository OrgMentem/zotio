// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// typed capability + preconditions registry — the
// single machine-readable source of truth for what each command does (read/
// write/destructive), where it writes, and what it requires (live desktop API,
// a Web API key, a synced store, Better BibTeX). Agents select safe commands and
// pre-flight preconditions from this instead of parsing --help.

package cli

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
)

// Precondition vocabulary. These strings are the contract shared with the
// per-command precondition_unmet envelopes (see library_health.go, ensure_live.go).
const (
	preconditionLiveLocalAPI     = "live_local_api"
	preconditionWebAPIKey        = "web_api_key"
	preconditionSyncedStore      = "synced_store"
	preconditionBetterBibTeX     = "better_bibtex"
	preconditionDesktopConnector = "desktop_connector"
	preconditionLocalWriteKey    = "local_write_key"
	// preconditionZoteroFileStorage guards commands that upload attachment
	// bytes through the Zotero Web API file-upload protocol, which always
	// writes into Zotero's own cloud storage. It is unmet when Zotero desktop
	// is configured to keep files somewhere else (see file_storage_guard.go).
	preconditionZoteroFileStorage = "zotero_file_storage"
)

// localStateWriteTarget names the installation plane a command mutates:
// stored credentials, named flag profiles, the local feedback log, and
// first-run setup. It distinguishes local-state writes from library
// writes (web_api), the local vault (local_vault), and desktop-connector
// creates (desktop_connector).
const localStateWriteTarget = "local_state"

// localFileWriteTarget names the plane of a command that writes local files
// the user names (export, baseline, report, card). It marks a command whose
// operation is "read" because it does not change the library.
const localFileWriteTarget = "local_file"

type capabilityEntry struct {
	Path        string   `json:"path"`
	Operation   string   `json:"operation"` // read | write | sync | introspect | other
	DataSources []string `json:"data_sources,omitempty"`
	WriteTarget string   `json:"write_target,omitempty"` // web_api | local_state | local_vault | desktop_connector | local_file
	Destructive bool     `json:"destructive,omitempty"`
	Requires    []string `json:"requires,omitempty"` // describes the default route; routes carry the full truth
	// Routes splits a command with more than one write path into one entry per
	// route, each carrying its own Requires. The first route must be the
	// default, and the top-level Requires/WriteTarget describe that route
	// alone — NOT a union — so consumers written before Routes keep reading
	// the same meaning they always had.
	Routes []capabilityRoute `json:"routes,omitempty"`
}

type capabilityRoute struct {
	Via      string   `json:"via"`
	Requires []string `json:"requires,omitempty"`
}

// connectorCreateCapability describes item-creation commands whose default
// machine-readable contract remains the Web API route, but which can also
// create in a personal library through a running Zotero desktop connector.
// Keep this value immutable: capabilityOverrides shares its route slices.
var connectorCreateCapability = capabilityEntry{
	Operation:   "write",
	WriteTarget: "web_api",
	Requires:    []string{preconditionWebAPIKey},
	Routes: []capabilityRoute{
		{Via: "default", Requires: []string{preconditionWebAPIKey}},
		{Via: "connector", Requires: []string{preconditionDesktopConnector}},
	},
}

// items new needs the Web API key even on its connector route because it
// fetches the global /items/new template before routeCreateItem creates the
// validated item through Zotero desktop.
var connectorTemplateCreateCapability = capabilityEntry{
	Operation:   "write",
	WriteTarget: "web_api",
	Requires:    []string{preconditionWebAPIKey},
	Routes: []capabilityRoute{
		{Via: "default", Requires: []string{preconditionWebAPIKey}},
		{Via: "connector", Requires: []string{preconditionWebAPIKey, preconditionDesktopConnector}},
	},
}

// liveOnlySourceCapability describes reads that accept --data-source auto or
// live and never the mirror.
var liveOnlySourceCapability = capabilityEntry{
	Routes: []capabilityRoute{
		{Via: "default"},
		{Via: "live", Requires: []string{preconditionLiveLocalAPI}},
	},
}

// capabilityOverrides carries the safety-critical metadata that cannot be
// derived from Cobra annotations: preconditions, write targets, and
// destructiveness. Keys are full command paths (root name stripped). The
// builder merges these onto the annotation-derived base; a test asserts every
// key resolves to a real runnable command so the table never goes stale.
var capabilityOverrides = map[string]capabilityEntry{
	// `searches run` executes a saved search. Zotero desktop evaluates the
	// conditions, so live is authoritative; --data-source local, and the auto
	// fallback when the desktop cannot answer, evaluate the synced definition
	// against the mirror (savedsearch_local.go, ADR-0002). That evaluator
	// supports only an operator subset and refuses the rest with the
	// live_local_api precondition, so the local route claims the mirror and
	// the live route claims the desktop; auto can use either, so the default
	// route declares nothing. The offline probe seeds a supported search.
	"searches run": {
		Routes: []capabilityRoute{
			{Via: "default"},
			{Via: "local", Requires: []string{preconditionSyncedStore}},
			{Via: "live", Requires: []string{preconditionLiveLocalAPI}},
		},
	},
	// Group discovery has no mirror: both commands refuse --data-source local.
	// The default reads whichever API the base URL names (desktop or Web), so
	// neither precondition holds unconditionally; the live route records that
	// the mirror cannot serve them.
	"groups list":    liveOnlySourceCapability,
	"groups inspect": liveOnlySourceCapability,
	// Reads that need the live Zotero desktop / local API.
	// `items file` resolves /items/{key}/file/view/url, a local-API-only
	// endpoint the Web API does not serve.
	"items file": {Requires: []string{preconditionLiveLocalAPI}},
	// `collections export` renders bibtex/ris/csljson through Zotero's export
	// translators, so its default invocation is live-only — but --format json
	// enumerates the same subtree from the mirror. The top-level requires
	// describes the default (rendered) route; the json route carries the
	// offline truth. Enforcement is in the command, not at preflight, because
	// preflight cannot see --format: see the zotio:preflight annotation in
	// collections_export.go.
	"collections export": {
		Requires: []string{preconditionLiveLocalAPI},
		Routes: []capabilityRoute{
			{Via: "default", Requires: []string{preconditionLiveLocalAPI}},
			{Via: "json", Requires: []string{preconditionSyncedStore}},
		},
	},
	// `items fulltext` is local-first: it serves synced PDF text from the
	// mirror and only reaches the live API when the mirror lacks it, or when
	// --refresh forces it. Neither precondition is unconditional, so the
	// top-level requires stays empty: declaring either one would make
	// preflight refuse an invocation the other route can serve. The routes
	// carry the per-plane truth, and data_sources still reports local+live.
	"items fulltext": {
		Routes: []capabilityRoute{
			{Via: "default"},
			{Via: "local", Requires: []string{preconditionSyncedStore}},
			{Via: "refresh", Requires: []string{preconditionLiveLocalAPI}},
		},
	},
	// `items note-template` pins metadata and annotations to one selected
	// source. Auto can use either plane, so only the explicit routes carry
	// preconditions.
	"items note-template": {
		Routes: []capabilityRoute{
			{Via: "default"},
			{Via: "local", Requires: []string{preconditionSyncedStore}},
			{Via: "live", Requires: []string{preconditionLiveLocalAPI}},
		},
	},
	// Every bibliography render is a server-side CSL render through the Web API
	// (webAPIReadClient), so the key is unconditional. Manuscript selection
	// additionally reads synced citation keys; scope selection does not.
	"items bibliography": {
		Requires: []string{preconditionWebAPIKey},
		Routes: []capabilityRoute{
			{Via: "default", Requires: []string{preconditionWebAPIKey}},
			{Via: "manuscript", Requires: []string{preconditionSyncedStore, preconditionWebAPIKey}},
		},
	},
	// `items cite` renders the default and bibtex/ris/csljson formats through
	// the local API; an explicit custom --style is a server-side CSL render
	// through the Web API and needs the key. Only the style route claims it,
	// so the keyless routes stay keyless.
	"items cite": {
		Routes: []capabilityRoute{
			{Via: "default"},
			{Via: "style", Requires: []string{preconditionWebAPIKey}},
		},
	},
	// Reads backed by the synced local store.
	"library health": {Requires: []string{preconditionSyncedStore}},
	"library stats":  {Requires: []string{preconditionSyncedStore}},
	// `items audit` reads the store on every route, and --verify-files
	// additionally resolves each attachment's path through the local API
	// (runVerifyAttachmentFiles -> attachmentFileStatus), so that route needs
	// Zotero running as well.
	"items audit": {
		Requires: []string{preconditionSyncedStore},
		Routes: []capabilityRoute{
			{Via: "default", Requires: []string{preconditionSyncedStore}},
			{Via: "verify-files", Requires: []string{preconditionSyncedStore, preconditionLiveLocalAPI}},
		},
	},
	"items missing-pdf":      {Requires: []string{preconditionSyncedStore}},
	"items duplicates":       {Requires: []string{preconditionSyncedStore}},
	"library prisma":         {Requires: []string{preconditionSyncedStore}},
	"items related":          {Requires: []string{preconditionSyncedStore}},
	"items similar":          {Requires: []string{preconditionSyncedStore}},
	"items summarize":        {Requires: []string{preconditionSyncedStore}},
	"creators audit":         {Operation: "read", Requires: []string{preconditionSyncedStore}},
	"creators audit fix":     {Operation: "write", WriteTarget: "web_api", Destructive: true, Requires: []string{preconditionSyncedStore, preconditionWebAPIKey}},
	"tags audit":             {Requires: []string{preconditionSyncedStore}},
	"tags inventory":         {Requires: []string{preconditionSyncedStore}},
	"export snapshot":        {WriteTarget: "local_file", Routes: []capabilityRoute{{Via: "default"}, {Via: "local", Requires: []string{preconditionSyncedStore}}, {Via: "live"}}},
	"export snapshot verify": {Routes: []capabilityRoute{{Via: "default"}, {Via: "local", Requires: []string{preconditionSyncedStore}}, {Via: "live"}}},
	// Mirror readers that used to print prose or an empty result on an
	// unsynced library. Declaring the precondition sends them through the
	// central preflight, which exits 9 with the precondition_unmet envelope.
	"items retract-check": {Requires: []string{preconditionSyncedStore}},
	"items stale":         {Requires: []string{preconditionSyncedStore}},
	"collections stats":   {Requires: []string{preconditionSyncedStore}},
	"collections bundle":  {Requires: []string{preconditionSyncedStore}},
	"items venues":        {Requires: []string{preconditionSyncedStore}},
	"items authors":       {Requires: []string{preconditionSyncedStore}},
	"items unfiled":       {Requires: []string{preconditionSyncedStore}},
	"library wrapped":     {Requires: []string{preconditionSyncedStore}},
	"items find":          {Requires: []string{preconditionSyncedStore}},
	// Citation keys live in Better BibTeX's `extra` field.
	"items citekey-conflicts": {Requires: []string{preconditionSyncedStore, preconditionBetterBibTeX}},
	// bibcheck always reads the synced store. Better BibTeX applies only to
	// the manuscripts that cite by citation key (.tex, .md, .markdown, .qmd);
	// Word and LibreOffice (.docx, .odt) manuscripts name items by Zotero item
	// key, so a library with no citation keys still resolves them. The top-level
	// requires and the default route are therefore the key-free baseline, and
	// the citekey route carries the extra better_bibtex claim. Preflight cannot
	// see the file extensions, so the command enforces that route itself.
	"items bibcheck": {
		Requires: []string{preconditionSyncedStore},
		Routes: []capabilityRoute{
			{Via: "default", Requires: []string{preconditionSyncedStore}},
			{Via: "citekey", Requires: []string{preconditionSyncedStore, preconditionBetterBibTeX}},
		},
	},
	// Schema templates are built from global endpoints served by the local API.
	"schema new-item-template": {Requires: []string{preconditionLiveLocalAPI}},
	// Mutations: auto-routed to the Web API, so they need a key.
	"items create":            connectorCreateCapability,
	"items update":            {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	"items move":              {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	"items add-to-collection": {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	"items restore":           {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	// Destructive is a path-level upper bound: `items delete` is reversible
	// trash by default and irreversible only with --permanent, but the registry
	// has no per-flag model, so the command path stays destructive. The runtime
	// gate in the command is the precise one.
	"items delete":             {Operation: "write", WriteTarget: "web_api", Destructive: true, Requires: []string{preconditionWebAPIKey}},
	"items trash empty":        {Operation: "write", WriteTarget: "web_api", Destructive: true, Requires: []string{preconditionWebAPIKey}},
	"items enrich":             {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionSyncedStore, preconditionWebAPIKey}},
	"items tags add":           {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	"items tags remove":        {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	"items duplicates resolve": {Operation: "write", WriteTarget: "web_api", Destructive: true, Requires: []string{preconditionSyncedStore, preconditionWebAPIKey}},
	"collections create":       {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	"collections update":       {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	"collections move":         {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	"collections delete":       {Operation: "write", WriteTarget: "web_api", Destructive: true, Requires: []string{preconditionWebAPIKey}},
	"tags rename":              {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	"tags delete":              {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	"tags prune":               {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionSyncedStore, preconditionWebAPIKey}},
	"tags audit fix":           {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionSyncedStore, preconditionWebAPIKey}},
	"reading-list add":         {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	"reading-list start":       {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	"reading-list done":        {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	// searches materialize writes through the Web API, but it first has to READ
	// the saved search's membership from /searches/{key}/items, which only
	// Zotero can evaluate. Without that read there is no plan to preview, so
	// the live precondition is declared and enforced even for --dry-run.
	"searches materialize": {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionLiveLocalAPI, preconditionWebAPIKey}},
	"import doi":           connectorCreateCapability,
	"import url":           connectorCreateCapability,
	"import file":          connectorCreateCapability,
	"import pmid":          connectorCreateCapability,
	"import arxiv":         connectorCreateCapability,
	"import isbn":          connectorCreateCapability,
	"import discover":      {Operation: "read", Requires: []string{preconditionSyncedStore}},
	"import monitor":       {Operation: "read", Requires: []string{preconditionSyncedStore}},
	"import pdf":           {Operation: "write", WriteTarget: "desktop_connector", Requires: []string{preconditionDesktopConnector}},
	"import reconcile":     {Operation: "read", Requires: []string{preconditionLiveLocalAPI}},
	"import targets":       {Operation: "read", Requires: []string{preconditionDesktopConnector}},
	"import translators":   {Operation: "read", Requires: []string{preconditionDesktopConnector}},
	// `import scan` classifies every PDF against the mirror; without one each
	// DOI would read as new, so the triage it promises cannot be produced.
	"import scan": {Requires: []string{preconditionSyncedStore}},
	// `import resolve <dir>` runs the same classification, and a manifest
	// built against an absent mirror marks every DOI create, so import apply
	// would duplicate the library. Refreshing an existing manifest only
	// re-queries metadata providers and needs no mirror. Preflight cannot
	// tell the two apart, so the command enforces the directory route itself
	// (see the zotio:preflight annotation in import_resolve.go).
	"import resolve": {
		Requires: []string{preconditionSyncedStore},
		Routes: []capabilityRoute{
			{Via: "default", Requires: []string{preconditionSyncedStore}},
			{Via: "manifest"},
		},
	},
	// items new fetches /items/new from the Web API before either create route.
	"items new":                connectorTemplateCreateCapability,
	"items preprint-check fix": {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	// The connector route of import apply covers runs whose every write goes
	// through the desktop: creates with --attach-mode stored or --fetch-pdf,
	// and recognize entries. Any other create or attach is a Web API write.
	"import apply": connectorCreateCapability,
	// Snapshot reconciliation can overwrite existing records without a safe inverse.
	"import snapshot": {Operation: "write", WriteTarget: "web_api", Destructive: true, Requires: []string{preconditionWebAPIKey}},
	// attachments add uploads stored files via the Zotero Web API file-upload
	// protocol. That always targets Zotero's cloud storage, so the upload is
	// refused when Zotero keeps its files elsewhere. `--via connector` bypasses
	// the uploader entirely (temporary connector parent, then re-parent), and
	// checkZoteroFileStoragePrecondition lets that route through.
	//
	// Routes carries the per-route truth: the default (web uploader) route needs
	// the key and Zotero cloud storage; the connector route needs a running
	// desktop and NOT Zotero cloud storage. The top-level Requires/WriteTarget
	// describe the default route, preserving their pre-Routes meaning.
	// The connector route also works without the key once `auth local` has granted
	// local edits (ADR 0015); Requires cannot say "one of", so it names the key.
	//
	// Do NOT make WriteTarget conditional — two reviewers and the consumer all
	// rejected it, because a scalar that sometimes means "default" and sometimes
	// "one of several" cannot be read safely without knowing which release
	// wrote it. Reasoning in dev/field-report-2026-08-23-papio-capability-routes.md.
	"attachments add": {
		Operation:   "write",
		WriteTarget: "web_api",
		Requires:    []string{preconditionWebAPIKey, preconditionZoteroFileStorage},
		Routes: []capabilityRoute{
			{Via: "default", Requires: []string{preconditionWebAPIKey, preconditionZoteroFileStorage}},
			{Via: "connector", Requires: []string{preconditionWebAPIKey, preconditionDesktopConnector}},
		},
	},
	"attachments restore":             {Operation: "write", WriteTarget: localFileWriteTarget, Requires: []string{preconditionLiveLocalAPI}},
	"attachments strip-write-markers": {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	// vault push writes to Zotero; pull and sync write the local vault.
	"vault push": {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	"vault pull": {Operation: "write", WriteTarget: "local_vault", Requires: []string{preconditionWebAPIKey}},
	// vault resolve is direction-dependent: --keep-vault and --keep-remote
	// discard a side (destructive); --recreate is not; --keep-remote writes only
	// the local vault. The registry has no per-flag model, so the entry is the
	// conservative upper bound (web_api, destructive); the command's own gates
	// are the precise ones.
	"vault resolve": {Operation: "write", WriteTarget: "web_api", Destructive: true, Requires: []string{preconditionWebAPIKey}},
	"vault sync":    {Operation: "write", WriteTarget: "local_vault", Requires: []string{preconditionSyncedStore}},
	// Local-state writers mutate the installation (credentials, named flag
	// profiles, the local feedback log, first-run setup), not the Zotero
	// library. They report operation write with the local_state target so
	// agents can tell them apart from library writes without mistaking them
	// for side-effect-free reads. None declares preconditions: every step
	// that needs one (an API key, an existing store) is conditional or
	// best-effort, and the command itself reports what it skipped.
	"auth set-token": {Operation: "write", WriteTarget: localStateWriteTarget},
	"auth local":     {Operation: "write", WriteTarget: localStateWriteTarget},
	"auth logout":    {Operation: "write", WriteTarget: localStateWriteTarget},
	"profile save":   {Operation: "write", WriteTarget: localStateWriteTarget},
	"profile delete": {Operation: "write", WriteTarget: localStateWriteTarget},
	"init":           {Operation: "write", WriteTarget: localStateWriteTarget},
	"feedback":       {Operation: "write", WriteTarget: localStateWriteTarget},
	// Library writes the annotation default cannot see: `creators rename`
	// PATCHes items exactly like `creators audit fix` (same web_api contract
	// and the same synced_store read for candidate resolution), and the
	// generic `import` POSTs one record per input line through the same
	// preview-first apply gate.
	"creators rename": {Operation: "write", WriteTarget: "web_api", Destructive: true, Requires: []string{preconditionSyncedStore, preconditionWebAPIKey}},
	"import":          {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	// `workflow archive` is a sync under another name: it fetches every
	// syncable resource into the local mirror and mutates nothing remotely.
	"workflow archive": {Operation: "sync"},
	// `workflow run` executes an arbitrary spec whose steps decide the real
	// plane: any non-workflow command, from library writes to local_state
	// writers (`profile delete`, `auth logout`). The schema's write_target
	// is a scalar naming one plane (and the Routes experiment was rejected
	// for exactly this conditional meaning), so naming web_api would
	// mislead and inventing a union value would break the contract
	// consumers parse. The target stays empty — a write with no single
	// plane — with the step-dependence stated here. The run is destructive:
	// an applied workflow can replay `items delete --permanent
	// --allow-destructive` (the runner injects --yes into steps).
	"workflow run": {Operation: "write", Destructive: true},
	// `items open` prints a zotero:// deep link and, only with --launch,
	// hands it to the OS desktop handler. That is a local UI action against
	// no data plane, so neither read (not side-effect-free) nor write (no
	// write target) is honest. The explicit other records that decision so
	// the command counts as classified rather than unexamined.
	"items open": {Operation: "other"},
	// Local reads with no preconditions. `export` renders through the API by
	// default but serves --data-source local from the mirror, so it claims
	// neither plane unconditionally (same shape as `items fulltext`).
	"auth status":   {Operation: "read"},
	"profile list":  {Operation: "read"},
	"profile show":  {Operation: "read"},
	"profile use":   {Operation: "read"},
	"feedback list": {Operation: "read"},
	"export":        {Operation: "read"},
	// Sync writes the local store (not a Zotero mutation).
	"sync":  {Operation: "sync"},
	"watch": {Operation: "sync"},
	// Undo replays inverse membership changes via the Web API.
	"journal undo": {Operation: "write", WriteTarget: "web_api", Requires: []string{preconditionWebAPIKey}},
	// Introspection.
	"doctor":  {Operation: "introspect"},
	"which":   {Operation: "introspect"},
	"version": {Operation: "introspect"},
}

// dataSourcesForEntry derives the supported data sources from preconditions,
// so the field never drifts from the precondition truth. For routed commands it
// unions across routes, so `attachments add` reports both "web" (default) and
// "live" (connector) even though the top-level Requires alone maps to web only.
func dataSourcesForEntry(entry capabilityEntry) []string {
	seen := map[string]bool{}
	var out []string
	add := func(requires []string) {
		for _, ds := range dataSourcesForRequires(requires) {
			if !seen[ds] {
				seen[ds] = true
				out = append(out, ds)
			}
		}
	}
	add(entry.Requires)
	for _, r := range entry.Routes {
		add(r.Requires)
	}
	return out
}

// dataSourcesForRequires derives the supported data sources from preconditions,
// so the field never drifts from the precondition truth.
func dataSourcesForRequires(requires []string) []string {
	has := func(p string) bool {
		for _, r := range requires {
			if r == p {
				return true
			}
		}
		return false
	}
	switch {
	case has(preconditionDesktopConnector):
		// A connector route can also require a Web key for a prerequisite read
		// such as /items/new. The route's data plane is still the live desktop.
		return []string{"live"}
	case has(preconditionWebAPIKey):
		return []string{"web"}
	case has(preconditionLiveLocalAPI):
		return []string{"live"}
	case has(preconditionSyncedStore):
		return []string{"local", "live"}
	default:
		return nil
	}
}

// registrySkip lists helper commands excluded from the registry: shell
// completion, the help topic, and the two introspection emitters (which
// would otherwise describe themselves).
// Keys are full command paths, so a command that only shares a leaf name
// (`items capabilities`) is still classified.
var registrySkip = map[string]bool{"help": true, "completion": true, "capabilities": true, "agent-context": true}

// baseCapabilityOperation derives the default operation from the
// mcp:read-only annotation. An explicit "false" marks a mutating command,
// so it defaults to write: no explicitly mutating command may report as
// "other" even when nobody has written an override for it yet. Overrides
// replace this default with the precise operation, target, and
// preconditions.
func baseCapabilityOperation(readOnlyAnnotation string) string {
	switch readOnlyAnnotation {
	case "true":
		return "read"
	case "false":
		return "write"
	default:
		return "other"
	}
}

// walkRunnableCommands visits every runnable command in the tree in Cobra
// order, skipping helpers and hidden commands exactly as the registry
// builder does, so tests can assert over the same command set the
// registry emits.
func walkRunnableCommands(rootCmd *cobra.Command, visit func(path string, cmd *cobra.Command)) {
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			path := strings.TrimPrefix(sub.CommandPath(), rootCmd.Name()+" ")
			if sub.Hidden || registrySkip[path] {
				continue
			}
			if sub.Runnable() {
				visit(path, sub)
			}
			walk(sub)
		}
	}
	walk(rootCmd)
}

// CommandCapability returns the registry-canonical classification for one
// command path: the annotation-derived base operation merged with the
// override table, exactly as buildCapabilityRegistry computes it. The MCP
// command-orchestration facade consumes this instead of re-deriving the
// default so the two surfaces cannot drift apart.
func CommandCapability(path string, readOnlyAnnotation string) (operation string, requires []string, destructive bool) {
	operation = baseCapabilityOperation(readOnlyAnnotation)
	if ov, ok := capabilityOverrides[path]; ok {
		if ov.Operation != "" {
			operation = ov.Operation
		}
		requires = ov.Requires
		destructive = ov.Destructive
	}
	return operation, requires, destructive
}

// buildCapabilityRegistry walks the command tree and emits one entry per
// runnable command, deriving operation from the mcp:read-only annotation and
// merging the safety-critical overrides. Sorted by path for stable output.
func buildCapabilityRegistry(rootCmd *cobra.Command) []capabilityEntry {
	entries := make([]capabilityEntry, 0, 64)
	walkRunnableCommands(rootCmd, func(path string, sub *cobra.Command) {
		entry := capabilityEntry{Path: path, Operation: baseCapabilityOperation(sub.Annotations["mcp:read-only"])}
		if ov, ok := capabilityOverrides[path]; ok {
			if ov.Operation != "" {
				entry.Operation = ov.Operation
			}
			entry.WriteTarget = ov.WriteTarget
			entry.Destructive = ov.Destructive
			entry.Requires = ov.Requires
			entry.Routes = ov.Routes
		}
		if entry.WriteTarget == "" && commandWritesFiles(sub) {
			entry.WriteTarget = localFileWriteTarget
		}
		entry.DataSources = dataSourcesForEntry(entry)
		entries = append(entries, entry)
	})
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries
}

// writesFilesAnnotationKey marks a command that may create, replace, or delete
// local files (an output path the user names, a baseline, the demo sandbox).
// The registry reports such a command with write_target "local_file" while its
// operation stays whatever the library-effect classification says.
const writesFilesAnnotationKey = "mcp:writes-files"

func commandWritesFiles(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(cmd.Annotations[writesFilesAnnotationKey])) {
	case "true", "1", "yes":
		return true
	}
	return false
}

// registryRejectsDryRun lists the commands that cannot preview at all and
// reject --dry-run with a usage error. `workflow archive` runs sync.
var registryRejectsDryRun = map[string]bool{"init": true, "sync": true, "tail": true, "watch": true, "workflow archive": true}

// localMirrorOnly lists the commands that read only the synced local mirror:
// no Zotero API, no network. MCP hints report them openWorldHint=false. The
// list is an allowlist so a command that can reach the network (for example
// `library health --check-retractions`) is never advertised as closed-world.
var localMirrorOnly = map[string]bool{
	"items missing-pdf":       true,
	"items duplicates":        true,
	"items related":           true,
	"items similar":           true,
	"items summarize":         true,
	"items stale":             true,
	"items venues":            true,
	"items authors":           true,
	"items unfiled":           true,
	"items citekey-conflicts": true,
	"collections stats":       true,
	"library prisma":          true,
	"library stats":           true,
	"library wrapped":         true,
	"tags audit":              true,
	"tags inventory":          true,
	"export snapshot verify":  true,
}

// CommandLocalOnly reports whether the registry classifies the command as
// reading only the local mirror. The MCP mirror maps it to openWorldHint=false.
func CommandLocalOnly(path string) bool {
	return localMirrorOnly[path]
}

// registryAnnotations derives the zotio:* safety annotations for one command
// from its registry entry, so `agent-context` publishes exactly what the
// registry says and no per-command annotation can contradict it:
//
//   - supports-dry-run: true for every operation write and every command that
//     writes local files; false for the commands that reject --dry-run.
//   - destructive / requires-allow-destructive: the command needs
//     --allow-destructive because it removes or overwrites data that zotio
//     cannot restore. This is a consent boundary, not the undo boundary: some
//     non-destructive edits (`items update`, `collections update`,
//     `collections move`) cannot be undone by `journal undo` either. The claim
//     must match the gate that runs. `creators rename`, `creators audit fix` and
//     `vault resolve` are pending --allow-destructive enforcement in this
//     branch (Phase 2); the claim stays and the enforcement follows.
//   - default-max-changes / default-max-changes-agent: the --max-changes cap
//     for a plain run and for a run under --agent (mutation.EffectiveMaxChanges).
func registryAnnotations(entry capabilityEntry, writesFiles bool) map[string]string {
	rejects := registryRejectsDryRun[entry.Path]
	switch {
	case entry.Operation == "write":
		return map[string]string{
			"zotio:supports-dry-run":           strconv.FormatBool(!rejects),
			"zotio:destructive":                strconv.FormatBool(entry.Destructive),
			"zotio:requires-allow-destructive": strconv.FormatBool(entry.Destructive),
			"zotio:default-max-changes":        strconv.Itoa(mutation.EffectiveMaxChanges(mutation.Options{MaxChanges: -1})),
			"zotio:default-max-changes-agent":  strconv.Itoa(mutation.EffectiveMaxChanges(mutation.Options{MaxChanges: -1, Agent: true})),
		}
	case rejects:
		return map[string]string{"zotio:supports-dry-run": "false"}
	case writesFiles:
		return map[string]string{"zotio:supports-dry-run": "true"}
	}
	return nil
}

// annotateCapabilityRouteFlags makes route selectors available to the MCP
// facade only on commands whose capability metadata declares multiple WRITE
// routes. The MCP walker still validates each named inherited flag against its
// compiled unsafe list.
//
// The write-target test matters: `via` and `connector-target` select a write
// plane. A read command whose routes describe data planes instead (e.g.
// `collections export`'s rendered vs. mirror route) has no such flags, and
// advertising them would put selectors on the MCP surface that the command
// cannot honor.
func annotateCapabilityRouteFlags(rootCmd *cobra.Command) {
	if rootCmd == nil {
		return
	}
	var walk func(*cobra.Command)
	walk = func(parent *cobra.Command) {
		for _, cmd := range parent.Commands() {
			path := strings.TrimPrefix(cmd.CommandPath(), rootCmd.Name()+" ")
			if entry, ok := capabilityOverrides[path]; ok && len(entry.Routes) > 1 && entry.WriteTarget != "" {
				if cmd.Annotations == nil {
					cmd.Annotations = make(map[string]string)
				}
				cmd.Annotations["mcp:inherited-flags"] = "via"
				for _, route := range entry.Routes {
					if route.Via == "connector" {
						cmd.Annotations["mcp:inherited-flags"] = "via,connector-target"
					}
				}
			}
			walk(cmd)
		}
	}
	walk(rootCmd)
}

// newCapabilitiesCmd emits the capability registry as JSON so agents and MCP
// hosts have one source of truth for command safety and preconditions.
func newCapabilitiesCmd(rootCmd *cobra.Command, flags ...*rootFlags) *cobra.Command {
	var pretty bool
	driftFlags := &rootFlags{}
	if len(flags) > 0 && flags[0] != nil {
		driftFlags = flags[0]
	}
	cmd := &cobra.Command{
		Use:         "capabilities",
		Short:       "Emit the machine-readable capability + preconditions registry",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Long: `Outputs a typed registry describing each command's operation kind
(read/write/destructive), write target, supported data sources, and
preconditions (live_local_api, web_api_key, synced_store, better_bibtex,
desktop_connector, zotero_file_storage, local_write_key) so agents can select safe commands
and pre-flight requirements without parsing --help or guessing from names.
Commands with more than one write route carry a routes list where each route
names its own preconditions; the top-level requires and write_target describe
the default route (the first entry in routes).

A destructive command removes or overwrites data that zotio cannot restore, so
it needs --allow-destructive. Not destructive does not mean undoable: "journal
undo" also refuses some other edits, such as field overwrites. A command
that writes local files you name (an export, a report, a baseline) keeps
operation read and reports write_target local_file.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if commandQuiet(cmd) {
				return nil
			}
			data, err := json.Marshal(buildCapabilityRegistry(rootCmd))
			if err != nil {
				return err
			}
			wrapped, err := wrapWithProvenance(json.RawMessage(data), DataProvenance{
				Source:       "local",
				Reason:       "generated_registry",
				ResourceType: "capabilities",
			})
			if err != nil {
				return err
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			if pretty {
				enc.SetIndent("", "  ")
			}
			return enc.Encode(wrapped)
		},
	}
	cmd.Flags().BoolVar(&pretty, "pretty", false, "indent JSON output for human reading")
	cmd.AddCommand(newCapabilitiesDriftCmd(driftFlags))
	return cmd
}
