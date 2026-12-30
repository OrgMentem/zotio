// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Apply reviewed import manifests via the mutation engine.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/cliutil"
	"zotio/internal/config"
	"zotio/internal/connector"
	"zotio/internal/mutation"
	"zotio/internal/store"
)

// Keep preview tests independent from concrete HTTP clients.
type importApplyPoster interface {
	Post(path string, body any) (json.RawMessage, int, error)
	PostWithHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, error)
}

// Add reviewable manifest application with opt-in file attachment.
func newImportApplyCmd(flags *rootFlags) *cobra.Command {
	var attachMode string
	var fetchPDF bool
	var flagCollection string
	var reimport bool

	cmd := &cobra.Command{
		Use:   "apply <manifest>",
		Short: "Apply a reviewed import manifest",
		Args:  cobra.ExactArgs(1),
		Long: `Apply a reviewed import manifest, optionally attaching each entry's file.

--attach-mode stored routes two different ways. For an entry that CREATES its
item, --via connector hands the item and its file to Zotero desktop in one
session, so Zotero files the bytes wherever it is configured to — including a
personal WebDAV server. Every other stored case (attaching to an item that
already exists, or a create that resolves to the Web route) uploads through the
Zotero Web API, which always lands in Zotero's own cloud storage; that upload is
refused when the desktop keeps files elsewhere, unless --allow-zotero-cloud.

Without a stored file (--attach-mode none or linked-file, and no --fetch-pdf)
items are created through the Web API, so --via connector is refused there.

An entry with no DOI or source URL records the file's own file:// URI as the
attachment's provenance, so the local path becomes item metadata and syncs.

By default this previews the planned changes; apply with --yes.

--via connector hands work to the running Zotero desktop, which surfaces its
own progress UI; zotio cannot dismiss it and the connector protocol exposes no
endpoint that closes or completes a save session. Observed 2026-08-22: roughly
78 consecutive one-per-item invocations left Zotero unresponsive with progress
windows accumulating; no proven mechanism has been established. One invocation
therefore saves every connector-bound stored create in one session, as import
file --via connector and items create do; in a run with no destination, an
entry whose item names its own collection still gets its own session. Because
the batch commits together, a failed entry does not stop the entries after it,
a canceled run still reports every entry the session already saved, and
--max-failures or an explicit --continue-on-error=false is refused. Prefer one
invocation with many records. --rate-limit governs only Web API requests and
does not pace connector calls; pace your own invocations.

Zotio records each stored connector create before it sends the item. If a run
stops before it confirms the write, Zotio blocks a repeat. After a successful
run, preview and apply check the recorded item and attachment in Zotero when
the same item data and PDF appear again. If both still match, Zotio reports
their keys and stops. Check the library before you use --reimport to create
another copy.

--to KEY files every created item into that collection. It overrides
the manifest's "collection" default for this run; an entry's own "collection"
still wins over both. The destination applies to created items, including the
item Zotero's recognizer makes from a "recognize" entry, which its own save
session files once recognition finishes. Attach entries add a file to an item
that already exists and do not re-file it. The key must exist in the synced
local store, or the run is refused before any write. A connector save session
has one target, so on the connector route an entry whose own collection differs
from the run's destination, or whose item already lists another collection, is
refused before any item is created; apply it in a separate run. Without --to, a
manifest default, or --connector-target, a stored connector create lands in the
library root, not in the collection selected in Zotero desktop; the preview
names each create's destination.`,
		Annotations: map[string]string{
			"zotio:method": "POST",
			"zotio:path":   "/items",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			switch attachMode {
			case "none", "linked-file", "stored":
			default:
				return usageErr(fmt.Errorf("--attach-mode must be one of none, linked-file, stored"))
			}

			if attachMode != "none" && fetchPDF {
				return usageErr(fmt.Errorf("--fetch-pdf cannot be combined with --attach-mode %s; the manifest already supplies the PDF", attachMode))
			}
			if err := validateImportDestination(flagCollection); err != nil {
				return err
			}

			m, err := readImportManifest(args[0], cmd.InOrStdin())
			if err != nil {
				return err
			}
			if flags.via == "connector" && attachMode != "stored" && !fetchPDF && importApplyWritesThroughWeb(m, attachMode) {
				return usageErr(fmt.Errorf("--via connector: import apply creates items without a stored file, and attaches linked files, through the Web API only; use --attach-mode stored or --fetch-pdf for the desktop connector, or --via web"))
			}
			if attachMode == "linked-file" && importApplyWritesThroughWeb(m, attachMode) {
				if err := refuseGroupLinkedFile(flags); err != nil {
					return err
				}
			}
			defaultCollection := strings.TrimSpace(flagCollection)
			if defaultCollection == "" {
				defaultCollection = strings.TrimSpace(m.Collection)
			}
			if fetchPDF || (attachMode == "stored" && flags.via == "connector") {
				if err := refuseImportApplySplitSession(flags, m, defaultCollection); err != nil {
					return err
				}
			}
			// Checked before the preview branch so a preview cannot succeed for
			// a flag set the apply refuses.
			if attachMode == "stored" && flags.via == "connector" && manifestHasResolvedCreate(m) {
				if err := refuseImportApplySharedSessionMaxFailures(flags); err != nil {
					return err
				}
				if err := refuseImportApplySharedSessionFailFast(cmd, flags); err != nil {
					return err
				}
			}
			if attachMode == "stored" {
				if err := validateStoredCreateTitles(m); err != nil {
					return err
				}
				if flags.via == "connector" {
					if err := validateStoredConnectorSources(m); err != nil {
						return err
					}
				}
			}
			// The create route is probed at most once and pinned in the
			// command context for the save session and every entry, so no
			// later probe can pick another plane after the check.
			var pinnedCreateRoute *createRoute
			probeStoredCreateRoute := func() (createRoute, error) {
				if pinnedCreateRoute != nil {
					return *pinnedCreateRoute, nil
				}
				route, err := flags.resolveCreateRoute(cmd.Context(), false)
				if err != nil {
					return createRoute{}, err
				}
				// Under --via auto, a run without a destination sends items that
				// list several collections to the Web API, which keeps them all.
				if route.via == "connector" && flags.via != "connector" && slices.ContainsFunc(m.Entries, func(entry importManifestEntry) bool {
					return importApplyCreates(entry) && importApplyEntryCollection(entry, defaultCollection) == "" && connectorDropsCollections(flags, entry.Item)
				}) {
					route = createRoute{via: "web", cause: webRouteCauseConnectorUnavailable,
						detail: "an item lists several collections and a save session files into one target"}
				}
				pinnedCreateRoute = &route
				cmd.SetContext(context.WithValue(cmd.Context(), importApplyCreateRouteKey{}, route))
				return route, nil
			}
			// Matched keys, duplicate decisions and collection keys name
			// objects of the library the manifest was resolved against.
			// Explicit selectors are checked here, before any of them is
			// resolved; the write client's own library is checked once it
			// exists, below.
			libraryCheck := importApplyLibraryCheck{
				defaultReplaced: strings.TrimSpace(flagCollection) != "",
				attachMode:      attachMode,
				fetchPDF:        fetchPDF,
				apply:           resolveMutationMode(flags).Apply,
			}
			libraryWarnings, err := validateImportManifestLibrary(cmd.Context(), flags, m, libraryCheck)
			if err != nil {
				return err
			}
			// The collection check reads the library, so it runs only after every
			// local flag/manifest refusal above (ADR-0008: incompatible connector
			// flags are refused before any request).
			if err := verifyImportApplyCollections(cmd.Context(), flags, m, defaultCollection); err != nil {
				return err
			}
			if strings.TrimSpace(flags.connectorTarget) != "" && manifestHasResolvedCreate(m) {
				if attachMode != "stored" && !fetchPDF {
					return usageErr(fmt.Errorf("--connector-target needs the desktop connector, but import apply creates through the Web API without --attach-mode stored or --fetch-pdf; drop --connector-target, or use --to KEY"))
				}
				route, err := probeStoredCreateRoute()
				if err != nil {
					return err
				}
				if err := refuseConnectorTargetOnWebRoute(flags, route.via); err != nil {
					return err
				}
			}
			// Stored CREATES, PDF recognition, and resolver fetches require the desktop
			// Connector API; stored attach to an EXISTING item uses the Web API
			// file-upload protocol instead (shared with `attachments add`).
			if fetchPDF {
				via, err := flags.resolveCreateVia(cmd.Context(), false)
				if err != nil || via != "connector" {
					return preconditionErr(fmt.Errorf("--fetch-pdf requires the desktop connector (local base URL + Zotero running)"))
				}
			}
			if manifestHasRecognize(m) {
				via, err := flags.resolveCreateVia(cmd.Context(), false)
				if err != nil || via != "connector" {
					return preconditionErr(fmt.Errorf("action recognize requires the desktop connector (local base URL + Zotero running)"))
				}
			}
			// A stored attachment that lands on an already-existing item can
			// only go through the Web API file-upload protocol, which always
			// writes into Zotero's cloud storage. That is knowable without
			// resolving the create route, so refuse it in preview too rather
			// than presenting a plan that apply will reject.
			if attachMode == "stored" && (manifestHasAttachEntries(m) || (manifestHasResolvedCreate(m) && flags.via == "web")) {
				// Attach entries are the harder constraint: no route reaches a
				// non-cloud store for them, whatever --via says.
				//
				// Preview does not resolve --via auto, so the only create that
				// reaches here is one the operator explicitly sent to the Web
				// uploader. That cause is known from the flag, not probed.
				route := storedUploadCreateFellBack(createRoute{via: "web", cause: webRouteCauseExplicitWeb})
				if manifestHasAttachEntries(m) {
					route = storedUploadImportApplyAttach
				}
				if err := refuseStoredWebUpload(cmd, flags, "import apply", route); err != nil {
					return err
				}
			}

			var writeClient *client.Client
			var storedClient *client.Client
			storedCreateVia := ""
			if resolveMutationMode(flags).Apply {
				var storedCreateRoute createRoute
				if attachMode == "stored" && manifestHasResolvedCreate(m) {
					storedCreateRoute, err = probeStoredCreateRoute()
					if err != nil {
						return err
					}
					storedCreateVia = storedCreateRoute.via
					if storedCreateVia == "connector" {
						if flags.via != "connector" {
							if err := validateStoredConnectorSources(m); err != nil {
								return err
							}
						}
						if err := refuseImportApplySplitSession(flags, m, defaultCollection); err != nil {
							return err
						}
						if err := refuseImportApplySharedSessionMaxFailures(flags); err != nil {
							return err
						}
						if err := refuseImportApplySharedSessionFailFast(cmd, flags); err != nil {
							return err
						}
					}
				}
				needsStoredWeb := attachMode == "stored" &&
					(manifestHasAttachEntries(m) || storedCreateVia == "web")
				if needsStoredWeb {
					// Route resolution can still land on the Web uploader for
					// creates under --via auto; catch that before any bytes move.
					// A create that fell back this way has a local route that is
					// merely unavailable, which is worth saying differently —
					// using the cause recorded when the route was chosen, since
					// re-probing now would describe a different moment.
					route := storedUploadCreateFellBack(storedCreateRoute)
					if manifestHasAttachEntries(m) {
						route = storedUploadImportApplyAttach
					}
					if err := refuseStoredWebUpload(cmd, flags, "import apply", route); err != nil {
						return err
					}
				}
				if needsStoredWeb {
					c, err := flags.newWriteClient()
					if err != nil {
						return err
					}
					storedClient = c
					writeClient = c
				} else if attachMode != "stored" && !fetchPDF && importApplyWritesThroughWeb(m, attachMode) {
					c, err := flags.newWriteClient()
					if err != nil {
						return err
					}
					writeClient = c
				}
				// The client that performs the Web writes resolved its library
				// once; that library, not a second resolution, is compared.
				libraryCheck.storedCreateVia = storedCreateVia
				writeWarning, err := checkImportManifestWriteClient(m, libraryCheck, writeClient)
				if err != nil {
					return err
				}
				if writeWarning != "" {
					libraryWarnings = append(libraryWarnings, writeWarning)
				}
			}

			intents := &importApplyIntentScope{}
			cmd.SetContext(context.WithValue(cmd.Context(), importApplyIntentScopeKey{}, intents))
			ops := importApplyOps(cmd, flags, writeClient, storedClient, m, attachMode, fetchPDF, defaultCollection)
			if err := intents.preflight(cmd, flags, reimport); err != nil {
				return err
			}
			// A shared connector session commits every batch-mate in one
			// SaveItems call, so stopping at the first failed entry would report
			// items that already exist as not_attempted and invite a duplicating
			// re-run. Every entry reports its own outcome, as in items create;
			// --max-failures and --continue-on-error=false were refused above
			// for the same reason.
			var runOptions []func(*mutation.Options)
			if storedCreateVia == "connector" {
				runOptions = append(runOptions, func(o *mutation.Options) { o.ContinueOnError = true })
			}
			env, runErr := runMutation(cmd.Context(), flags, "import.apply", ops, runOptions...)
			env.Warnings = append(env.Warnings, libraryWarnings...)
			env.Warnings = append(env.Warnings, importApplyTagWarning(env, m)...)
			if warning := importApplyUnresolvedWarning(flags, m); warning != "" {
				env.Warnings = append(env.Warnings, warning)
			}
			if (attachMode == "stored" || fetchPDF) && env.Result != nil && env.Result.Summary.Applied > 0 {
				refreshItemsFromLocalAPI(cmd.Context(), flags)
			}
			renderErr := renderImportPDFMutationResult(cmd, flags, env, runErr)
			journal, _ := env.Journal.(map[string]any)
			runID, _ := journal["run_id"].(string)
			// A partial run can still prove individual deliveries. Keep every
			// pending guard until the entire run finishes successfully.
			if runID != "" {
				retire := runErr == nil && renderErr == nil && cmd.Context().Err() == nil
				if err := intents.publishReceipts(runID, retire); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: cannot finalize stored connector replay protection: %v\n", err)
				}
			}
			return renderErr
		},
	}
	cmd.Flags().StringVar(&attachMode, "attach-mode", "none", "Attachment handling: none, linked-file, or stored")
	cmd.Flags().BoolVar(&fetchPDF, "fetch-pdf", false, "Attach an open-access PDF via Zotero's desktop resolver (requires --via connector)")
	cmd.Flags().StringVar(&flagCollection, "to", "", "Destination collection key to file created items into (overrides the manifest default; attach entries are not re-filed)")
	cmd.Flags().BoolVar(&reimport, "reimport", false, "Permit stored connector import replay after manually reconciling an earlier run")

	return cmd
}

// The preview's destination for a create that names no collection. A Web
// create and a stored connector session land in the library root; a resolver
// (--fetch-pdf) save files into the collection selected in desktop.
const (
	importApplyLibraryRoot      = "(library root)"
	importApplyDesktopSelection = "(collection selected in Zotero desktop, or My Library if a group is selected)"
)

// importApplyEntryCollection is the destination for one create entry: the
// entry's own key, else the run/manifest default.
func importApplyEntryCollection(entry importManifestEntry, defaultCollection string) string {
	if key := strings.TrimSpace(entry.Collection); key != "" {
		return key
	}
	return defaultCollection
}

// importApplyTagWarning is connectorTagWarning for a run that saved items
// through Zotero desktop.
func importApplyTagWarning(env mutation.Envelope, m importManifest) []string {
	if env.Result == nil {
		return nil
	}
	if !slices.ContainsFunc(env.Result.Items, func(item mutation.ResultItem) bool {
		detail, _ := item.Reason.(map[string]any)
		return item.Status == "applied" && detail["via"] == "connector"
	}) {
		return nil
	}
	var items []map[string]any
	for _, entry := range m.Entries {
		if importApplyCreates(entry) {
			items = append(items, entry.Item)
		}
	}
	return connectorTagWarning(items...)
}

// importApplyCreates reports whether entry is a create that apply will run.
func importApplyCreates(entry importManifestEntry) bool {
	return entry.Action == "create" && entry.Status == "resolved" && entry.Item != nil
}

// importApplyFiles reports whether apply creates an item for entry and files
// it into the entry's destination: a resolved create, or a PDF handed to
// Zotero's recognizer.
func importApplyFiles(entry importManifestEntry) bool {
	return importApplyCreates(entry) || (entry.Action == "recognize" && entry.Path != "")
}

// verifyImportApplyCollections refuses the run before any write when a
// destination key is not a collection in the synced local store.
func verifyImportApplyCollections(ctx context.Context, flags *rootFlags, m importManifest, defaultCollection string) error {
	var keys []string
	seen := map[string]bool{}
	for _, entry := range m.Entries {
		if !importApplyFiles(entry) {
			continue
		}
		if key := importApplyEntryCollection(entry, defaultCollection); key != "" && !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	db, err := openStoreForRead(ctx, "zotio")
	if err != nil {
		return fmt.Errorf("opening local store: %w", err)
	}
	if db == nil {
		return preconditionErr(fmt.Errorf("run '%s' first so destination collection %s can be verified", libraryScopedCommand(flags, "zotio sync"), keys[0]))
	}
	defer db.Close()
	for _, key := range keys {
		if _, err := db.GetContext(ctx, "collections", key); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				if liveErr := confirmImportApplyCollectionLive(flags, key); liveErr != nil {
					return liveErr
				}
				continue
			}
			return fmt.Errorf("looking up destination collection %s: %w", key, err)
		}
	}
	return nil
}

// confirmImportApplyCollectionLive settles a destination missing from the
// mirror, which may only be unsynced: a live 404 on the write plane is not
// found (exit 3); a live check that cannot run is a precondition (exit 9)
// pointing at `zotio sync`. The selection client is pinned to the write plane
// (honouring --group), never cached, and persists nothing in preview.
func confirmImportApplyCollectionLive(flags *rootFlags, key string) error {
	unverified := func(cause error) error {
		return preconditionErr(fmt.Errorf("destination collection %s is not in the local store and could not be checked live (%w); run '%s' and retry", key, cause, libraryScopedCommand(flags, "zotio sync")))
	}
	c, err := flags.newSelectionClient()
	if err != nil {
		return unverified(err)
	}
	data, err := c.Get(replacePathParam("/collections/{collectionKey}", "collectionKey", key), map[string]string{})
	if err != nil {
		classified := classifyAPIError(err, flags)
		if ExitCode(classified) == 3 {
			return notFoundErr(fmt.Errorf("destination collection %s does not exist in Zotero; check the key", key))
		}
		return unverified(err)
	}
	if itemAlreadyTrashed(data) {
		return trashedTargetErr(key)
	}
	if parent := jsonStringField(data, "parentCollection"); parent != "" {
		if err := refuseTrashedTargets(flags, false, parent); err != nil {
			return err
		}
	}
	flags.rememberTarget(key)
	return nil
}

// refuseImportApplySplitSession refuses a connector-bound run in which an
// entry names a destination other than the run's, or in which an entry's item
// already lists a collection other than its destination: the shared save
// session has one target, and a second session is what the shared session
// exists to avoid. Without a destination an item's own collection still picks
// its session target, as before.
func refuseImportApplySplitSession(flags *rootFlags, m importManifest, defaultCollection string) error {
	for i, entry := range m.Entries {
		if !importApplyCreates(entry) {
			continue
		}
		key := importApplyEntryCollection(entry, defaultCollection)
		if key != defaultCollection {
			target := defaultCollection
			if target == "" {
				target = "(none)"
			}
			return usageErr(fmt.Errorf("manifest entry %d %q sets collection %s but the connector save session targets %s; one session has one target, so apply that entry in a separate run",
				i+1, importApplyEntryTitle(entry, entry.Item), key, target))
		}
		if key == "" {
			if connectorDropsCollections(flags, entry.Item) {
				return usageErr(fmt.Errorf("manifest entry %d %q item lists several collections and a connector save session files into one target; leave one collection on the item or pass --connector-target C<n>",
					i+1, importApplyEntryTitle(entry, entry.Item)))
			}
			continue
		}
		for _, own := range importItemCollectionKeys(entry.Item) {
			if own != key {
				return usageErr(fmt.Errorf("manifest entry %d %q item lists collection %s but this run files it into %s; a connector save session files into one target, so remove the item's own collections or apply that entry in a run without a destination",
					i+1, importApplyEntryTitle(entry, entry.Item), own, key))
			}
		}
	}
	return nil
}

// importItemCollectionKeys lists every collection key a manifest item names.
func importItemCollectionKeys(item map[string]any) []string {
	var keys []string
	switch collections := item["collections"].(type) {
	case []string:
		for _, key := range collections {
			if key = strings.TrimSpace(key); key != "" {
				keys = append(keys, key)
			}
		}
	case []any:
		for _, raw := range collections {
			if key, ok := raw.(string); ok && strings.TrimSpace(key) != "" {
				keys = append(keys, strings.TrimSpace(key))
			}
		}
	}
	return keys
}

// refuseImportApplySharedSessionMaxFailures refuses --max-failures when the
// run's stored creates share one connector session. SaveItems commits every
// batch-mate inside the first entry's apply, so a failure limit cannot stop
// entries that are already saved; it would only report them not_attempted
// and drop the evidence a retry needs (ADR-0008).
func refuseImportApplySharedSessionMaxFailures(flags *rootFlags) error {
	if flags.maxFailures > 0 {
		return usageErr(fmt.Errorf("--max-failures cannot be honoured with --attach-mode stored on the connector route: every stored create is saved in one connector session, so a failure cannot stop the entries saved alongside it; drop --max-failures"))
	}
	return nil
}

// refuseImportApplySharedSessionFailFast refuses an explicit
// --continue-on-error=false for the same reason. The shared session cannot
// stop before the entries it already saved, and overriding the flag silently
// would hide that (ADR-0008).
func refuseImportApplySharedSessionFailFast(cmd *cobra.Command, flags *rootFlags) error {
	if cmd.Flags().Changed("continue-on-error") && !flags.continueOnError {
		return usageErr(fmt.Errorf("--continue-on-error=false cannot be honoured with --attach-mode stored on the connector route: every stored create is saved in one connector session, so the run cannot stop before the entries saved alongside it; drop --continue-on-error=false"))
	}
	return nil
}

func manifestHasRecognize(m importManifest) bool {
	for _, entry := range m.Entries {
		if entry.Action == "recognize" {
			return true
		}
	}
	return false
}

// manifestHasResolvedCreate reports whether any manifest entry would run the
// connector-backed stored-create path (mirrors the create filter in importApplyOps).
func manifestHasResolvedCreate(m importManifest) bool {
	for _, entry := range m.Entries {
		if entry.Action == "create" && entry.Status == "resolved" && entry.Item != nil {
			return true
		}
	}
	return false
}

func validateStoredCreateTitles(m importManifest) error {
	for i, entry := range m.Entries {
		if entry.Action != "create" || entry.Status != "resolved" || entry.Item == nil {
			continue
		}
		title, _ := entry.Item["title"].(string)
		if strings.TrimSpace(title) == "" {
			return fmt.Errorf("manifest entry %d stored create missing title", i+1)
		}
	}
	return nil
}

// SaveItems commits the entire batch before SaveAttachment sees its URL.
// Reject malformed sources before even the first parent can land.
func validateStoredConnectorSources(m importManifest) error {
	for i, entry := range m.Entries {
		if !importApplyCreates(entry) {
			continue
		}
		source := importEntrySourceURL(entry, entry.Item)
		if source == "" {
			continue // SaveAttachment uses the local file URI.
		}
		if _, err := connectorAttachmentURL(source); err != nil {
			return usageErr(fmt.Errorf("manifest entry %d: %w", i+1, err))
		}
	}
	return nil
}

// manifestHasAttachEntries reports whether any entry attaches to an existing item.
func manifestHasAttachEntries(m importManifest) bool {
	for _, entry := range m.Entries {
		if entry.Action == "attach" && entry.MatchedKey != "" {
			return true
		}
	}
	return false
}

// importApplyWritesThroughWeb reports whether a run without stored uploads or
// resolver fetches writes through the Web API at all: a create, or an attach
// that --attach-mode does not turn into a no-op. Recognition goes through the
// connector and a skip writes nothing, so a batch of those resolves no Web
// account and needs no key.
func importApplyWritesThroughWeb(m importManifest, attachMode string) bool {
	return manifestHasResolvedCreate(m) || (attachMode != "none" && manifestHasAttachEntries(m))
}

// importApplyCreateRouteKey holds, in the command context, the create route
// import apply probed and checked.
type importApplyCreateRouteKey struct{}

// importApplyCreateVia is the route a stored create takes: the route the
// command already probed and checked, so the save session and every entry use
// the plane the library check saw; without one, a fresh resolution.
func importApplyCreateVia(ctx context.Context, flags *rootFlags, collectionRequested bool) (string, error) {
	if route, ok := ctx.Value(importApplyCreateRouteKey{}).(createRoute); ok {
		return route.via, nil
	}
	return flags.resolveCreateVia(ctx, collectionRequested)
}

var storedConnectorRecoveryTimeout = connectorReparentVisibilityTimeout

// connectorAttachmentURL validates and normalises the source URL a stored
// connector import hands SaveAttachment. Recovery later matches the saved
// child on this exact URL, so the run never writes anything of its own into
// the user's attachment URL.
func connectorAttachmentURL(rawURL string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", fmt.Errorf("connector attachment URL %q: %w", rawURL, err)
	}
	if parsed.Scheme == "" {
		return "", fmt.Errorf("connector attachment URL %q is not absolute", rawURL)
	}
	return parsed.String(), nil
}

// attachmentURLMatches reports whether a saved child's URL is the normalised
// URL this write sent.
func attachmentURLMatches(stored, want string) bool {
	parsed, err := url.Parse(strings.TrimSpace(stored))
	return err == nil && parsed.String() == want
}

// isZoteroObjectKey reports whether key is a real Zotero object key: exactly
// 8 characters from Zotero's key alphabet. Recovery records no other value.
func isZoteroObjectKey(key string) bool {
	return len(key) == zoteroKeyLength && strings.Trim(key, zoteroKeyAlphabet) == ""
}

// recentTopItem is one top-level item Zotero added inside a stored import's
// time window.
type recentTopItem struct {
	key, title, itemType, library string
}

// recentTopItemsSince reads every top-level item added at or after floor,
// newest first, paging until an item falls before floor. The before-save
// snapshot and the after-save recovery both read through this one query, so
// no item inside the window can sit in a gap between the two reads.
func recentTopItemsSince(c *client.Client, floor time.Time) ([]recentTopItem, error) {
	return readRecentTopItems(c, floor, nil)
}

func readRecentTopItems(c *client.Client, floor time.Time, snapshot *recentParentsCache) ([]recentTopItem, error) {
	// The items were created seconds ago; a cached list would not contain them.
	c.NoCache = true
	var items []recentTopItem
	var seen map[string]bool
	for start := 0; ; start += recentItemLookupLimit {
		data, err := c.Get("/items/top", map[string]string{
			"sort":      "dateAdded",
			"direction": "desc",
			"limit":     strconv.Itoa(recentItemLookupLimit),
			"start":     strconv.Itoa(start),
		})
		if err != nil {
			return nil, err
		}
		var page []json.RawMessage
		if err := json.Unmarshal(data, &page); err != nil {
			return nil, err
		}
		// Even a row older than the snapshot window can identify the desktop.
		if snapshot != nil && start == 0 && len(page) != 0 && isLocalZoteroAPI(c.BaseURL) {
			if library := rowLibraryIdentity(page[0]); strings.HasPrefix(library, "users/") {
				snapshot.library = library
			}
		}
		if seen == nil && len(page) >= recentItemLookupLimit {
			seen = make(map[string]bool, len(page))
		}
		before := len(seen)
		for _, entry := range page {
			if !addedAfter(entry, floor) {
				return items, nil
			}
			key := jsonStringField(entry, "key")
			if seen != nil && key != "" {
				seen[key] = true
			}
			items = append(items, recentTopItem{
				key:      key,
				title:    jsonStringField(entry, "title"),
				itemType: jsonStringField(entry, "itemType"),
				library:  rowLibraryIdentity(entry),
			})
		}
		if seen != nil && len(page) != 0 && len(seen) == before {
			return nil, apiErr(fmt.Errorf("pagination for /items/top returned no new keys at start %d", start))
		}
		if len(page) < recentItemLookupLimit {
			return items, nil
		}
	}
}

// recentParentsCache keeps one read of the recent items for all the entries of
// a session: SaveItems created every parent before the first file went out, and
// reading them again for each entry costs a session of 1,000 PDFs hours.
type (
	recentParentsKey   struct{}
	recentParentsCache struct {
		items   []recentTopItem
		library string
	}
)

// snapshotRecentParents records, just before a connector save, every
// top-level item already added inside the window that starts at floor. None of
// them can be the parent that save creates, so recovery never binds a write to
// an earlier identical import. A var so tests without a desktop API fake can
// supply the snapshot, like connectorForCreate.
var snapshotRecentParents = func(ctx context.Context, flags *rootFlags, floor time.Time) (map[string]bool, error) {
	local, err := localClientForRoute(ctx, flags)
	if err != nil {
		return nil, err
	}
	cache, _ := ctx.Value(recentParentsKey{}).(*recentParentsCache)
	items, err := readRecentTopItems(local, floor, cache)
	if err != nil {
		return nil, fmt.Errorf("reading the items added before the connector save, which tell this write from an earlier identical import: %w", err)
	}
	prior := make(map[string]bool, len(items))
	for _, item := range items {
		prior[item.key] = true
	}
	return prior, nil
}

// confirmStoredConnectorKeys binds this write to its keys through a parent
// with the entry's title and type added inside this run's window and absent
// from the before-save snapshot, holding one attachment child with the file's
// MD5 and the exact source URL. More than one such child (a concurrent
// identical import) is a refused ambiguity, never a guess.
func confirmStoredConnectorKeys(ctx context.Context, flags *rootFlags, item map[string]any, createdAfter time.Time, priorParents map[string]bool, sourceURL, wantMD5 string) (receipt storedImportReceipt, parentMatches, fileMatches int, err error) {
	if createdAfter.IsZero() || priorParents == nil || strings.TrimSpace(sourceURL) == "" || strings.TrimSpace(wantMD5) == "" {
		return storedImportReceipt{}, 0, 0, fmt.Errorf("connector recovery requires a creation bound, a before-save snapshot, the source URL, and the file MD5")
	}
	title, _ := item["title"].(string)
	itemType, _ := item["itemType"].(string)
	if err := ctx.Err(); err != nil {
		return storedImportReceipt{}, 0, 0, err
	}
	local, err := localClientForRoute(ctx, flags)
	if err != nil {
		return storedImportReceipt{}, 0, 0, err
	}
	deadline := time.Now().Add(storedConnectorRecoveryTimeout)
	if routeDeadline, ok := ctx.Deadline(); ok && routeDeadline.Before(deadline) {
		deadline = routeDeadline
	}
	cache, shared := ctx.Value(recentParentsKey{}).(*recentParentsCache)
	if !shared {
		cache = &recentParentsCache{}
	}
	var lastChildErr error
	for {
		if err := ctx.Err(); err != nil {
			return storedImportReceipt{}, parentMatches, fileMatches, err
		}
		recent := cache.items
		cached := recent != nil
		if !cached {
			if recent, err = recentTopItemsSince(local, createdAfter); err != nil {
				return storedImportReceipt{}, 0, 0, err
			}
			cache.items = recent
		}
		parentMatches, fileMatches = 0, 0
		lastChildErr = nil
		for _, candidate := range recent {
			if priorParents[candidate.key] || candidate.itemType != itemType ||
				!strings.EqualFold(storedFieldText(candidate.title), storedFieldText(title)) {
				continue
			}
			parentMatches++
			if !isZoteroObjectKey(candidate.key) {
				lastChildErr = fmt.Errorf("a matching parent did not expose a valid Zotero key (%q)", candidate.key)
				continue
			}
			rows, childErr := attachmentChildRows(local, candidate.key)
			if childErr != nil {
				lastChildErr = childErr
				continue
			}
			for _, row := range rows {
				if row.Data.ItemType != "attachment" || row.Data.Deleted != 0 ||
					(row.Data.ParentItem != "" && row.Data.ParentItem != candidate.key) ||
					row.Data.LinkMode == "linked_file" || row.Data.LinkMode == "linked_url" ||
					!isZoteroObjectKey(row.Key) ||
					!strings.EqualFold(strings.TrimSpace(row.Data.MD5), wantMD5) ||
					!attachmentURLMatches(row.Data.URL, sourceURL) {
					continue
				}
				fileMatches++
				receipt = storedImportReceipt{Library: candidate.library, ParentKey: candidate.key, AttachmentKey: row.Key, FileMD5: wantMD5}
			}
		}
		switch {
		case fileMatches == 1 && lastChildErr == nil:
			return receipt, parentMatches, fileMatches, nil
		case fileMatches > 1:
			return storedImportReceipt{}, parentMatches, fileMatches, fmt.Errorf("%d recent title/type matches hold the manifest PDF from this source URL; refusing to guess", fileMatches)
		case time.Now().After(deadline):
			if lastChildErr != nil {
				return storedImportReceipt{}, parentMatches, fileMatches, lastChildErr
			}
			return storedImportReceipt{}, parentMatches, fileMatches, fmt.Errorf("the manifest PDF from this source URL did not appear under a recent matching parent within %s", storedConnectorRecoveryTimeout)
		}
		cache.items = nil
		if cached {
			continue // the parent may have appeared since that read
		}
		if err := sleepWithContext(ctx, connectorReparentPollInterval); err != nil {
			return storedImportReceipt{}, parentMatches, fileMatches, err
		}
	}
}

// storedConnectorCreateResult resolves both permanent keys after the file
// lands. A connector write is already committed at this point, so an
// unresolved or ambiguous read-back is a committed conflict, never success.
func storedConnectorCreateResult(ctx context.Context, flags *rootFlags, entry *importApplyStoredEntry, res itemCreateResult, sourceURL, wantMD5 string) (string, map[string]any, error) {
	entryTitle := entry.title
	detail := map[string]any{
		"via": "connector", "committed": true, "title": entryTitle,
		"session": res.Session, "connector_key": res.ConnKey,
		"attachment_url": sourceURL,
	}
	if res.ConnectorError != "" {
		detail["connector_error"] = res.ConnectorError
	}
	receipt, parentMatches, fileMatches, err :=
		confirmStoredConnectorKeys(ctx, flags, entry.item, res.CreatedAfter, entry.priorParents, sourceURL, wantMD5)
	if err != nil {
		detail["recovery_target"] = "parent_attachment_keys"
		detail["parent_matches"] = parentMatches
		detail["file_matches"] = fileMatches
		detail["message"] = fmt.Sprintf("stored connector import %q committed in session %s with connector key %s and attachment URL %q, but its permanent keys could not be confirmed: %v. Do not retry; inspect Zotero for an attachment with that URL under an item with this title",
			sanitizeForTerminal(entryTitle), res.Session, res.ConnKey, sourceURL, err)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "conflict", detail, ctxErr
		}
		return "conflict", detail, nil
	}
	receipt.Session = res.Session
	entry.receipt = receipt
	detail["key"] = receipt.ParentKey
	detail["parent_key"] = receipt.ParentKey
	detail["attachment_key"] = receipt.AttachmentKey
	return "applied", detail, nil
}

func storedConnectorCommittedDetail(res itemCreateResult, entryTitle, sourceURL, message string) map[string]any {
	return map[string]any{
		"via": "connector", "committed": true, "title": entryTitle,
		"session": res.Session, "connector_key": res.ConnKey,
		"attachment_url": sourceURL, "recovery_target": "parent_attachment_keys",
		"message": message,
	}
}

// shellQuotePath quotes a file path for the shell a user pastes it into.
// cmd.exe knows only double quotes, which no Windows path can contain.
func shellQuotePath(path string) string {
	if runtime.GOOS == "windows" {
		return `"` + path + `"`
	}
	return shellSingleQuote(path)
}

// importApplyUnresolved reports a create entry without the metadata to create
// its item from.
func importApplyUnresolved(entry importManifestEntry) bool {
	return entry.Action == "create" && (entry.Status != "resolved" || entry.Item == nil)
}

// importApplyUnresolvedWarning names the create entries that apply leaves out
// because nobody fetched their metadata yet.
func importApplyUnresolvedWarning(flags *rootFlags, m importManifest) string {
	const shown = 10
	count := 0
	var numbers []string
	for i, entry := range m.Entries {
		if importApplyUnresolved(entry) {
			if count++; count <= shown {
				numbers = append(numbers, strconv.Itoa(i+1))
			}
		}
	}
	if count == 0 {
		return ""
	}
	if count > shown {
		numbers = append(numbers, "...")
	}
	return fmt.Sprintf("%d manifest create(s) are not imported because their metadata is not resolved (entry %s); run '%s' on the manifest and apply its output, or set \"status\": \"resolved\" on an entry whose item you completed yourself", count, strings.Join(numbers, ", "), libraryScopedCommand(flags, "zotio import resolve"))
}

func storedEntryIdentity(item map[string]any, sources map[string]int) (fingerprint, source string) {
	fingerprint = createBatchWriteToken("", "", item)
	sources[fingerprint]++
	return fingerprint, fingerprint + ":" + strconv.Itoa(sources[fingerprint])
}

// Build mutation ops without network or disk I/O.
func importApplyOps(cmd *cobra.Command, flags *rootFlags, writeClient *client.Client, storedClient *client.Client, m importManifest, attachMode string, fetchPDF bool, defaultCollection string) []mutation.Op {
	ops := make([]mutation.Op, 0, len(m.Entries))
	copies := map[string]int{}  // identical create payloads seen so far
	sources := map[string]int{} // identical manifest items seen so far
	var session *importApplyConnectorSession
	var scope *importApplyIntentScope
	if attachMode == "stored" {
		session = &importApplyConnectorSession{cmd: cmd, flags: flags, collectionKey: defaultCollection}
		scope, _ = cmd.Context().Value(importApplyIntentScopeKey{}).(*importApplyIntentScope)
	}
	for i := range m.Entries {
		entry := m.Entries[i]
		switch entry.Action {
		case "create":
			if importApplyUnresolved(entry) {
				continue
			}
			item := copyImportApplyItem(entry.Item)
			destination := importApplyEntryCollection(entry, defaultCollection)
			addImportCollection(item, destination)
			entryTitle := importApplyEntryTitle(entry, item)
			entryPath := entry.Path
			entryNumber := i + 1
			// The token names the payload and which copy of it this is, not
			// the entry's position: deleting a failed entry must not give the
			// entries after it fresh tokens and create them a second time.
			payload := createBatchWriteToken("", "", item)
			copies[payload]++
			writeToken := createBatchWriteToken("zotio.import.apply", strconv.Itoa(copies[payload]), item)
			// The replay guard names the record alone: a rerun may choose
			// another route or destination, or edit other entries.
			fingerprint, source := storedEntryIdentity(entry.Item, sources)
			var resolverCreate itemCreateResult
			// landed is the item a Web create sent, for the mirror and the
			// journal; the plan names only its title. Zotero desktop serves a
			// connector create itself, so there the mirror is refreshed.
			var landed []mutation.Change
			storedEntry := &importApplyStoredEntry{
				number: entryNumber, title: entryTitle, path: entryPath,
				sourceURL: importEntrySourceURL(entry, item), item: item,
				source: source, fingerprint: fingerprint,
			}
			if scope != nil {
				scope.entries = append(scope.entries, storedEntry)
			}
			// A connector save session has exactly one target: the run's
			// destination. An entry with a destination joins it (the connector
			// route refuses an item that lists any other collection); without
			// one, an entry whose item names its own collection keeps its own
			// session.
			sessionCollection := destination
			if sessionCollection == "" {
				sessionCollection = connectorCollectionKeyFromItem(item)
			}
			entrySession := session
			if session != nil && (sessionCollection == "" || sessionCollection == session.collectionKey || strings.TrimSpace(flags.connectorTarget) != "") {
				session.entries = append(session.entries, storedEntry)
			} else if session != nil {
				// An entry with its own collection needs its own session, but
				// still needs the same durable replay guard as the shared batch.
				entrySession = &importApplyConnectorSession{cmd: cmd, flags: flags, collectionKey: sessionCollection}
				entrySession.entries = append(entrySession.entries, storedEntry)
			} else {
				// Only for the replay guard: a stored connector run that was
				// never confirmed may have made this entry.
				entrySession = &importApplyConnectorSession{cmd: cmd, flags: flags}
				entrySession.entries = append(entrySession.entries, storedEntry)
			}
			changes := []mutation.Change{{Field: "item", Add: entryTitle}}
			// The command refuses --connector-target for a create that would
			// not go through the connector, so here it outranks the collection.
			target := strings.TrimSpace(flags.connectorTarget)
			webDestination := destination
			if webDestination == "" && connectorCollectionKeyFromItem(item) == "" {
				webDestination = importApplyLibraryRoot
			}
			switch {
			case target != "":
				changes = append(changes, mutation.Change{Field: "collection", Add: "connector target " + target})
			case fetchPDF && destination == "" && connectorCollectionKeyFromItem(item) == "":
				changes = append(changes, mutation.Change{Field: "collection", Add: importApplyDesktopSelection})
			case webDestination != "":
				// The Web route and a stored connector session agree here:
				// the destination key, or the library root.
				changes = append(changes, mutation.Change{Field: "collection", Add: webDestination})
			}
			ops = append(ops, mutation.Op{
				ID:        fmt.Sprintf("import.apply:%03d:create", entryNumber),
				Kind:      "import_create",
				Changes:   changes,
				Effective: func() []mutation.Change { return landed },
				Apply: func() (string, any, error) {
					itemType, _ := item["itemType"].(string)
					itemType = strings.TrimSpace(itemType)
					if itemType == "" {
						return "failed", nil, fmt.Errorf("manifest entry %d item missing itemType", entryNumber)
					}
					if attachMode != "stored" && importIntentsExist() {
						if err := entrySession.checkIntents(); err != nil {
							return "failed", nil, err
						}
						if err := refuseUnconfirmedPDFImport(entryPath); err != nil {
							return "failed", nil, err
						}
					}
					// Stored creates use the selected route for the parent. The
					// connector can save both objects in one desktop session; the
					// Web route creates the parent, then delegates the child bytes
					// to the same exactly-once uploader as `attachments add`.
					if attachMode == "stored" {
						// A batch-mate's outcome was settled when the shared
						// session ran. Its file may be gone by now, which
						// changes nothing that was committed, so the outcome is
						// read before the file preflight the fallback needs.
						if status, detail, err, shared := entrySession.apply(storedEntry); shared {
							return status, detail, err
						}
						attachmentReq, err := prepareStoredCreate(entryNumber, entryPath)
						if err != nil {
							return "failed", nil, err
						}
						collectionRequested := connectorCollectionKeyFromItem(item) != "" || strings.TrimSpace(flags.connectorTarget) != ""
						via, err := importApplyCreateVia(cmd.Context(), flags, collectionRequested)
						if err != nil {
							return "failed", nil, err
						}
						var connectorSource io.ReadCloser
						var priorParents map[string]bool
						if via == "connector" {
							connectorSource, err = openVerifiedAttachmentSource(attachmentReq)
							if err != nil {
								return "failed", nil, fmt.Errorf("opening connector attachment before creating its parent: %w", err)
							}
							defer func() { _ = connectorSource.Close() }()
							// Taken before the save with a floor no later than the
							// one the route records, so the snapshot covers every
							// item recovery can see. Without it the save could not
							// be attributed afterwards; nothing is written yet, so
							// a failed read fails the entry cleanly.
							priorParents, err = snapshotRecentParents(cmd.Context(), flags, time.Now().UTC().Add(-recentItemClockSkew))
							if err != nil {
								return "failed", nil, err
							}
						}
						var res itemCreateResult
						if via == "web" {
							// The parent goes out under the entry's write token,
							// like every other Web create here, so a rerun after
							// Zotero finished a lost request is refused instead of
							// creating a second parent.
							if writeClient == nil {
								return "failed", nil, fmt.Errorf("missing Web API write client")
							}
							createdKey, conflict, err := postImportApplyParent(writeClient, flags, writeToken, copies[payload] == 1, entryNumber, entryTitle, item)
							if err != nil {
								if conflict != nil {
									return "conflict", conflict, err
								}
								return "failed", nil, err
							}
							res = itemCreateResult{Via: "web", WebKey: createdKey}
						} else {
							res, err = routeCreateItemViaWithOptions(
								cmd.Context(), flags, via, writeClient, item, importEntrySourceURL(entry, item),
								collectionRequested, routeCreateOptions{preserveUnresolvedConnectorWrite: true},
							)
						}
						if err != nil {
							// routeCreateItem deliberately returns a POPULATED
							// result alongside its error when the item was
							// already committed and only a later step failed
							// (create_route.go: SaveItems succeeded but the
							// collection filing did not). Dropping res here
							// would discard the only evidence of that parent
							// and report a clean failure over an orphan.
							if res.FilingFailed {
								return "conflict", unfiledStoredParentDetail(res, entryTitle, err), err
							}
							if res.Session != "" || res.WebKey != "" {
								return "conflict", orphanedParentDetail(res, entryTitle, err), err
							}
							return "failed", nil, err
						}
						if res.Via == "web" && res.WebKey != "" {
							landed = []mutation.Change{{Field: "item", Add: item}}
						}
						switch res.Via {
						case "connector":
							conn, err := flags.newConnector()
							if err != nil {
								return "conflict", orphanedConnectorParentDetail(res, entryTitle, err), err
							}
							return saveStoredConnectorAttachment(cmd.Context(), flags, conn, res, &importApplyStoredEntry{
								number: entryNumber, title: entryTitle, path: entryPath,
								sourceURL: importEntrySourceURL(entry, item), item: item,
								priorParents: priorParents,
							}, attachmentReq, connectorSource)
						case "web":
							req := attachmentReq
							bindStoredUploadParent(&req, res.WebKey)
							status, reason, err := applyStoredUpload(cmd.Context(), storedClient, req, flags)
							detail := map[string]any{
								"via":               "web",
								"key":               res.WebKey,
								"parent_key":        res.WebKey,
								"attachment_result": reason,
							}
							if upload, ok := reason.(map[string]any); ok {
								detail["attachment_key"] = upload["item_key"]
							}
							if status == "conflict" || status == "failed" {
								detail["title"] = entryTitle
								detail["committed"] = true // the parent exists independently of the file outcome
								if upload, ok := reason.(map[string]any); ok {
									for _, key := range []string{"registered", "upload"} {
										if value, present := upload[key]; present {
											detail[key] = value
										}
									}
								}
								cause := err
								if cause == nil {
									cause = fmt.Errorf("attachment upload %s: %v", status, reason)
								}
								resume := renderFollowUpCommand(flags.group, shellQuotePath, commandText("attachments add "+res.WebKey), commandValue(req.Path), commandText("--attach-mode stored --via web --yes"))
								recovery := fmt.Errorf("item %q was created, but the file upload did not finish with a confirmed outcome: %w; resume with %s; do not delete the parent and rerun the manifest", entryTitle, cause, resume)
								detail["message"] = recovery.Error()
								if err != nil {
									return status, detail, recovery
								}
								return status, detail, nil
							}
							return "applied", detail, nil
						default:
							return "failed", nil, fmt.Errorf("unsupported stored-create route %q", res.Via)
						}
					}
					if fetchPDF {
						created, createErr := routeCreateItem(
							cmd.Context(),
							flags,
							nil,
							item,
							importEntrySourceURL(entry, item),
							connectorCollectionKeyFromItem(item) != "" || strings.TrimSpace(flags.connectorTarget) != "",
						)
						resolverCreate = created
						if created.Via == "web" && created.WebKey != "" {
							landed = []mutation.Change{{Field: "item", Add: item}}
						} else if created.FilingFailed {
							landed = landedCreateChanges(changes, "")
						}
						return singleItemCreateApplyResult(resolverCreate, createErr, entryTitle)
					}
					if writeClient == nil {
						return "failed", nil, fmt.Errorf("missing write client")
					}
					tmpl, err := fetchItemTemplate(cmd.Context(), flags, itemType)
					if err != nil {
						return "failed", nil, err
					}
					if err := validateItemFields(tmpl, item); err != nil {
						return "failed", nil, err
					}
					if attachMode == "linked-file" && entryPath != "" {
						// Checked first: a missing file must not leave an item
						// without it, or an attachment that points nowhere.
						if _, err := newLinkedFileRequest("", entryPath, ""); err != nil {
							return "failed", nil, err
						}
					}
					createdKey, conflict, err := postImportApplyParent(writeClient, flags, writeToken, copies[payload] == 1, entryNumber, entryTitle, item)
					if err != nil {
						if conflict != nil {
							return "conflict", conflict, err
						}
						return "failed", nil, err
					}
					landed = []mutation.Change{{Field: "item", Add: item}}
					// "key" is what the engine adopts as the journaled key, so
					// `journal undo` can trash this item.
					detail := map[string]any{"key": createdKey, "parent_key": createdKey}
					if attachMode == "linked-file" && entryPath != "" {
						attachmentKey, created, err := attachImportLinkedFile(writeClient, createdKey, entryPath, flags)
						if err != nil {
							// The parent is already committed and nothing rolls it back, so the
							// failure must carry the evidence to reconcile by hand: "key" lets
							// the engine journal the created parent, "committed" keeps the
							// reason in the journal, and "message" is the only thing the
							// human renderer prints. Status stays "failed" (no new status
							// string): the envelope is not OK and the exit is non-zero.
							detail["key"] = createdKey
							detail["committed"] = true
							detail["title"] = entryTitle
							detail["attachment_error"] = err.Error()
							detail["message"] = fmt.Sprintf("item %q was created (%s) but the linked file was not attached: %v; attach it with: %s", entryTitle, createdKey, err,
								renderFollowUpCommand(flags.group, shellQuotePath, commandText("attachments add "+createdKey), commandValue(entryPath), commandText("--attach-mode linked-file --yes")))
							return "failed", detail, nil
						}
						detail["attachment_key"] = attachmentKey
						detail["attachment_created"] = created
					}
					return "applied", detail, nil
				},
			})
			if attachMode == "stored" {
				// The shared SaveItems carries this entry as soon as the first
				// batch-mate applies, so a run canceled before this entry's own
				// turn must still report what the session did with it.
				ops[len(ops)-1].Dispatched = storedEntry.sent
			}
			if fetchPDF {
				ops = append(ops, mutation.Op{
					ID:   fmt.Sprintf("import.apply:%03d:resolver-pdf", entryNumber),
					Key:  entryTitle,
					Kind: "attachment_create",
					Changes: []mutation.Change{{
						Field: "attachment",
						Add: map[string]any{
							"source":    "resolver",
							"condition": "when an open-access PDF resolver is available",
						},
					}},
					Apply: func() (string, any, error) {
						outcome, err := attachResolverPDF(cmd.Context(), flags, &resolverCreate)
						return resolverPDFApplyResult(resolverCreate, outcome, err)
					},
				})
			}
		case "recognize":
			if entry.Path == "" {
				continue
			}
			entryPath := entry.Path
			entryNumber := i + 1
			// Recognize unidentified PDFs through Zotero's desktop Connector
			// API; the recognition's own save session files the new item.
			ops = append(ops, importPDFOp(cmd, flags, nil, entryPath, filepath.Base(entryPath), entryNumber,
				importApplyEntryCollection(entry, defaultCollection)))
		case "attach":
			if entry.MatchedKey == "" {
				continue
			}
			matchedKey := entry.MatchedKey
			entryPath := entry.Path
			entryNumber := i + 1
			op := mutation.Op{
				ID:   fmt.Sprintf("import.apply:%03d:attach", entryNumber),
				Key:  matchedKey,
				Kind: "import_attach",
			}
			if attachMode == "none" {
				ops = append(ops, op)
				continue
			}
			op.Changes = []mutation.Change{{Field: "attachment", Add: filepath.Base(entryPath)}}
			op.Apply = func() (string, any, error) {
				if entryPath == "" {
					return "failed", nil, fmt.Errorf("manifest entry %d attachment path is empty", entryNumber)
				}
				if err := refuseUnconfirmedPDFImport(entryPath); err != nil {
					return "failed", nil, err
				}
				if attachMode == "stored" {
					req, err := newStoredUploadRequest(matchedKey, entryPath, "")
					if err != nil {
						return "failed", nil, err
					}
					req.ExistingParent = true
					return applyStoredUpload(cmd.Context(), storedClient, req, flags)
				}
				if writeClient == nil {
					return "failed", nil, fmt.Errorf("missing write client")
				}
				if err := refuseTrashedParent(writeClient, matchedKey, flags); err != nil {
					return "failed", nil, err
				}
				attachmentKey, created, err := attachImportLinkedFile(writeClient, matchedKey, entryPath, flags)
				var conflict *storedConflictError
				if errors.As(err, &conflict) {
					// The token was already submitted but no matching child is
					// visible: the write may have committed, so keep the
					// evidence in the journal instead of inviting a re-apply.
					return "conflict", map[string]any{
						"committed": true, "parent_key": matchedKey, "title": filepath.Base(entryPath),
						"message": conflict.Error(),
					}, nil
				}
				if err != nil {
					return "failed", nil, err
				}
				detail := map[string]any{"parent_key": matchedKey, "attachment_key": attachmentKey}
				if !created {
					detail["note"] = "identical linked-file attachment already present"
					return "no_op", detail, nil
				}
				return "applied", detail, nil
			}
			ops = append(ops, op)
		case "skip":
			if entry.Classification != "duplicate" || entry.MatchedKey == "" {
				continue
			}
			ops = append(ops, mutation.Op{
				ID:   fmt.Sprintf("import.apply:%03d:duplicate", i+1),
				Key:  entry.MatchedKey,
				Kind: "import_duplicate",
			})
		}
	}
	return ops
}

// postImportApplyParent creates one manifest entry's parent item through the
// Web API. The write token is a pure function of the entry's payload, so
// applying the same manifest replays the same token: an entry whose request
// Zotero already finished is answered 412 instead of duplicated. A lost response, 5xx or
// rejected replay returns a committed-conflict detail with the refusal as its
// error, never a clean failure that invites another replay. A nil detail with
// an error is an ordinary failure.
func postImportApplyParent(writeClient importApplyPoster, flags *rootFlags, writeToken string, onlyCopy bool, entryNumber int, entryTitle string, item map[string]any) (string, map[string]any, error) {
	if err := refuseTrashedTargets(flags, true, importItemCollectionKeys(item)...); err != nil {
		return "", nil, err
	}
	// The token of a refused copy must stay spent. When the user deletes that
	// entry, the copy Zotero accepted takes over its number, and a fresh token
	// would create it a second time.
	data, _, err := postRepeatableCreateBatch(writeClient, "/items", []map[string]any{item}, writeToken, onlyCopy)
	if err != nil {
		if isCommittedCreateConflict(err) {
			refusal := ambiguousCreateRefusal("import apply", fmt.Sprintf("manifest entry %d %q", entryNumber, entryTitle), err)
			return "", map[string]any{"committed": true, "outcome": "unknown", "title": entryTitle, "message": refusal.Error()}, refusal
		}
		return "", nil, classifyAPIError(err, flags)
	}
	clientKey, _ := item["key"].(string)
	var receipts batchReceipts
	envelopeErr := receipts.decode(data, 1)
	createdKey := receipts.createdKey("0")
	if envelopeErr != nil || createdKey == "" || clientKey != "" && createdKey != clientKey {
		// A 2xx without a readable key is a rejection only when the envelope
		// says so explicitly; anything else leaves a dispatched create's
		// outcome unproven, so it is a committed conflict, never a clean failure.
		if raw := receipts.Failed["0"]; envelopeErr == nil && raw != nil {
			failure := decodeBatchWriteFailure(raw)
			if !failure.Malformed && (clientKey == "" || failure.Key == "" || failure.Key == clientKey) {
				return "", nil, importRejection(data)
			}
		}
		refusal := ambiguousCreateRefusal("import apply", fmt.Sprintf("manifest entry %d %q", entryNumber, entryTitle),
			fmt.Errorf("could not read created item key from /items response"))
		return "", map[string]any{"committed": true, "outcome": "unknown", "title": entryTitle, "message": refusal.Error()}, refusal
	}
	return createdKey, nil, nil
}

// prepareStoredCreate checks a stored create's file before any parent exists,
// so an unreadable file never leaves an orphaned item behind.
func prepareStoredCreate(entryNumber int, entryPath string) (storedUploadRequest, error) {
	if entryPath == "" {
		return storedUploadRequest{}, fmt.Errorf("manifest entry %d attachment path is empty", entryNumber)
	}
	if err := validateImportStoredAttachment(entryPath); err != nil {
		return storedUploadRequest{}, err
	}
	if err := refuseUnconfirmedPDFImport(entryPath); err != nil {
		return storedUploadRequest{}, err
	}
	return newStoredUploadRequest("", entryPath, "")
}

// importApplyStoredEntry is one stored create manifest entry and, once the
// shared connector session has run, that entry's own outcome.
type importApplyStoredEntry struct {
	number         int
	title          string
	path           string
	sourceURL      string
	item           map[string]any
	source         string // the manifest item and which copy of it this is
	intentPath     string
	intentIdentity string
	fingerprint    string // exact manifest item, independent of copy number
	request        *storedUploadRequest
	receipt        storedImportReceipt
	// priorParents lists the top-level items that existed in the recovery
	// window just before the connector save; none of them is this write.
	priorParents map[string]bool

	status string
	detail any
	err    error
	// dispatched marks an entry that the shared SaveItems carried.
	dispatched bool
}

// sent reports whether the shared SaveItems carried this entry, so its
// outcome exists whatever happens to the run afterwards.
func (e *importApplyStoredEntry) sent() bool {
	return e.dispatched
}

func (e *importApplyStoredEntry) record(status string, detail map[string]any, err error) {
	e.status, e.err = status, err
	// A nil map stored in an interface is not a nil reason; the engine would
	// then drop the error text it otherwise renders.
	if detail != nil {
		e.detail = detail
	}
}

// importApplyConnectorSession saves every connector-bound stored create of one
// invocation in a single desktop save session. Zotero opens its own progress UI
// per session and no connector endpoint closes one; the 2026-08-22 run of 78
// one-item sessions left Zotero unresponsive. The first applied entry runs the
// session and every entry then reports its own recorded outcome.
type importApplyConnectorSession struct {
	cmd     *cobra.Command
	flags   *rootFlags
	entries []*importApplyStoredEntry
	// collectionKey is the run's destination; it becomes the session target
	// unless --connector-target already names one.
	collectionKey string
	// A nil value means this session created the guard. Otherwise retain
	// the exact bytes --reimport replaced, including any unknown fields.
	priorIntents map[string][]byte
	parents      recentParentsCache

	done     bool
	via      string
	routeErr error
}

// The command owns cleanup only after runMutation has journaled every outcome.
type importApplyIntentScopeKey struct{}
type importApplyIntentScope struct {
	entries []*importApplyStoredEntry
	history map[string]*storedImportHistory
}

type importApplyPending struct {
	importFilePending
	ConnectorKeys []string        `json:"connector_keys"`
	FileMD5       string          `json:"file_md5"`
	EntryNumber   int             `json:"entry_number"`
	Library       string          `json:"library"`
	PriorParents  map[string]bool `json:"prior_parents"`
	SourceURL     string          `json:"source_url"`
	CreatedAfter  time.Time       `json:"created_after"`
}

// checkIntents checks every entry before file preflight can shrink the batch.
// The identity is the record itself, so neither another route, destination or
// file nor an edit elsewhere in the manifest loses it; the hash belongs in the
// evidence.
func (s *importApplyConnectorSession) checkIntents() error {
	reimport, _ := s.cmd.Flags().GetBool("reimport")
	if len(s.entries) == 0 || s.entries[0].intentPath != "" {
		return nil // checked before the mutation engine started
	}
	dir, err := journalDir()
	if err != nil {
		return err
	}
	return checkStoredImportIntents(dir, s.entries, reimport)
}

func checkStoredImportIntents(dir string, entries []*importApplyStoredEntry, reimport bool) error {
	for _, entry := range entries {
		path, identity := importFilePendingPathIn(dir, []byte(entry.source), storedEntryIntentFormat)
		entry.intentPath, entry.intentIdentity = path, identity
		prior, err := readImportFilePending(path)
		if err != nil {
			return err
		}
		if prior != nil && !reimport {
			return storedImportReplayErr(fmt.Errorf("an earlier stored import (session %s, started %s) may already have created manifest entry %d; refusing automatic replay: reconcile its item and attachment using %s, then use --reimport only if another create is intended", prior.Session, prior.StartedAt, entry.number, path))
		}
	}
	return nil
}

// recordIntent persists each dispatched entry's evidence before SaveItems.
func (s *importApplyConnectorSession) recordIntent(batch []*importApplyStoredEntry, requests []storedUploadRequest, results []itemCreateResult, target string) error {
	reimport, _ := s.cmd.Flags().GetBool("reimport")
	s.priorIntents = make(map[string][]byte, len(batch))
	for i, entry := range batch {
		var prior []byte
		if reimport {
			var err error
			prior, err = os.ReadFile(entry.intentPath)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return errors.Join(fmt.Errorf("reading prior import intent: %w", err), s.clearIntents())
			}
		}
		sourceURL, err := entry.connectorSourceURL()
		if err != nil {
			return errors.Join(err, s.clearIntents())
		}
		record := importApplyPending{
			importFilePending: newImportFilePending(results[i].Session, entry.intentIdentity, storedEntryIntentFormat, 1, target),
			ConnectorKeys:     []string{results[i].ConnKey},
			FileMD5:           requests[i].MD5,
			EntryNumber:       entry.number,
			Library:           s.parents.library,
			PriorParents:      entry.priorParents,
			SourceURL:         sourceURL,
			CreatedAfter:      results[i].CreatedAfter,
		}
		raw, err := json.Marshal(record)
		if err == nil {
			// A directory sync can fail after the rename has replaced the guard.
			s.priorIntents[entry.intentPath] = prior
			err = cliutil.AtomicWriteDurableFile(entry.intentPath, raw, 0o600, 0o700)
		}
		if err != nil {
			return errors.Join(fmt.Errorf("recording stored import intent before dispatch: %w", err), s.clearIntents())
		}
	}
	return nil
}

// clearIntents is safe only when the connector confirms that nothing committed,
// or when intent publication failed before dispatch.
func (s *importApplyConnectorSession) clearIntents() error {
	var errs []error
	for path, prior := range s.priorIntents {
		if prior != nil {
			if err := cliutil.AtomicWriteDurableFile(path, prior, 0o600, 0o700); err != nil {
				errs = append(errs, fmt.Errorf("restoring prior import intent %s: %w", path, err))
			}
		} else if err := retireImportIntent(path); err != nil {
			errs = append(errs, fmt.Errorf("removing uncommitted import intent %s: %w", path, err))
		}
	}
	return errors.Join(errs...)
}

// apply reports entry's outcome from the shared session. shared is false when
// the route resolved to the Web API, so the caller keeps its per-entry path.
func (s *importApplyConnectorSession) apply(entry *importApplyStoredEntry) (status string, detail any, err error, shared bool) {
	if !s.done {
		s.done = true
		s.run()
	}
	if s.routeErr != nil {
		return "failed", nil, s.routeErr, true
	}
	if s.via != "connector" {
		return "", nil, nil, false
	}
	return entry.status, entry.detail, entry.err, true
}

func (s *importApplyConnectorSession) run() {
	ctx := s.cmd.Context()
	flags := s.flags
	target := strings.TrimSpace(flags.connectorTarget)
	via, err := importApplyCreateVia(ctx, flags, target != "" || s.collectionKey != "")
	if err != nil {
		s.routeErr = err
		return
	}
	s.via = via
	// An unconfirmed connector run may have created the items, so it stops a
	// rerun on the Web route too.
	if err := s.checkIntents(); err != nil {
		s.routeErr = err
		return
	}
	if via != "connector" {
		return
	}

	// Entries that cannot load their file are left out of the session, so
	// they fail cleanly instead of committing a parent without its file.
	batch := make([]*importApplyStoredEntry, 0, len(s.entries))
	requests := make([]storedUploadRequest, 0, len(s.entries))
	for _, entry := range s.entries {
		if itemType, _ := entry.item["itemType"].(string); strings.TrimSpace(itemType) == "" {
			entry.record("failed", nil, fmt.Errorf("manifest entry %d item missing itemType", entry.number))
			continue
		}
		req, err := entry.prepare()
		if err != nil {
			entry.record("failed", nil, err)
			continue
		}
		// Opened again right before SaveAttachment: holding one descriptor per
		// entry for the whole session would exhaust the limit on large batches.
		source, err := openVerifiedAttachmentSource(req)
		if err != nil {
			entry.record("failed", nil, fmt.Errorf("opening connector attachment before creating its parent: %w", err))
			continue
		}
		_ = source.Close()
		batch = append(batch, entry)
		requests = append(requests, req)
	}
	if len(batch) == 0 {
		return
	}
	failAll := func(err error) {
		for _, entry := range batch {
			entry.record("failed", nil, err)
		}
	}
	conn, err := connectorForCreate(flags)
	if err != nil {
		failAll(err)
		return
	}
	if target != "" {
		if err := refuseUnlistedConnectorTarget(ctx, conn, target); err != nil {
			failAll(err)
			return
		}
	} else if s.collectionKey != "" {
		// Resolved before SaveItems so an unmappable destination fails the
		// batch cleanly instead of leaving committed items unfiled.
		target, err = resolveConnectorTarget(ctx, flags, conn, s.collectionKey)
		if err != nil {
			failAll(err)
			return
		}
	}
	if target == "" {
		// A session without a target files into the collection selected in
		// Zotero desktop, which the run's preview cannot know. Name the
		// library root instead, as the preview says.
		target, err = connectorLibraryRootTarget(ctx, flags, conn)
		if err != nil {
			failAll(err)
			return
		}
	}
	sessionID, err := connector.NewID()
	if err != nil {
		failAll(err)
		return
	}
	// The connector-local "id" travels on a copy so the recorded change and
	// the key read-back see the manifest item unchanged.
	results := make([]itemCreateResult, len(batch))
	payload := make([]map[string]any, len(batch))
	for i, entry := range batch {
		connectorKey, err := connector.NewID()
		if err != nil {
			failAll(err)
			return
		}
		copied := copyImportApplyItem(entry.item)
		copied["id"] = connectorKey
		payload[i] = copied
		results[i] = itemCreateResult{Via: "connector", Session: sessionID, ConnKey: connectorKey}
	}
	flags.allowConnectorTime(conn, len(batch))
	createdAfter := time.Now().UTC().Add(-recentItemClockSkew)
	for i := range results {
		results[i].CreatedAfter = createdAfter
	}
	// Snapshot the window before the save, so recovery can tell this batch's
	// parents from an earlier identical import. A save that could not be
	// attributed afterwards is worse than a refused one: a run canceled before
	// this point, or a failed snapshot read, has written nothing, so its
	// entries fail cleanly and the engine reports the rest as not attempted.
	if err := ctx.Err(); err != nil {
		failAll(err)
		return
	}
	ctx = context.WithValue(ctx, recentParentsKey{}, &s.parents)
	prior, err := snapshotRecentParents(ctx, flags, createdAfter)
	if err != nil {
		failAll(err)
		return
	}
	for _, entry := range batch {
		entry.priorParents = prior
	}
	if err := s.recordIntent(batch, requests, results, target); err != nil {
		failAll(err)
		return
	}
	for _, entry := range batch {
		entry.dispatched = true
	}
	defer invalidateAfterConnectorWrite(flags)
	if saveErr := conn.SaveItems(ctx, sessionID, "", payload); saveErr != nil {
		if !errors.Is(saveErr, connector.ErrCommitted) && !errors.Is(saveErr, connector.ErrOutcomeUnknown) {
			// A rejected request did not create any parent. Do not strand a
			// replay guard or describe this known non-commit as uncertain.
			for _, entry := range batch {
				entry.dispatched = false
			}
			failAll(errors.Join(saveErr, s.clearIntents()))
			return
		}
		// The connector can report an error after committing the items, so
		// no entry may report a clean failure that invites a re-create.
		cause := fmt.Errorf("connector save outcome is unresolved; refusing an automatic retry: %w", saveErr)
		for i, entry := range batch {
			results[i].ConnectorError = saveErr.Error()
			entry.record("conflict", orphanedParentDetail(results[i], entry.title, cause), cause)
		}
		return
	}
	if target != "" {
		if err := conn.UpdateSession(ctx, sessionID, target, nil, ""); err != nil {
			for i, entry := range batch {
				results[i].FilingFailed, results[i].Target = true, target
				if strings.TrimSpace(flags.connectorTarget) == "" {
					results[i].Collection = s.collectionKey
				}
				entry.record("conflict", unfiledStoredParentDetail(results[i], entry.title, err), err)
			}
			return
		}
	}
	for i, entry := range batch {
		source, err := openVerifiedAttachmentSource(requests[i])
		if err != nil {
			entry.record("conflict", orphanedConnectorParentDetail(results[i], entry.title, err), err)
			continue
		}
		status, detail, err := saveStoredConnectorAttachment(ctx, flags, conn, results[i], entry, requests[i], source)
		_ = source.Close()
		entry.record(status, detail, err)
		// A parent this run has bound is no later entry's: two identical
		// entries in one manifest each keep their own keys.
		if parentKey, _ := detail["parent_key"].(string); status == "applied" && parentKey != "" {
			prior[parentKey] = true
		}
	}
}

func (entry *importApplyStoredEntry) connectorSourceURL() (string, error) {
	// Zotero's importFromNetworkStream hard-rejects an empty url ("'url' not
	// provided"), which the connector surfaces as an opaque HTTP 500 AFTER the
	// parent item was already created. A locally scanned PDF has no DOI or web
	// source, so fall back to the file's own URI.
	attachmentURL := entry.sourceURL
	if strings.TrimSpace(attachmentURL) == "" {
		attachmentURL = localFileURL(entry.path)
	}
	return connectorAttachmentURL(attachmentURL)
}

// saveStoredConnectorAttachment attaches the manifest file to a parent the
// connector already committed in res.Session, then resolves both permanent
// keys against the file's MD5 and the exact source URL.
func saveStoredConnectorAttachment(ctx context.Context, flags *rootFlags, conn *connector.Client, res itemCreateResult, entry *importApplyStoredEntry, req storedUploadRequest, source io.ReadCloser) (string, map[string]any, error) {
	sourceURL, err := entry.connectorSourceURL()
	if err != nil {
		return "conflict", orphanedConnectorParentDetail(res, entry.title, err), err
	}
	defer invalidateAfterConnectorWrite(flags)
	if err := conn.SaveAttachment(ctx, res.Session, res.ConnKey, "Full Text PDF", sourceURL, "application/pdf", source, req.Size); err != nil {
		cause := orphanedParentError(entry.title, err)
		detail := storedConnectorCommittedDetail(res, entry.title, sourceURL,
			fmt.Sprintf("%s Connector evidence: session %s, connector key %s, attachment URL %s.",
				cause.Error(), res.Session, res.ConnKey, sourceURL))
		return "conflict", detail, err
	}
	return storedConnectorCreateResult(ctx, flags, entry, res, sourceURL, req.MD5)
}

// validateImportStoredAttachment checks that a stored upload can load the
// named attachment before creating a parent that would otherwise be orphaned.
func validateImportStoredAttachment(path string) error {
	file, err := os.Open(path) //nolint:gosec // G304: importing a user-named local file is the command's purpose.
	if err != nil {
		return fmt.Errorf("reading attachment %s: %w", path, err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("reading attachment %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("reading attachment %s: not a regular file", path)
	}
	if info.Size() >= int64(^uint(0)>>1) {
		return fmt.Errorf("reading attachment %s: file is too large to load", path)
	}
	return nil
}

// A stored create commits the parent item before it attaches the file, and
// this package deliberately does not roll back or retry (the mutation model is
// non-transactional). Both routes can therefore leave a parent behind with no
// file, so both report the same thing: what was created, and how to finish or
// undo it by hand.
//
// "message" carries the human text because reasonText, the engine's
// human-output renderer, prints only a structured reason's "message" field —
// without it the failure renders as a bare Go map.

// orphanedConnectorParentDetail reports the evidence needed to find a parent
// the connector route created. The connector protocol never returns a Zotero
// item key for it (SaveAttachment takes only the connector-local ConnKey), so
// session/key/title is the best available correlation.
func orphanedConnectorParentDetail(res itemCreateResult, entryTitle string, cause error) map[string]any {
	message := fmt.Sprintf("%s Connector evidence: session %s, connector key %s. Do not retry until the library is reconciled.",
		orphanedParentError(entryTitle, cause).Error(), res.Session, res.ConnKey)
	return map[string]any{
		"committed":     true,
		"via":           "connector",
		"session":       res.Session,
		"connector_key": res.ConnKey,
		"title":         entryTitle,
		"message":       message,
	}
}

// unfiledStoredParentDetail reports a parent that the connector saved but did
// not file, or could not confirm it. The run stops there, so its file is not
// attached either. No key is given: the parent's is not proven.
func unfiledStoredParentDetail(res itemCreateResult, entryTitle string, cause error) map[string]any {
	detail := orphanedConnectorParentDetail(res, entryTitle, cause)
	addFilingEvidence(detail, res.Target, res.Collection, cause)
	detail["file_attached"] = false
	detail["message"] = fmt.Sprintf("item %q was created, but its filing into target %q %s; its file was not attached. Find the item in Zotero, file it and attach the file there; do not delete the item and rerun the manifest. Connector evidence: session %s, connector key %s. Do not retry until the library is reconciled.",
		entryTitle, res.Target, filingProblem(cause), res.Session, res.ConnKey)
	return detail
}

// orphanedWebParentDetail reports the same for the Web API route, which does
// know the real Zotero item key — strictly better evidence than the connector
// case, and previously the only thing reported, with no sentence to render.
func orphanedWebParentDetail(parentKey, entryTitle string, cause error) map[string]any {
	return map[string]any{
		"via":        "web",
		"committed":  true,
		"key":        parentKey,
		"parent_key": parentKey,
		"title":      entryTitle,
		"message":    orphanedParentError(entryTitle, cause).Error(),
	}
}

// orphanedParentDetail dispatches on the route actually taken. It exists for
// the failure sites that sit ABOVE the route switch — a create can commit its
// parent and then fail before the caller has branched — where the route is
// known only from the result.
func orphanedParentDetail(res itemCreateResult, entryTitle string, cause error) map[string]any {
	if res.Via == "web" {
		return orphanedWebParentDetail(res.WebKey, entryTitle, cause)
	}
	return orphanedConnectorParentDetail(res, entryTitle, cause)
}

// orphanedParentError does not confuse an unconfirmed upload with absent bytes.
// Connector failures need reconciliation before any new attachment is created.
func orphanedParentError(entryTitle string, cause error) error {
	return fmt.Errorf("item %q was created, but the file upload did not finish with a confirmed outcome: %w; find the item in Zotero and reconcile its attachments before retrying; do not delete the item and rerun the manifest", entryTitle, cause)
}

// Isolate manifest item maps before closure capture.
func copyImportApplyItem(item map[string]any) map[string]any {
	copy := make(map[string]any, len(item))
	for key, value := range item {
		copy[key] = value
	}
	return copy
}

// Choose stable human-readable mutation preview labels.
func importApplyEntryTitle(entry importManifestEntry, item map[string]any) string {
	if strings.TrimSpace(entry.Title) != "" {
		return entry.Title
	}
	if title, ok := item["title"].(string); ok && strings.TrimSpace(title) != "" {
		return title
	}
	if itemType, ok := item["itemType"].(string); ok && strings.TrimSpace(itemType) != "" {
		return itemType
	}
	return "item"
}

// attachImportLinkedFile attaches absPath to parentKey as a linked_file child
// through the same idempotent helper as `attachments add --attach-mode linked-file`:
// an existing child with that path is reused (created=false), and the create
// carries a deterministic write token whose ambiguous or 412 answer is
// reconciled against the parent's children. Re-applying a manifest therefore
// never stacks a second child on the same file.
func attachImportLinkedFile(c *client.Client, parentKey, path string, flags *rootFlags) (string, bool, error) {
	req, err := newLinkedFileRequest(parentKey, path, filepath.Base(path))
	if err != nil {
		return "", false, err
	}
	return ensureLinkedAttachment(c, req, flags)
}

// refuseGroupLinkedFile refuses a linked file for a group library, which
// Zotero allows in My Library only.
func refuseGroupLinkedFile(flags *rootFlags) error {
	cfg, err := config.Load(flags.configPath)
	if err != nil {
		return configErr(err)
	}
	if writeGroupID(cfg, flags.group) != "" {
		return usageErr(fmt.Errorf("--attach-mode linked-file: Zotero allows linked files in My Library only, not in a group library"))
	}
	return nil
}

// Extract the created item key from Zotero batch-create responses.
func createdItemKey(resp json.RawMessage) (string, bool) {
	var receipts batchReceipts
	if receipts.decode(resp, 1) != nil {
		return "", false
	}
	key := receipts.createdKey("0")
	return key, key != ""
}
