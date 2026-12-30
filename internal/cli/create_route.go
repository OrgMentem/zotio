// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// shared connector/Web API route for item creation.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/connector"
	"zotio/internal/mutation"
	"zotio/internal/store"
)

type itemPoster interface {
	Post(path string, body any) (json.RawMessage, int, error)
	PostWithHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, error)
}

// isCommittedCreateConflict reports a create whose outcome cannot be safely
// replayed. A lost response or 5xx can leave the outcome unknown. A rejected
// write-token replay can establish a prior commit, but not the created keys.
func isCommittedCreateConflict(err error) bool {
	// The HTTP status may describe only the last attempt, not the earlier
	// attempt that may have committed.
	if client.IsAmbiguousWriteError(err) {
		return true
	}
	status := apiStatus(err)
	return status == http.StatusPreconditionFailed || status >= 500
}

// ambiguousCreateRefusal refuses an automatic retry of a create whose outcome
// Zotero may have committed. Top-level items have no parent whose children
// could prove the outcome, so unlike child creates this path cannot reconcile
// and must not label the request safely retryable: a blind retry mints a
// duplicate for every committed record.
func ambiguousCreateRefusal(operation, what string, cause error) error {
	spent := ""
	if !client.IsAmbiguousWriteError(cause) && apiStatus(cause) == http.StatusPreconditionFailed {
		spent = ". That includes a request it refused in full: if you find none of the item(s), re-run after 12 hours"
	}
	return fmt.Errorf("%s: refusing automatic retry of %s: %w; the request may already be committed in Zotero, so retrying could create duplicates: find the item(s) by title in Zotero and create only the missing one(s); Zotero refuses this exact request again for up to 12 hours, also after you delete them%s", operation, what, cause, spent)
}

// createBatchWriteToken derives a stable Zotero write token for one batch of
// items. The token is a pure function of the operation and the exact payload,
// so rerunning the same input replays the same token: once the first request has
// finished, Zotero answers 412 instead of committing a second copy, and the
// caller reconciles or refuses. Zotero commits each object on its own and
// stores the token only after the whole request, so the token does not make an
// automatic replay of an unanswered request safe. The batch position
// disambiguates identical payloads sent as separate batches of one larger input.
func createBatchWriteToken(operation, batchPosition string, payload any) string {
	raw, err := json.Marshal(payload)
	if err != nil {
		raw = []byte(fmt.Sprintf("%v", payload))
	}
	return writeToken(operation, batchPosition, string(raw))
}

// createItemWriteToken leaves out accessDate, the day of the run: a rerun after
// midnight is still the same request.
func createItemWriteToken(item map[string]any) string {
	if _, ok := item["accessDate"]; ok {
		item = maps.Clone(item)
		delete(item, "accessDate")
	}
	return createBatchWriteToken("item.create", "", item)
}

// connectorForCreate is the connector factory for the single-item route.
// Tests replace it with an httptest-backed client so recovery can be exercised
// without contacting the desktop connector.
var connectorForCreate = func(flags *rootFlags) (*connector.Client, error) {
	return flags.newConnector()
}

type itemCreateResult struct {
	Via     string
	WebKey  string
	WebData json.RawMessage
	Session string
	ConnKey string
	// CreatedAfter bounds post-attachment recovery of the permanent Zotero key.
	// Connector writes can remain invisible until SaveAttachment completes, so
	// import apply must be able to repeat the same title/type lookup afterwards.
	CreatedAfter time.Time
	OAPDFStatus  string
	OAPDFTitle   string
	OAPDFError   string
	// ConnectorError records that the connector reported a failure for a write
	// that nevertheless landed, so the result can say so instead of claiming a
	// clean create.
	ConnectorError string
	// FilingFailed distinguishes SaveItems-committed-but-filing-failed from a
	// true SaveItems failure. The Apply closure checks this explicitly rather
	// than inferring committed state from non-empty strings.
	FilingFailed bool
	// Target is the connector save target, and Collection the key it stands for
	// when the caller named one.
	Target     string
	Collection string
	// TargetOverride means --connector-target outranked the item's own
	// collections, so of those only Collection can have landed.
	TargetOverride bool
}

// landedChanges is the Effective of a create op (see mutation.Op): nil when the
// whole of changes landed.
func (res itemCreateResult) landedChanges(changes []mutation.Change) []mutation.Change {
	switch {
	case res.FilingFailed:
		return landedCreateChanges(changes, "")
	case res.TargetOverride:
		return landedCreateChanges(changes, res.Collection)
	}
	return nil
}

type routeCreateOptions struct {
	preserveUnresolvedConnectorWrite bool
	// target is an already resolved connector save target; when set it replaces
	// the one derived from --connector-target and the item's collections.
	target string
	// connectorOnly keeps the create on the connector route, for a run whose
	// next step only the connector can do.
	connectorOnly bool
}

// routeResolverPDFCreate creates the item of a --fetch-pdf run. Only the
// desktop resolver attaches the PDF, so any other route is refused before the
// item exists.
func routeResolverPDFCreate(ctx context.Context, flags *rootFlags, webClient itemPoster, item map[string]any, collectionRequested bool) (itemCreateResult, error) {
	via, err := flags.resolveCreateVia(ctx, collectionRequested)
	if err != nil {
		return itemCreateResult{}, err
	}
	if via != "connector" {
		return itemCreateResult{}, preconditionErr(fmt.Errorf("--fetch-pdf requires the desktop connector; use --via connector"))
	}
	return routeCreateItemViaWithOptions(ctx, flags, via, webClient, item, itemCreateSourceURI(item), collectionRequested, routeCreateOptions{connectorOnly: true})
}

// routeCreateItem creates one Zotero item via the selected route.
func routeCreateItem(ctx context.Context, flags *rootFlags, webClient itemPoster, item map[string]any, sourceURI string, collectionRequested bool) (itemCreateResult, error) {
	return routeCreateItemWithOptions(ctx, flags, webClient, item, sourceURI, collectionRequested, routeCreateOptions{})
}

func routeCreateItemWithOptions(ctx context.Context, flags *rootFlags, webClient itemPoster, item map[string]any, sourceURI string, collectionRequested bool, opt routeCreateOptions) (itemCreateResult, error) {
	via, err := flags.resolveCreateVia(ctx, collectionRequested)
	if err != nil {
		return itemCreateResult{}, err
	}
	// An explicit --via connector is refused by the command instead.
	if via == "connector" && flags.via != "connector" && connectorDropsCollections(flags, item) {
		via = "web"
	}
	if via == "connector" && flags.takeLocalRouteForTags(ctx, item) {
		c, err := flags.newClient()
		if err != nil {
			return itemCreateResult{}, err
		}
		via, webClient = localWriteVia, c
	}
	return routeCreateItemViaWithOptions(ctx, flags, via, webClient, item, sourceURI, collectionRequested, opt)
}

// singleItemCreate describes one proposed item create for the commands that
// resolve exactly one item from metadata: items new and import url/pmid/arxiv/isbn.
type singleItemCreate struct {
	// operation names the mutation, e.g. "import.pmid".
	operation string
	// key echoes the identifier the item was resolved from.
	key string
	// source labels where the metadata came from, e.g. "PubMed (12345)".
	source string
	// item is the proposed Zotero item body.
	item map[string]any
	// fetchPDF attaches an open-access PDF after the item is created.
	fetchPDF bool
}

// runSingleItemCreate previews the create by default and writes only under
// --yes, so every one-item importer shares the same gate, envelope, journal
// entry, and --max-changes accounting. Write-through mirrors the created item,
// so the incremental resync is a fallback for the one case it cannot cover: a
// create whose Zotero key never resolved.
func runSingleItemCreate(cmd *cobra.Command, flags *rootFlags, spec singleItemCreate) error {
	if flags.via == "connector" && connectorDropsCollections(flags, spec.item) {
		return usageErr(fmt.Errorf("--via connector cannot file one item into several collections; use --via web or --connector-target C<n>"))
	}
	if err := refuseUnusableConnectorTarget(cmd.Context(), flags); err != nil {
		return err
	}
	// A collection named only in the item body needs filing like --to does.
	collectionRequested := cmd.Flags().Changed("to") || connectorCollectionKeyFromItem(spec.item) != ""
	var res itemCreateResult
	var createErr error
	changes := []mutation.Change{
		{Field: "source", Add: spec.source},
		{Field: "item", Add: spec.item},
	}
	ops := []mutation.Op{{
		ID:        spec.operation,
		Key:       spec.key,
		Kind:      "item_create",
		Changes:   changes,
		Effective: func() []mutation.Change { return res.landedChanges(changes) },
		Apply: func() (string, any, error) {
			c, err := flags.newClient()
			if err != nil {
				return "failed", nil, err
			}
			if spec.fetchPDF {
				res, err = routeResolverPDFCreate(cmd.Context(), flags, c, spec.item, collectionRequested)
			} else {
				res, err = routeCreateItem(cmd.Context(), flags, c, spec.item, itemCreateSourceURI(spec.item), collectionRequested)
			}
			createErr = err
			return singleItemCreateApplyResult(res, err, spec.key)
		},
	}}
	if spec.fetchPDF {
		ops = append(ops, mutation.Op{
			ID:   spec.operation + ":resolver-pdf",
			Key:  spec.key,
			Kind: "attachment_create",
			Changes: []mutation.Change{{Field: "attachment", Add: map[string]any{
				"source":    "resolver",
				"condition": "when an open-access PDF resolver is available",
			}}},
			Apply: func() (string, any, error) {
				outcome, err := attachResolverPDF(cmd.Context(), flags, &res)
				return resolverPDFApplyResult(res, outcome, err)
			},
		})
	}

	env, runErr := runMutation(cmd.Context(), flags, spec.operation, ops)
	if errors.Is(createErr, errTrashedTarget) {
		runErr = preferApplyErr(runErr, createErr)
	}
	if res.Via == "connector" && itemCreateCommitted(res) {
		env.Warnings = append(env.Warnings, connectorTagWarning(spec.item)...)
	}
	// The real key reaches the envelope AND the journal via the reason's "key"
	// field, which mutation.Run adopts into ResultItem.Key before journalling.
	if renderErr := renderMutation(cmd, flags, env, nil); renderErr != nil {
		return renderErr
	}
	if res.Via == "connector" && createNeedsMirrorRefresh(env) {
		refreshItemsFromLocalAPI(cmd.Context(), flags)
	}
	return runErr
}

// connectorTagWarning says what became of the manual tags that a run sent
// through Zotero desktop, whose connector stores no manual tag.
func connectorTagWarning(items ...map[string]any) []string {
	for _, item := range items {
		tags, _ := item["tags"].([]any)
		for _, raw := range tags {
			tag, isObject := raw.(map[string]any)
			if _, isName := raw.(string); isName || isObject && itemTagType(tag) == 0 && stringFromMap(tag, "tag") != "" {
				return []string{"Zotero desktop stored the tags of the created items as automatic tags, or dropped them if it is set not to tag items automatically; to keep manual tags, use --via web, or run 'zotio auth local' once (Zotero 10 or later) and use --via auto or local"}
			}
		}
	}
	return nil
}

// createdItemKeyOf reports the new item's key when the write route returned a
// Zotero key. Connector session IDs are deliberately not a fallback: they are
// local correlation IDs, not keys accepted by the Zotero item endpoint. A
// connector create whose key cannot be confirmed therefore remains explicitly
// non-undoable instead of journaling a misleading target.
func createdItemKeyOf(res itemCreateResult) string {
	return res.WebKey
}

func itemCreateCommitted(res itemCreateResult) bool {
	if res.WebKey != "" || res.FilingFailed {
		return true
	}
	return res.Via == "connector" && res.ConnectorError == "" &&
		res.Session != "" && res.ConnKey != ""
}

// itemCreateAppliedReason is the reason every applied create reports, on both
// routes and from every create command. mutation.Run adopts "key" into the
// result item, which is what the journal targets and what write-through mirrors
// the new row under; "via" records which plane accepted the write. Both are
// always present and always strings -- an absent or differently-typed field
// would force an agent to branch on the route it cannot see.
func itemCreateAppliedReason(via, key string) map[string]any {
	message := fmt.Sprintf("created via %s", via)
	if key == "" {
		// The connector commits asynchronously, so a key can stay unresolved
		// for a write that certainly landed. Say so instead of implying the
		// create is undoable.
		message += " (key unconfirmed; journal undo unavailable for this item)"
	}
	return map[string]any{"via": via, "key": key, "message": message}
}

// landedCreateChanges is changes for an item that the connector did not file
// into its own collections: the filing failed, or --connector-target replaced
// them. Neither the journal nor the mirror may then name them, except filed,
// the one that the item is known to be in. Without it the item's collections
// are left out rather than emptied, because zotio does not know them.
func landedCreateChanges(changes []mutation.Change, filed string) []mutation.Change {
	landed := make([]mutation.Change, 0, len(changes))
	for _, change := range changes {
		if change.Field == "collection" {
			continue
		}
		if item, ok := change.Add.(map[string]any); ok && change.Field == "item" {
			keep := filed != "" && slices.Contains(importItemCollectionKeys(item), filed)
			item = maps.Clone(item)
			delete(item, "collections")
			if keep {
				item["collections"] = []string{filed}
			}
			change.Add = item
		}
		landed = append(landed, change)
	}
	return landed
}

// filingFailedReason is the reason of an item that the connector saved but did
// not file. reportFailedFilings makes the run incomplete on "filing_failed";
// "committed" keeps the reason, with its session, in the journal.
func filingFailedReason(key, session, target, collection string, cause error) map[string]any {
	reason := itemCreateAppliedReason("connector", key)
	reason["committed"] = true
	reason["session"] = session
	addFilingEvidence(reason, target, collection, cause)
	return reason
}

// addFilingEvidence marks the reason of a committed item as not filed into
// target. collection is the key that target stands for, "" when unknown.
// "filing_outcome" is apart from "outcome", which says whether the item exists.
func addFilingEvidence(reason map[string]any, target, collection string, cause error) {
	reason["target"] = target
	reason["filing_failed"] = true
	reason["filing_error"] = cause.Error()
	if filingUnconfirmed(cause) {
		reason["filing_outcome"] = "unknown"
	}
	if collection != "" {
		reason["collection"] = collection
	}
}

// filingUnconfirmed reports a filing request that may have landed.
func filingUnconfirmed(cause error) bool {
	return errors.Is(cause, connector.ErrOutcomeUnknown) || client.IsAmbiguousWriteError(cause)
}

// filingProblem completes "target filing ..." for a failed filing.
func filingProblem(cause error) string {
	if filingUnconfirmed(cause) {
		return fmt.Sprintf("could not be confirmed: %v; check its collections first", cause)
	}
	return fmt.Sprintf("failed: %v", cause)
}

// failedFilingKeysShown bounds the item keys that a filing warning spells out.
const failedFilingKeysShown = 10

// reportFailedFilings makes a run incomplete when the connector saved items but
// did not file them, or could not confirm it. An item keeps its own status:
// applied, or a committed conflict when it has no key or no file yet. It adds
// one warning per save session and returns the first as an error. only reports
// that nothing else failed. Call it before the envelope is recorded.
func reportFailedFilings(env *mutation.Envelope, configPath string) (first error, only bool) {
	if env.Result == nil {
		return nil, false
	}
	type filing struct {
		reason map[string]any
		count  int
		keys   []string
	}
	var filings []*filing
	var bySession map[string]*filing
	conflicts := 0
	for _, item := range env.Result.Items {
		reason, _ := item.Reason.(map[string]any)
		if reason["filing_failed"] != true {
			continue
		}
		if item.Status == "conflict" {
			conflicts++
		}
		session, _ := reason["session"].(string)
		f := bySession[session]
		if f == nil {
			f = &filing{reason: reason}
			if bySession == nil {
				bySession = make(map[string]*filing)
			}
			bySession[session] = f
			filings = append(filings, f)
		}
		f.count++
		if key := filingItemKey(reason); key != "" {
			f.keys = append(f.keys, key)
		}
	}
	for _, f := range filings {
		where := "find them by title in Zotero and move them to that destination there"
		collection, _ := f.reason["collection"].(string)
		switch {
		case len(f.keys) < f.count:
		case collection != "" && validateKeyArg("collection", collection) == nil && sanitizeForTerminal(configPath) == configPath:
			command := []commandPart{commandText("items move")}
			if f.count > failedFilingKeysShown {
				command = append(command, commandText("--keys-from FILE"))
			} else {
				for _, key := range f.keys {
					command = append(command, commandValue(key))
				}
			}
			// A connector save targets the personal library, even if the
			// environment selects a group. Preview before applying membership.
			command = append(command, commandText("--to"), commandValue(collection), commandText("--group="))
			if configPath != "" {
				command = append(command, commandText("--config"), commandValue(configPath))
			}
			where = "after Zotero syncs, preview the filing with: " + renderFollowUpCommand("", shellQuotePath, command...)
		case f.count <= failedFilingKeysShown:
			where = fmt.Sprintf("move them to that destination in Zotero (keys %s)", strings.Join(f.keys, ", "))
		default:
			where = "move them to that destination in Zotero (their keys are in result.items)"
		}
		if f.reason["file_attached"] == false {
			where += "; their files are not attached, so attach them too"
		}
		problem := "did not file them"
		if f.reason["filing_outcome"] == "unknown" {
			problem = "could not confirm that it filed them"
			where = "check their collections first; if they are missing there, " + where
		}
		err := fmt.Errorf("Zotero desktop created %d item(s) but %s into target %.96q; do not create them again; %s", f.count, problem, f.reason["target"], where)
		env.Warnings = append(env.Warnings, err.Error())
		if first == nil {
			first = err
		}
	}
	if first == nil {
		return nil, false
	}
	env.OK = false
	return first, env.Result.Summary.Failed == 0 && env.Result.Summary.Conflicts == conflicts
}

// filingItemKey is the key that files an unfiled item, or "" when the reason
// has none that items move accepts. An unrecognized PDF is itself the item.
func filingItemKey(reason map[string]any) string {
	for _, field := range []string{"key", "item_key", "attachment_key"} {
		if key, _ := reason[field].(string); key != "" {
			if validateKeyArg("item", key) != nil {
				return ""
			}
			return key
		}
	}
	return ""
}

// createNeedsMirrorRefresh reports whether an applied create left an item that
// write-through could not mirror. mirrorCreatedItem keys the mirrored row on the
// confirmed Zotero key, so an applied create whose key never resolved has
// nothing to write and only an incremental sync can surface it locally. Every
// other create is already mirrored, and refreshing would re-pull the whole items
// resource to re-learn a row the mirror already holds.
func createNeedsMirrorRefresh(env mutation.Envelope) bool {
	if env.Result == nil {
		return false
	}
	for _, item := range env.Result.Items {
		if item.Status == "applied" && item.Key == "" {
			return true
		}
	}
	return false
}

func singleItemCreateApplyResult(res itemCreateResult, err error, fallbackKey string) (string, any, error) {
	if err != nil {
		if res.FilingFailed {
			k := createdItemKeyOf(res)
			fallback := res.Session
			if fallback == "" {
				fallback = res.ConnKey
			}
			display := k
			if display == "" {
				display = fallback
			}
			if display == "" {
				display = fallbackKey
			}
			reason := filingFailedReason(k, res.Session, res.Target, res.Collection, err)
			reason["message"] = fmt.Sprintf("created item %s; target filing %s; retry filing only, do not re-create the item", display, filingProblem(err))
			return "applied", reason, nil
		}
		if res.Via == "connector" && res.Session != "" && res.ConnectorError != "" && res.WebKey == "" {
			// SaveItems errored and its outcome could not be confirmed either
			// way. Same convention as the batch connector create: a committed
			// conflict keeps the session evidence in the journal, so neither a
			// rerun nor journal undo treats the write as never having happened.
			return "conflict", map[string]any{
				"via": "connector", "committed": true,
				"outcome":         "unknown",
				"session":         res.Session,
				"connector_key":   res.ConnKey,
				"connector_error": res.ConnectorError,
				"message":         fmt.Sprintf("connector SaveItems reported an error in session %s and whether the item was created could not be confirmed: %v; inspect Zotero before retrying, do not blindly re-create", res.Session, err),
			}, err
		}
		if res.Via != "connector" && isCommittedCreateConflict(err) {
			return "conflict", map[string]any{
				"via": res.Via, "committed": true, "outcome": "unknown",
				"message": ambiguousCreateRefusal("item create", "item", err).Error(),
			}, err
		}
		return "failed", nil, err
	}
	return "applied", itemCreateAppliedReason(res.Via, createdItemKeyOf(res)), nil
}

// invalidateAfterConnectorWrite shares API cache invalidation with desktop
// writers. Call after dispatch, including unknown outcomes, because a missing
// response does not prove that Zotero left the library unchanged.
func invalidateAfterConnectorWrite(flags *rootFlags) {
	c, err := flags.newClient()
	if err == nil {
		err = c.InvalidateCacheFor("/items")
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: invalidating response cache after connector write: %v\n", err)
	}
}

// routeCreateItemVia creates one Zotero item through an already resolved route.
func routeCreateItemVia(ctx context.Context, flags *rootFlags, via string, webClient itemPoster, item map[string]any, sourceURI string, collectionRequested bool) (itemCreateResult, error) {
	return routeCreateItemViaWithOptions(ctx, flags, via, webClient, item, sourceURI, collectionRequested, routeCreateOptions{})
}

func routeCreateItemViaWithOptions(ctx context.Context, flags *rootFlags, via string, webClient itemPoster, item map[string]any, sourceURI string, collectionRequested bool, opt routeCreateOptions) (itemCreateResult, error) {
	if via == "web" || via == localWriteVia {
		if err := refuseTrashedTargets(flags, true, importItemCollectionKeys(item)...); err != nil {
			return itemCreateResult{}, err
		}
	}
	switch via {
	case "web", localWriteVia:
		if err := refuseConnectorTargetOnWebRoute(flags, via); err != nil {
			return itemCreateResult{}, err
		}
		if webClient == nil {
			return itemCreateResult{}, fmt.Errorf("missing write client")
		}
		if via == localWriteVia {
			item = connector.WithoutPlaceholderCreators([]map[string]any{item})[0]
		}
		data, _, err := postCreateBatch(webClient, "/items", []map[string]any{item}, createItemWriteToken(item))
		if err != nil {
			return itemCreateResult{Via: via}, classifyAPIError(err, flags)
		}
		var receipts batchReceipts
		if envErr := receipts.decode(data, 1); envErr != nil {
			return itemCreateResult{Via: via}, &client.AmbiguousWriteError{Method: http.MethodPost, Path: "/items", Attempts: 1, Err: envErr}
		}
		if raw := receipts.Failed["0"]; raw != nil {
			if failure := decodeBatchWriteFailure(raw); !failure.Malformed {
				return itemCreateResult{Via: via}, batchRefusal(failure.detail("0"), failure.Code)
			}
		}
		createdKey := receipts.createdKey("0")
		if createdKey == "" {
			return itemCreateResult{Via: via}, &client.AmbiguousWriteError{
				Method: http.MethodPost, Path: "/items", Attempts: 1,
				Err: fmt.Errorf("could not read created item key from /items response"),
			}
		}
		return itemCreateResult{Via: via, WebKey: createdKey, WebData: data}, nil
	case "connector":
		conn, err := connectorForCreate(flags)
		if err != nil {
			return itemCreateResult{}, err
		}
		target := opt.target
		if target == "" {
			target, err = resolveConnectorTargetForItem(ctx, flags, conn, item, collectionRequested)
		}
		if err != nil {
			if flags.via == "connector" || strings.TrimSpace(flags.connectorTarget) != "" {
				return itemCreateResult{}, err
			}
			if webClient == nil || opt.connectorOnly {
				return itemCreateResult{}, err
			}
			return routeCreateItemViaWithOptions(ctx, flags, "web", webClient, item, sourceURI, collectionRequested, opt)
		}
		// Read before the save: nothing may delay the record of a landed write.
		override := opt.target == "" && strings.TrimSpace(flags.connectorTarget) != ""
		collection := ""
		if override {
			collection = connectorTargetCollection(ctx, flags, conn, target, item)
		} else if collectionRequested {
			collection = connectorCollectionKeyFromItem(item)
		}
		sessionID, err := connector.NewID()
		if err != nil {
			return itemCreateResult{}, err
		}
		connectorKey, err := connector.NewID()
		if err != nil {
			return itemCreateResult{}, err
		}
		// The mutation plan, journal and mirror share the original item.
		item = maps.Clone(item)
		item["id"] = connectorKey
		// SaveItems requires a non-empty source URI even for metadata-only
		// creates. Prefer the item's DOI/URL when callers did not supply one;
		// connector.SaveItems supplies a valid synthetic URI only for a truly
		// source-less schema template.
		if strings.TrimSpace(sourceURI) == "" {
			sourceURI = itemCreateSourceURI(item)
		}
		// Zotero's connector can return an error AFTER having already created the
		// item (observed: HTTP 500 with the item present on the server at that
		// instant). Reporting `failed` for a write that succeeded makes a
		// retrying caller mint a duplicate on every attempt while appearing to
		// make no progress, so confirm against the library before believing it.
		mark := markConnectorSave(ctx, flags)
		createdAfter := mark.after
		defer invalidateAfterConnectorWrite(flags)
		var recovered, connectorError string
		saveErr := conn.SaveItems(ctx, sessionID, sourceURI, []map[string]any{item})
		if saveErr != nil {
			if !errors.Is(saveErr, connector.ErrCommitted) && !errors.Is(saveErr, connector.ErrOutcomeUnknown) {
				return itemCreateResult{}, saveErr
			}
			if opt.preserveUnresolvedConnectorWrite {
				return itemCreateResult{
					Via: "connector", Session: sessionID, ConnKey: connectorKey,
					CreatedAfter: createdAfter, ConnectorError: saveErr.Error(),
				}, fmt.Errorf("connector save outcome is unresolved; refusing an automatic retry: %w", saveErr)
			}
			key, matched, lookupErr := mark.confirm(ctx, flags, item)
			if lookupErr != nil {
				// The lookup never finished, so nothing proves the save did not
				// land. Reporting saveErr alone would read as a clean failure and
				// a retry would mint a duplicate; keep the session evidence and
				// refuse the retry instead.
				return itemCreateResult{
					Via: "connector", Session: sessionID, ConnKey: connectorKey,
					CreatedAfter: createdAfter, ConnectorError: saveErr.Error(),
				}, fmt.Errorf("connector save outcome is unresolved; refusing an automatic retry: %w (confirming the create failed: %s)", saveErr, lookupErr.Error())
			}
			if key == "" {
				return itemCreateResult{
					Via: "connector", Session: sessionID, ConnKey: connectorKey,
					CreatedAfter: createdAfter, ConnectorError: saveErr.Error(),
				}, fmt.Errorf("connector save outcome is unresolved (%d matching items); check the library before retrying: %w", matched, saveErr)
			}
			// The item exists, so it still needs filing below.
			recovered, connectorError = key, saveErr.Error()
		}
		if target != "" {
			if err := conn.UpdateSession(ctx, sessionID, target, nil, ""); err != nil {
				// SaveItems has already committed the item; a transaction does
				// not span the two connector calls. Returning a zero value
				// here would erase Session/ConnKey/WebKey and make the caller
				// record the whole mutation as failed, inviting a duplicating
				// retry. Recover the best-effort WebKey and return the
				// populated result alongside the filing error so the create is
				// journaled and the target failure is reported separately.
				resolved := recovered
				if resolved == "" {
					resolved, _, _ = mark.confirm(ctx, flags, item)
				}
				if opt.preserveUnresolvedConnectorWrite {
					resolved = ""
				}
				return itemCreateResult{
					Via: "connector", Session: sessionID, ConnKey: connectorKey, WebKey: resolved,
					CreatedAfter: createdAfter, ConnectorError: connectorError,
					FilingFailed: true, Target: target, Collection: collection, TargetOverride: override,
				}, err
			}
		}
		// Resolve the real Zotero key on success as well, not only when the
		// connector errored. ConnKey is the id zotio generated for the session and
		// means nothing to the API, so without this a connector create reported an
		// empty key: the journal recorded nothing actionable and `journal undo`
		// had no item to trash. The item is created asynchronously by the desktop,
		// so an unresolved lookup is reported as such rather than failing a write
		// that already succeeded.
		if recovered == "" {
			recovered, _, _ = mark.confirm(ctx, flags, item)
		}
		return itemCreateResult{
			Via: "connector", Session: sessionID, ConnKey: connectorKey, WebKey: recovered,
			CreatedAfter: createdAfter, ConnectorError: connectorError,
			Target: target, Collection: collection, TargetOverride: override,
		}, nil
	default:
		return itemCreateResult{}, fmt.Errorf("unsupported create route %q", via)
	}
}

// connectorSaveMark is what a connector create records before SaveItems, so
// that it can later tell its own item from one the library already had.
type connectorSaveMark struct {
	after time.Time
	prior map[string]bool
	// err is why the earlier items are unknown. The create still goes ahead,
	// but no key is then confirmed for it.
	err error
}

// markConnectorSave snapshots the recently added items. Call it before SaveItems.
func markConnectorSave(ctx context.Context, flags *rootFlags) connectorSaveMark {
	after := time.Now().UTC().Add(-recentItemClockSkew)
	prior, err := snapshotRecentParents(ctx, flags, after)
	return connectorSaveMark{after: after, prior: prior, err: err}
}

// confirm asks the library for the item this save created. Best-effort: an
// unresolvable answer leaves the original error in place.
//
// ctx bounds the whole poll, not only the HTTP probes. The inter-probe sleep
// used context.Background(), so a cancelled run could not shorten a wait in
// progress: on the CLI an interrupt was delayed one interval per iteration, and
// under the MCP server a cancelled command_run still held its mirrored-command
// slot for the rest of the recovery window.
func (m connectorSaveMark) confirm(ctx context.Context, flags *rootFlags, item map[string]any) (string, int, error) {
	title, _ := item["title"].(string)
	itemType, _ := item["itemType"].(string)
	if title == "" || itemType == "" {
		return "", 0, fmt.Errorf("cannot confirm connector create without title and itemType")
	}
	if m.err != nil {
		return "", 0, fmt.Errorf("cannot tell this save's item from earlier ones: reading the library before the save failed: %w", m.err)
	}
	c, err := flags.newClient()
	if err != nil {
		return "", 0, err
	}
	// Poll rather than look once. SaveItems already succeeded, so the item
	// EXISTS; a miss here means it has not surfaced in /items/top yet. A single
	// lookup therefore reports "no key" for a create that worked, and a caller
	// that treats an empty key as a failed apply can re-derive the write and
	// duplicate the item. Reported by papio, and reproduced here.
	//
	// Ambiguity is NOT retried: more than one match will not resolve itself, and
	// waiting only delays a refusal that is already correct.
	c.SetContext(ctx)
	deadline := time.Now().Add(connectorCreateRecoveryWindow)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	for {
		key, matched, err := findRecentlyAddedItemKey(c, title, itemType, m.after, m.prior)
		if err != nil || key != "" || matched > 1 || time.Now().After(deadline) {
			return key, matched, err
		}
		if err := sleepWithContext(ctx, connectorCreateRecoveryInterval); err != nil {
			return "", 0, err
		}
	}
}

// confirmAll finds the keys of every item of one save, "" where there is no
// single match. All items share one recovery window and one read per poll:
// confirming a large batch item by item would wait that window for each. Items
// of the same title and type cannot be told apart, so none of them gets a key.
func (m connectorSaveMark) confirmAll(ctx context.Context, flags *rootFlags, items []map[string]any) []string {
	keys := make([]string, len(items))
	if m.err != nil {
		return keys
	}
	c, err := flags.newClient()
	if err != nil {
		return keys
	}
	c.SetContext(ctx)
	type identity struct{ title, itemType string }
	identify := func(title, itemType string) identity {
		return identity{strings.ToLower(storedFieldText(title)), itemType}
	}
	waiting := make(map[identity]int, len(items)) // index of the one item with this identity
	twins := make(map[identity]bool)
	for i, item := range items {
		title, _ := item["title"].(string)
		itemType, _ := item["itemType"].(string)
		id := identify(title, itemType)
		if id.title == "" || itemType == "" || twins[id] {
			continue
		}
		if _, seen := waiting[id]; seen {
			delete(waiting, id)
			twins[id] = true
			continue
		}
		waiting[id] = i
	}
	deadline := time.Now().Add(connectorCreateRecoveryWindow)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	for len(waiting) > 0 {
		// One failed read is no answer; the next poll asks again.
		recent, _ := recentTopItemsSince(c, m.after)
		found := make(map[identity][]string)
		for _, item := range recent {
			// An item added between two page reads moves a row to the next
			// page, so one key can be listed twice.
			id := identify(item.title, item.itemType)
			if !m.prior[item.key] && !slices.Contains(found[id], item.key) {
				found[id] = append(found[id], item.key)
			}
		}
		for id, i := range waiting {
			if len(found[id]) == 1 {
				keys[i] = found[id][0]
			}
			if len(found[id]) > 0 {
				delete(waiting, id)
			}
		}
		if len(waiting) == 0 || time.Now().After(deadline) || sleepWithContext(ctx, connectorCreateRecoveryInterval) != nil {
			break
		}
	}
	return keys
}

// connectorCreateRecoveryWindow bounds the wait for a connector-created item to
// surface on the plane this process reads. The desktop commits immediately, but
// the item still has to appear in /items/top.
var connectorCreateRecoveryWindow = 30 * time.Second

// connectorCreateRecoveryInterval paces that wait. Both are vars so tests can
// exercise the loop without spending real seconds in it.
var connectorCreateRecoveryInterval = 2 * time.Second

type resolverPDFOutcome string

const (
	resolverPDFNoOp    resolverPDFOutcome = "no_op"
	resolverPDFApplied resolverPDFOutcome = "applied"
)

// attachResolverPDF distinguishes normal resolver absence from operational
// failure. The parent item already exists on every call.
func attachResolverPDF(ctx context.Context, flags *rootFlags, res *itemCreateResult) (resolverPDFOutcome, error) {
	fail := func(err error) (resolverPDFOutcome, error) {
		if res != nil {
			res.OAPDFStatus = "error"
			res.OAPDFError = err.Error()
		}
		return "", err
	}
	if res == nil {
		return fail(fmt.Errorf("cannot attach a resolver PDF without a committed parent result"))
	}
	if res.Via != "connector" {
		return fail(preconditionErr(fmt.Errorf("--fetch-pdf requires the desktop connector; use --via connector")))
	}
	if res.Session == "" || res.ConnKey == "" {
		return fail(fmt.Errorf("committed connector parent is missing its save-session identity"))
	}
	conn, err := flags.newConnector()
	if err != nil {
		return fail(fmt.Errorf("initializing the connector PDF resolver: %w", err))
	}
	ok, err := conn.HasAttachmentResolvers(ctx, res.Session, res.ConnKey)
	if err != nil {
		return fail(fmt.Errorf("checking connector PDF resolvers: %w", err))
	}
	if !ok {
		res.OAPDFStatus = "none"
		return resolverPDFNoOp, nil
	}
	defer invalidateAfterConnectorWrite(flags)
	title, err := conn.SaveAttachmentFromResolver(ctx, res.Session, res.ConnKey)
	if err != nil {
		return fail(fmt.Errorf("saving the resolver PDF: %w", err))
	}
	res.OAPDFStatus = "attached"
	res.OAPDFTitle = title
	return resolverPDFApplied, nil
}

func resolverPDFApplyResult(res itemCreateResult, outcome resolverPDFOutcome, err error) (string, any, error) {
	committed := itemCreateCommitted(res)
	detail := map[string]any{
		"status":        res.OAPDFStatus,
		"title":         res.OAPDFTitle,
		"error":         res.OAPDFError,
		"via":           res.Via,
		"session":       res.Session,
		"connector_key": res.ConnKey,
		"committed":     committed,
	}
	if res.WebKey != "" {
		detail["key"] = res.WebKey
		detail["parent_key"] = res.WebKey
	}
	if err != nil {
		if committed {
			detail["message"] = fmt.Sprintf(
				"parent item committed, but the requested resolver PDF failed: %v; do not recreate the parent",
				err,
			)
		} else {
			detail["message"] = fmt.Sprintf(
				"parent item was not confirmed, and the requested resolver PDF failed: %v; inspect Zotero before retrying",
				err,
			)
		}
		return "failed", detail, err
	}
	return string(outcome), detail, nil
}

// doiResolverURL is a DOI's resolver URL. The DOI is escaped as a URL path,
// since a DOI may contain '#', '?' or '%' ("10.1000/456#789"), which a bare
// concatenation would turn into a fragment or query and cut the DOI short.
func doiResolverURL(doi string) string {
	return "https://doi.org/" + strings.ReplaceAll(url.PathEscape(doi), "%2F", "/")
}

func itemCreateSourceURI(item map[string]any) string {
	if doi, ok := item["DOI"].(string); ok {
		if doi = strings.TrimSpace(doi); doi != "" {
			return doiResolverURL(doi)
		}
	}
	if urlValue, ok := item["url"].(string); ok {
		return strings.TrimSpace(urlValue)
	}
	return ""
}

func importEntrySourceURL(entry importManifestEntry, item map[string]any) string {
	if strings.EqualFold(strings.TrimSpace(entry.IdentifierType), "doi") {
		if id := normalizeDOI(entry.Identifier); id != "" {
			return doiResolverURL(id)
		}
	}
	return itemCreateSourceURI(item)
}

// refreshItemsFromLocalAPI performs a best-effort incremental sync of the whole
// items resource. It is the FALLBACK reconcile for a connector write, not the
// primary one: mirrorCreatedItem (write_through.go) writes the created row
// directly and needs no network call, so this runs only when the create's Zotero
// key never resolved and there is nothing to key a mirrored row on. The desktop
// commits asynchronously, so the item may not have surfaced on the read plane
// either — hence best-effort, with every failure reported as a warning.
func refreshItemsFromLocalAPI(ctx context.Context, flags *rootFlags) {
	c, err := flags.newClient()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: store refresh skipped: %v\n", err)
		return
	}
	c.NoCache = true
	dbPath, err := defaultDBPath("zotio")
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: store refresh skipped: %v\n", err)
		return
	}
	db, err := store.OpenWithContext(ctx, dbPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: store refresh skipped: %v\n", err)
		return
	}
	defer db.Close()
	oldHumanFriendly := humanFriendly
	humanFriendly = true
	defer func() { humanFriendly = oldHumanFriendly }()
	res := syncResource(ctx, c, db, "items", 0, false, 1000, false)
	if res.Err != nil {
		fmt.Fprintf(os.Stderr, "warning: store refresh skipped: %v\n", res.Err)
	} else if res.Warn != nil {
		fmt.Fprintf(os.Stderr, "warning: store refresh warning: %v\n", res.Warn)
	}
	if res.Incomplete != "" {
		fmt.Fprintf(os.Stderr, "warning: store refresh incomplete: %s\n", sanitizeErrorForTerminal(res.Incomplete))
	}
}
