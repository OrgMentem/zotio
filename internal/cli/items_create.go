// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	// Direct batch creates can route through the desktop connector.
	"zotio/internal/client"
	"zotio/internal/connector"
	"zotio/internal/mutation"
)

const itemsCreateKeyedWebNotice = "Using the Web API because the input carries client keys that the desktop connector cannot honor."

func newItemsCreateCmd(flags *rootFlags) *cobra.Command {
	var bodyItems string
	var stdinBody bool

	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create one or more items",
		Long: `Create one or more items from JSON supplied with --items or --stdin.

The Web API route sends more than 50 items in requests of up to 50 items each.
An item may supply its own Zotero key on the Web API route.
Requests keep input order and separate items with keys from items without keys.
Each switch between keyed and unkeyed items starts a request, so group keyed items together in large inputs.
For a Zotero API object, this command uses the data object and requires any outer key to match data.key.
Before creating items from an export, remove version fields from the data objects; only keyed items may specify numeric zero.

Zotero stores the tags of an item saved through the desktop connector as
automatic tags, and drops them when it is set not to tag items automatically.
Run 'zotio auth local' once to keep manual tags: items that carry them then go
through the Zotero 10 local API instead, as with --via local. --via web keeps
them too.

This command shares one connector session across the invocation when routed
through --via connector; the Zotero desktop surfaces its own progress UI and
zotio cannot dismiss it — no connector endpoint closes or completes a save
session. Observed 2026-08-22: roughly 78 consecutive one-per-item
invocations left Zotero unresponsive with progress windows accumulating; no
proven mechanism has been established. Prefer one invocation with many items:
import file --via connector and this command share one session, and so does
import apply --attach-mode stored for the connector-bound creates that file
into the run's destination. import apply opens a session per manifest entry
only for an entry that names its own collection (when no --connector-target
is set) and for every create when --attach-mode is not stored. --rate-limit
governs only Web API requests and does not pace connector calls.`,
		Example:     "  zotio items create --items '[{\"itemType\":\"journalArticle\",\"title\":\"A title\"}]'",
		Annotations: map[string]string{"zotio:endpoint": "items.create", "zotio:method": "POST", "zotio:path": "/items"},
		RunE: func(cmd *cobra.Command, args []string) error {
			const path = "/items"
			body, keyed, err := itemsCreateBody(cmd, bodyItems, stdinBody)
			if err != nil {
				return err
			}
			if keyed && flags.via == "connector" {
				return usageErr(fmt.Errorf("the desktop connector cannot honor client item keys; use --via web"))
			}
			if err := refuseConnectorUnsavable(flags, body); err != nil {
				return err
			}
			if _, err := itemsCreateConnectorBatch(flags, flags.via, body); err != nil {
				return err
			}
			keyedAuto := keyed && (flags.via == "" || flags.via == "auto")
			connectorBypassed := false
			render := func(env mutation.Envelope, err error) error {
				if connectorBypassed {
					env.Warnings = append(env.Warnings, itemsCreateKeyedWebNotice)
				}
				return renderMutationResult(cmd, flags, env, err, nil)
			}
			// One op per item, always. CheckGates counts operations, not the
			// Changes inside them, so a single batched Op (one Op, N Changes)
			// would charge an N-item array as 1 against --max-changes. These
			// same ops carry the real write's per-item Apply closures below, on
			// either route, so the previewed count, the gate's count and the
			// journaled count are always the same N.
			ops := itemsCreatePreflightOps(body)
			gated := mutation.CheckGates(mutationOptions(flags), ops) != nil
			if !gated && !keyedAuto { // keyed items go to the Web API, which checks them
				if err := refuseUnknownItemFields(cmd.Context(), flags, body); err != nil {
					return err
				}
			}
			// A connector target means nothing to the Web API, so a web route
			// would file the items elsewhere and still exit 0.
			var route createRoute
			if strings.TrimSpace(flags.connectorTarget) != "" && !gated {
				reason := "the input carries client keys that the desktop connector cannot honor"
				if !keyedAuto {
					route, err = flags.resolveCreateRoute(cmd.Context(), false)
					if err != nil {
						return err
					}
					reason = ""
					if route.via == "web" {
						switch route.cause {
						case webRouteCauseExplicitWeb:
							reason = "--via web was given"
						case webRouteCauseGroup:
							reason = "the target is a group library"
						case webRouteCauseConnectorUnavailable:
							reason = route.detail
						default:
							reason = "the configured base URL is not a local Zotero API"
						}
					}
				}
				if reason != "" {
					return usageErr(fmt.Errorf("--connector-target needs the desktop connector, but this create goes through the Web API (%s); start Zotero desktop, or remove --connector-target and set \"collections\" on each item", reason))
				}
			}
			var c *client.Client
			if keyedAuto && !gated {
				c, err = flags.newClient()
				if err != nil {
					return err
				}
				if c.Config.AuthHeader() == "" {
					return preconditionErr(fmt.Errorf("the input carries client keys that the desktop connector cannot honor; set ZOTERO_API_KEY or remove the key fields: %w", errMissingWriteKey))
				}
				if flags.group == "" && isLocalZoteroAPI(c.Config.BaseURL) && !itemsCreateHasCollections(body) {
					otherwise, routeErr := flags.resolveCreateVia(cmd.Context(), false)
					connectorBypassed = routeErr == nil && otherwise == "connector"
				}
			}
			if gated || !resolveMutationMode(flags).Apply {
				env, runErr := runMutation(cmd.Context(), flags, "items.create", ops)
				return render(env, runErr)
			}
			via := "web"
			if route.via != "" {
				via = route.via
			} else if !keyedAuto {
				via, err = flags.resolveCreateVia(cmd.Context(), false)
				if err != nil {
					return err
				}
			}
			connectorItems, err := itemsCreateConnectorBatch(flags, via, body)
			if err != nil {
				return err
			}
			if connectorItems != nil && flags.takeLocalRouteForTags(cmd.Context(), connectorItems...) {
				connectorItems = nil
			}
			var batch itemsCreateBatch
			var opts []func(*mutation.Options)
			if connectorItems != nil {
				batch.attachConnector(cmd.Context(), flags, ops, connectorItems)
				// Preserve the connector route's one-session policy.
				opts = append(opts, func(o *mutation.Options) { o.ContinueOnError = true })
			} else {
				// Only the Web route needs an API client, and only it needs a
				// key: the connector writes to the desktop over localhost.
				if c == nil {
					c, err = flags.newClient()
					if err != nil {
						return err
					}
				}
				if err := refuseTrashedParents(c, flags, body); err != nil {
					return err
				}
				var targets []string
				for _, item := range body {
					for _, key := range importItemCollectionKeys(item) {
						if !slices.Contains(targets, key) {
							targets = append(targets, key)
						}
					}
				}
				if err := refuseTrashedTargets(flags, true, targets...); err != nil {
					return err
				}
				c.OnRateLimitRetry = func() { batch.rateLimited = true }
				if flags.localWrites {
					body = connector.WithoutPlaceholderCreators(body)
				}
				batch.attachWeb(flags, c, path, body, ops)
			}
			env, runErr := runMutation(cmd.Context(), flags, "items.create", ops, opts...)
			if connectorItems != nil && env.Result != nil && env.Result.Summary.Applied > 0 {
				env.Warnings = append(env.Warnings, connectorTagWarning(connectorItems...)...)
			}
			if connectorItems != nil && createNeedsMirrorRefresh(env) {
				refreshItemsFromLocalAPI(cmd.Context(), flags)
			}
			if (batch.err != nil || batch.unknownErr != nil) && !isJournalBarrier(runErr) {
				switch {
				case connectorItems != nil && ExitCode(runErr) == 13:
					runErr = degradedErr(batch.err)
				case connectorItems != nil:
					runErr = batch.err
				case batch.unknownErr != nil && ExitCode(runErr) == 13:
					runErr = degradedErr(batch.unknownErr)
				case batch.unknownErr != nil:
					runErr = batch.unknownErr
				case ExitCode(runErr) == 13:
					// Keep the engine's partial exit code, with the cause.
					runErr = degradedErr(batch.err)
				case env.Result.Summary.Applied == 0 && batch.transportErr != nil:
					runErr = &cliError{code: ExitCode(runErr), err: batch.transportErr}
				case ExitCode(runErr) == 1:
					runErr = batch.err
				}
			}
			return render(env, runErr)
		},
	}
	cmd.Flags().StringVar(&bodyItems, "items", "", "Array of item objects to create, or a single item object (sent as a one-element array; use item-types and item-type-fields for schema)")
	cmd.Flags().BoolVar(&stdinBody, "stdin", false, "Read request body as JSON from stdin (array or single object, as --items)")

	return cmd
}

// readStdinUTF8 reads a JSON request body from the command's input. The JSON
// decoder turns bytes in another encoding into replacement characters, which
// would then be stored in the library.
func readStdinUTF8(cmd *cobra.Command) ([]byte, error) {
	data, err := readAllContext(commandContext(cmd), cmd.InOrStdin())
	if err != nil {
		return nil, fmt.Errorf("reading stdin: %w", err)
	}
	if !utf8.Valid(data) {
		return nil, usageErr(fmt.Errorf("stdin is not valid UTF-8; convert it to UTF-8 and try again"))
	}
	return data, nil
}

// itemsCreateBody reads and validates the input before routing or planning.
// Zotero's POST /items requires an array, even for a single item.
func itemsCreateBody(cmd *cobra.Command, bodyItems string, stdinBody bool) ([]map[string]any, bool, error) {
	if stdinBody && cmd.Flags().Changed("items") {
		return nil, false, usageErr(fmt.Errorf("--stdin supplies the whole request body; remove --items"))
	}
	var source string
	var input io.Reader
	switch {
	case stdinBody:
		// cmd.InOrStdin(), not os.Stdin: under a stdio MCP server os.Stdin IS
		// the JSON-RPC transport, so a model-issued --stdin would consume the
		// protocol stream and hang the session.
		data, err := readStdinUTF8(cmd)
		if err != nil {
			return nil, false, err
		}
		source, input = "stdin", bytes.NewReader(data)
	case bodyItems != "":
		if !utf8.ValidString(bodyItems) {
			return nil, false, usageErr(fmt.Errorf("--items is not valid UTF-8"))
		}
		source, input = "--items", strings.NewReader(bodyItems)
	default:
		return nil, false, usageErr(fmt.Errorf("items create requires --items or --stdin"))
	}
	decoder := json.NewDecoder(input)
	decoder.UseNumber()
	var body any
	if err := decoder.Decode(&body); err != nil {
		return nil, false, usageErr(fmt.Errorf("parsing %s JSON: %w", source, err))
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, false, usageErr(fmt.Errorf("expected one JSON value on %s", source))
	}
	var rawItems []any
	switch value := body.(type) {
	case map[string]any:
		rawItems = []any{value}
	case []any:
		rawItems = value
	default:
		return nil, false, usageErr(fmt.Errorf("items create requires a JSON object or an array of item objects"))
	}
	if len(rawItems) == 0 {
		return nil, false, usageErr(fmt.Errorf("items create: nothing to create in an empty array"))
	}
	items := make([]map[string]any, len(rawItems))
	keyed := false
	for i, raw := range rawItems {
		item, ok := raw.(map[string]any)
		if !ok {
			return nil, false, usageErr(fmt.Errorf("index %d: expected an item object", i))
		}
		item, hasKey, err := prepareItemsCreateObject(i, item)
		if err != nil {
			return nil, false, err
		}
		// The version check needs exact numbers. The remaining fields keep
		// the float64 encoding used by 0.34.0, including for write tokens.
		if err := useItemsCreateLegacyNumbers(item); err != nil {
			key, _ := item["key"].(string)
			return nil, false, usageErr(fmt.Errorf("%s: %w", itemsCreatePosition(i, key), err))
		}
		items[i] = item
		keyed = keyed || hasKey
	}
	return items, keyed, nil
}

// itemsCreateConnectorBatch reports the items a desktop-connector batch would
// save, or nil when this create has to go through the Web API. A connector save
// session has exactly one target, so per-item collection arrays cannot be
// honoured on that route; an explicit --via connector says so rather than
// silently dropping them, and an automatic route falls back to the Web API.
func itemsCreateConnectorBatch(flags *rootFlags, via string, items []map[string]any) ([]map[string]any, error) {
	if via != "connector" {
		return nil, nil
	}
	if itemsCreateHasCollections(items) && strings.TrimSpace(flags.connectorTarget) == "" {
		if flags.via == "connector" {
			return nil, usageErr(fmt.Errorf("--via connector cannot honor per-item collections in items create; use --via web or --connector-target C<n>"))
		}
		return nil, nil
	}
	if _, reason := connectorUnsavable(items); reason != "" {
		return nil, nil
	}
	return items, nil
}

// refuseTrashedParents refuses children of an item in the trash: they would be
// out of sight, and gone with it when the trash is emptied. A parent that the
// same input creates is not looked up; one that is missing is the server's to
// refuse.
func refuseTrashedParents(c *client.Client, flags *rootFlags, items []map[string]any) error {
	known := make(map[string]bool)
	for _, item := range items {
		if key, _ := item["key"].(string); key != "" {
			known[key] = true
		}
	}
	var parents []string
	for _, item := range items {
		if parent, _ := item["parentItem"].(string); parent != "" && !known[parent] {
			known[parent] = true
			parents = append(parents, parent)
		}
	}
	for chunk := range slices.Chunk(parents, zoteroBatchWriteMax) {
		rows, err := readUndoBatchItems(c, chunk)
		if err != nil {
			return classifyAPIError(err, flags)
		}
		for _, parent := range chunk {
			if row, found := rows[parent]; found && row.state.trashed() {
				return trashedParentErr(flags, parent)
			}
		}
	}
	return nil
}

// refuseConnectorUnsavable refuses an item the connector cannot save when the
// caller asked for the connector, by --via or by a save target the Web API does
// not have. Other runs take the Web route instead.
func refuseConnectorUnsavable(flags *rootFlags, items []map[string]any) error {
	if flags.via != "connector" && (flags.via == "web" || strings.TrimSpace(flags.connectorTarget) == "") {
		return nil
	}
	index, reason := connectorUnsavable(items)
	if reason == "" {
		return nil
	}
	return usageErr(fmt.Errorf("%s: the desktop connector cannot save %s; use --via web without --connector-target", itemsCreatePosition(index, ""), reason))
}

// connectorUnsavable finds the first item that Zotero's connector would accept
// and then store differently: it ignores parentItem and relations, and skips an
// attachment it cannot download.
func connectorUnsavable(items []map[string]any) (int, string) {
	for i, item := range items {
		if parent, _ := item["parentItem"].(string); parent != "" {
			return i, "a child item under its parent"
		}
		if relations, _ := item["relations"].(map[string]any); len(relations) > 0 {
			return i, "an item's relations"
		}
		switch item["itemType"] {
		case "attachment", "annotation":
			return i, fmt.Sprintf("an item of type %v", item["itemType"])
		}
	}
	return 0, ""
}

// itemsCreateBatch retains the first diagnostic of each kind. Unknown outcomes
// take precedence over definitive rejections because a blind retry can duplicate
// a write that landed.
type itemsCreateBatch struct {
	err          error
	transportErr error
	unknownErr   error
	rateLimited  bool // set by the request's definitive-429 observer
}

type itemsCreateWebPoster interface {
	PostWithHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, error)
	PostVersionedObjects(path string, body any) (json.RawMessage, int, error)
}

// Preserve input order, including a keyed parent followed by its unkeyed child.
// End the current chunk at the API limit or when the key class changes.
func (b *itemsCreateBatch) attachWeb(flags *rootFlags, c itemsCreateWebPoster, path string, items []map[string]any, ops []mutation.Op) {
	unkeyedChunks := 0
	for start := 0; start < len(items); {
		_, keyed := items[start]["key"]
		end := start + 1
		for end < min(start+zoteroBatchWriteMax, len(items)) {
			if _, nextKeyed := items[end]["key"]; nextKeyed != keyed {
				break
			}
			end++
		}
		position := ""
		if !keyed {
			if unkeyedChunks != 0 {
				position = strconv.Itoa(start)
			}
			unkeyedChunks++
		}
		b.attachWebChunk(flags, c, path, items[start:end], ops[start:end], start, keyed, position)
		start = end
	}
}

// Each chunk dispatches on its first Apply and shares only its own outcomes.
func (b *itemsCreateBatch) attachWebChunk(flags *rootFlags, c itemsCreateWebPoster, path string, body []map[string]any, ops []mutation.Op, start int, keyed bool, position string) {
	var (
		executed   bool
		dispatched bool
		transport  error // Zotero did not accept the POST
		unknown    error // the POST or its response leaves the outcome unproven
		failed     map[string]batchWriteFailure
		unchanged  map[string]json.RawMessage
		keys       map[string]string
	)
	via := "web"
	if flags.localWrites {
		via = localWriteVia
	}
	chunkLocation := func() string {
		return fmt.Sprintf("input indexes %d-%d (zero-based)", start, start+len(body)-1)
	}
	existingKeyConflict := func(index string, key string) bool {
		_, exists := unchanged[index]
		return key != "" && (exists || failed[index].Code == http.StatusPreconditionFailed)
	}
	conflictMessage := func(i int, key string) string {
		return fmt.Sprintf("%s: an item with this key already exists; Zotero did not modify it", itemsCreatePosition(start+i, key))
	}
	unknownRefusal := func(location string, cause error) error {
		if keyed {
			return fmt.Errorf("items create, %s: the write outcome is unknown: %w; check the client keys in Zotero before retrying", location, cause)
		}
		return ambiguousCreateRefusal("items create", location, cause)
	}
	post := func() error {
		var data json.RawMessage
		var status int
		var postErr error
		b.rateLimited = false
		if keyed {
			data, status, postErr = c.PostVersionedObjects(path, body)
		} else {
			token := createBatchWriteToken("zotio.items.create", position, body)
			data, status, postErr = postCreateBatch(c, path, body, token)
		}
		dispatched = status != 0 || client.IsAmbiguousWriteError(postErr) || b.rateLimited
		if postErr != nil {
			if isCommittedCreateConflict(postErr) {
				cause := redactedAPIError(postErr, postErr.Error(), liveSecrets(flags), "")
				unknown = unknownRefusal(chunkLocation(), cause)
				return unknown
			}
			switch {
			case status == http.StatusTooManyRequests:
				transport = rateLimitErr(redactedAPIError(postErr, postErr.Error(), liveSecrets(flags), ""))
			case b.rateLimited:
				cause := redactedAPIError(postErr, postErr.Error(), liveSecrets(flags), "")
				transport = rateLimitErr(fmt.Errorf("HTTP 429: Zotero refused the request; retry failed: %w", cause))
			default:
				transport = classifyAPIError(postErr, flags)
			}
			diagnostic := fmt.Errorf("items create, %s: %w", chunkLocation(), transport)
			if b.transportErr == nil {
				b.transportErr = diagnostic
			}
			return diagnostic
		}
		// A 2xx without the batch envelope proves nothing: it may be a proxy
		// error page, a singleton object, or truncated JSON. Decoding only Failed
		// would read all of those as zero failures and report the whole batch
		// applied, so the envelope must be verified first.
		var receipts batchReceipts
		if envErr := receipts.decode(data, len(ops)); envErr != nil {
			unknown = fmt.Errorf("items create: %w; the outcome of the %d item(s) in that request is unknown (%s)", envErr, len(ops), chunkLocation())
			return unknown
		}
		if len(receipts.Failed) > 0 {
			failed = make(map[string]batchWriteFailure, len(receipts.Failed))
			for index, raw := range receipts.Failed {
				failed[index] = decodeBatchWriteFailure(raw)
			}
		}
		unchanged = receipts.Unchanged
		keys = receipts.createdKeys()
		if len(failed) == 0 && len(unchanged) == 0 {
			return nil
		}
		var details []string
		for i, item := range body {
			index := strconv.Itoa(i)
			key, _ := item["key"].(string)
			if existingKeyConflict(index, key) {
				details = append(details, conflictMessage(i, key))
			} else if failure, ok := failed[index]; ok {
				details = append(details, failure.detail(itemsCreateIndex(start+i, key)))
			}
		}
		if len(details) == 0 {
			return nil
		}
		return fmt.Errorf("items create: batch write failed: %s", strings.Join(details, "; "))
	}
	for i := range ops {
		// A stop drains the outcomes of this chunk, not the next one.
		ops[i].Dispatched = func() bool { return dispatched }
		ops[i].Apply = func() (string, any, error) {
			if !executed {
				executed = true
				if err := post(); err != nil && b.err == nil {
					b.err = err
				}
			}
			clientKey, _ := body[i]["key"].(string)
			location := itemsCreatePosition(start+i, clientKey)
			reportUnknown := func(err error) (string, any, error) {
				if b.unknownErr == nil {
					b.unknownErr = err
				}
				return "conflict", itemsCreateUnknownReason(via, location+": "+err.Error(), clientKey), err
			}
			if transport != nil {
				return "failed", itemsCreateFailureReason(via, location+": "+transport.Error(), clientKey), transport
			}
			if unknown != nil {
				return reportUnknown(unknown)
			}
			index := strconv.Itoa(i)
			if clientKey != "" {
				if key := failed[index].Key; key != "" && key != clientKey {
					return reportUnknown(unknownRefusal(location, fmt.Errorf("the API reported a failure for a different key %q", key)))
				}
				if raw := unchanged[index]; raw != nil && !snapshotReceiptKeyMatches(raw, clientKey, false) {
					return reportUnknown(unknownRefusal(location, fmt.Errorf("the unchanged receipt did not confirm the requested key")))
				}
			}
			if existingKeyConflict(index, clientKey) {
				return "conflict", map[string]any{"via": via, "key": clientKey, "message": conflictMessage(i, clientKey)}, nil
			}
			if failure, ok := failed[index]; ok {
				detail := failure.detail(itemsCreateIndex(start+i, clientKey))
				if failure.Malformed {
					return reportUnknown(unknownRefusal("item at "+location, fmt.Errorf("batch response carried a malformed failure entry, so its outcome is unknown")))
				}
				return "failed", itemsCreateFailureReason(via, detail, clientKey), batchRefusal("items create: batch write failed: "+detail, failure.Code)
			}
			key := keys[index]
			if key == "" {
				return reportUnknown(unknownRefusal(location, fmt.Errorf("could not read created item key from /items response")))
			}
			if clientKey != "" && key != clientKey {
				return reportUnknown(unknownRefusal(location, fmt.Errorf("the API reported a different key %q", key)))
			}
			reason := map[string]any{"via": via, "key": key, "message": location + ": created via " + via}
			return "applied", reason, nil
		}
	}
}

func itemsCreateFailureReason(via, message, key string) any {
	if key == "" {
		return message
	}
	return map[string]any{"via": via, "key": key, "message": message}
}

func itemsCreateUnknownReason(via, message, key string) map[string]any {
	return map[string]any{"via": via, "key": key, "committed": true, "outcome": "unknown", "message": message}
}

// itemsCreateIndex supplies the position text for batchWriteFailure.detail.
func itemsCreateIndex(index int, key string) string {
	if key == "" {
		return strconv.Itoa(index)
	}
	return fmt.Sprintf("%d (key %q)", index, key)
}

func itemsCreatePosition(index int, key string) string {
	return "index " + itemsCreateIndex(index, key)
}

// attachConnector routes the batch through one desktop save session. Zotero
// surfaces its own progress UI per session and no connector endpoint closes one,
// so the whole batch shares a single session (see this command's help text).
//
// ops and items are index-aligned: itemsCreateConnectorBatch returns items only
// for a body that itemsCreatePreflightOps splits into one op per object. The
// bounds check below keeps a future divergence from panicking after SaveItems
// has already committed, which would lose the envelope and the journal entry
// for a write that landed.
func (b *itemsCreateBatch) attachConnector(ctx context.Context, flags *rootFlags, ops []mutation.Op, items []map[string]any) {
	var (
		target    string
		targetKey string // the collection that target stands for, if an item names it
		filed     string // targetKey, once the session is filed into it
		executed  bool
		sent      bool // SaveItems was called: from here the items may exist whatever it answers
		saveErr   error
		saveCause error // SaveItems reported an error of unknown outcome; per-item reconciliation below decides
		filingErr error
		sessionID string
		keys      []string
	)
	explicitTarget := strings.TrimSpace(flags.connectorTarget) != ""
	save := func() {
		if executed {
			return
		}
		executed = true
		fail := func(err error) {
			saveErr = err
			b.err = err
		}
		conn, err := flags.newConnector()
		if err != nil {
			fail(err)
			return
		}
		// Zotero reports an unknown target only after it has created the items,
		// and a session without one files into whatever library is selected.
		if target, err = resolveConnectorTargetForItem(ctx, flags, conn, nil, false); err != nil {
			fail(err)
			return
		}
		if explicitTarget {
			targetKey = connectorTargetCollection(ctx, flags, conn, target, items...)
		}
		if sessionID, err = connector.NewID(); err != nil {
			fail(err)
			return
		}
		// connector.SaveItems requires a unique connector-local "id" on every
		// item. It is a save-session correlation id, not a Zotero field, so it
		// travels on a copy: the caller's map is the op's recorded change, which
		// the journal stores and write-through mirrors, and neither may carry it.
		payload := make([]map[string]any, len(items))
		for i, item := range items {
			connectorKey, err := connector.NewID()
			if err != nil {
				fail(err)
				return
			}
			copied := make(map[string]any, len(item)+1)
			for field, value := range item {
				copied[field] = value
			}
			copied["id"] = connectorKey
			payload[i] = copied
		}
		flags.allowConnectorTime(conn, len(items))
		mark := markConnectorSave(ctx, flags)
		sent = true
		defer invalidateAfterConnectorWrite(flags)
		if err := conn.SaveItems(ctx, sessionID, "", payload); err != nil {
			// A refused dial or a 4xx wrote nothing, so a same-title item
			// in the library is not this save's result.
			if !errors.Is(err, connector.ErrCommitted) && !errors.Is(err, connector.ErrOutcomeUnknown) {
				fail(err)
				return
			}
			// Zotero's connector can return an error AFTER having already
			// created the items (observed: HTTP 500 with the item present at
			// that instant; see routeCreateItemViaWithOptions). Marking the
			// whole batch failed would lose the committed identities and
			// invite a duplicating re-create, so reconcile each item against
			// the library first: recovered keys stay applied, the rest report
			// an unknown outcome the operator must inspect before retrying.
			keys = mark.confirmAll(ctx, flags, items)
			saveCause = err
			if !itemsCreateAllRecovered(keys) {
				b.err = connectorSaveAmbiguityError(sessionID, keys, err)
				return
			}
			if target != "" {
				if filingErr = conn.UpdateSession(ctx, sessionID, target, nil, ""); filingErr != nil {
					b.err = connectorFilingError(len(items), sessionID, target, keys, filingErr)
				} else {
					filed = targetKey
				}
			}
			return
		}
		// Zotero's connector can succeed at SaveItems and then fail at the
		// follow-up UpdateSession target filing; there is no transaction across
		// the two calls. Treating that as a total failure would invite a
		// duplicating retry, so the items stay applied and the filing error is
		// reported separately.
		if target != "" {
			if filingErr = conn.UpdateSession(ctx, sessionID, target, nil, ""); filingErr == nil {
				filed = targetKey
			}
		}
		// Resolve the real Zotero key per item. The connector's own id means
		// nothing to the API, so without this the journal records nothing
		// actionable, `journal undo` has no item to trash, and write-through has
		// no key to mirror the row under.
		keys = mark.confirmAll(ctx, flags, items)
		if filingErr != nil {
			b.err = connectorFilingError(len(items), sessionID, target, keys, filingErr)
		}
	}
	for i := range ops {
		index := i
		// Once SaveItems has been called the whole batch may exist, so every
		// member reports its real outcome even when a failure limit or
		// cancellation stops the engine; a failure before the call sent
		// nothing and stays not_attempted.
		ops[i].Dispatched = func() bool { return sent }
		changes := ops[i].Changes
		ops[i].Effective = func() []mutation.Change {
			// Without a target no item of the batch names a collection.
			return itemCreateResult{FilingFailed: filingErr != nil, Collection: filed, TargetOverride: explicitTarget}.landedChanges(changes)
		}
		ops[i].Apply = func() (string, any, error) {
			save()
			if saveErr != nil {
				return "failed", nil, saveErr
			}
			key := ""
			if index < len(keys) {
				key = keys[index]
			}
			// SaveItems errored but the write may already have committed: the
			// item was found in the library, so it exists and stays applied
			// with its recovered key. Anything else is an unknown outcome,
			// not a proven failure -- report it as a conflict carrying the
			// session evidence, so the journal records it and the operator
			// inspects Zotero instead of blindly re-creating.
			if saveCause != nil {
				if key != "" {
					reason := itemCreateAppliedReason("connector", key)
					reason["session"] = sessionID
					reason["message"] = fmt.Sprintf("created via connector (session %s) although SaveItems reported an error: %v; the item was found in the library under key %s, do not re-create it", sessionID, saveCause, key)
					if filingErr != nil {
						reason = filingFailedReason(key, sessionID, target, targetKey, filingErr)
						reason["message"] = fmt.Sprintf("created via connector (session %s) although SaveItems reported an error: %v; the item was found in the library under key %s, but target %q filing %s; retry filing only, do not re-create the item", sessionID, saveCause, key, target, filingProblem(filingErr))
					}
					reason["recovered_after_save_error"] = true
					reason["save_error"] = saveCause.Error()
					return "applied", reason, nil
				}
				detail := map[string]any{
					"via": "connector", "committed": true,
					"outcome":         "unknown",
					"session":         sessionID,
					"connector_error": saveCause.Error(),
					"message":         fmt.Sprintf("connector SaveItems reported an error in session %s and the item could not be found in the library: %v; inspect Zotero before retrying, do not blindly re-create", sessionID, saveCause),
				}
				return "conflict", detail, nil
			}
			if filingErr != nil {
				reason := filingFailedReason(key, sessionID, target, targetKey, filingErr)
				reason["message"] = fmt.Sprintf("created via connector (session %s) but target %q filing %s; retry filing only, do not re-create the item", sessionID, target, filingProblem(filingErr))
				return "applied", reason, nil
			}
			return "applied", itemCreateAppliedReason("connector", key), nil
		}
	}
}

// itemsCreateAllRecovered reports whether every reconciled SaveItems outcome
// resolved to a library key.
func itemsCreateAllRecovered(keys []string) bool {
	for _, key := range keys {
		if key == "" {
			return false
		}
	}
	return true
}

// connectorSaveAmbiguityError reports a SaveItems error whose outcome stayed
// unknown after reconciliation. It names the session and every key that could
// be resolved so a retry files or inspects the existing items instead of
// creating them a second time.
func connectorSaveAmbiguityError(sessionID string, keys []string, cause error) error {
	recovered := make([]string, 0, len(keys))
	for _, key := range keys {
		if key != "" {
			recovered = append(recovered, key)
		}
	}
	if len(recovered) > 0 {
		return fmt.Errorf("confirmed %d of %d item(s) via connector (session %s, keys %v) but SaveItems reported an error: %w; some items could not be confirmed -- inspect Zotero before retrying, do not re-create the batch", len(recovered), len(keys), sessionID, recovered, cause)
	}
	return fmt.Errorf("connector SaveItems reported an error (session %s) and no created item could be confirmed: %w; inspect Zotero before retrying, do not blindly re-create the batch", sessionID, cause)
}

// connectorFilingError reports a save that committed under a filing that did
// not. It names the session and every key that could be resolved so a retry can
// file the existing items instead of creating them a second time.
func connectorFilingError(count int, sessionID, target string, keys []string, cause error) error {
	recovered := make([]string, 0, len(keys))
	for _, key := range keys {
		if key != "" {
			recovered = append(recovered, key)
		}
	}
	outcome := "failed"
	if filingUnconfirmed(cause) {
		outcome = "could not be confirmed (check the items' collections first)"
	}
	if len(recovered) > 0 {
		return fmt.Errorf("created %d item(s) via connector (session %s, keys %v) but target %q filing %s: %w; retry filing only, do not re-create the item", count, sessionID, recovered, target, outcome, cause)
	}
	return fmt.Errorf("created %d item(s) via connector (session %s) but target %q filing %s: %w (items remain; retry filing, not creation)", count, sessionID, target, outcome, cause)
}

// itemsCreateKeysByIndex maps each accepted element's request index to the key
// Zotero assigned it. mutation.Run adopts a create's key from its Apply reason,
// and both the journal and write-through target that key -- so without the
// per-index mapping a batched Web create journals N ops that `journal undo`
// cannot reverse and mirrors nothing. Zotero reports the keys under "success"
// and repeats them on the full objects under "successful"; both are read
// because a response carrying only one of them is still a create.
func itemsCreateKeysByIndex(data json.RawMessage) map[string]string {
	var receipts batchReceipts
	if json.Unmarshal(data, &receipts) != nil {
		return nil
	}
	return receipts.createdKeys()
}

func (r batchReceipts) createdKeys() map[string]string {
	keys := make(map[string]string, max(len(r.Success), len(r.Successful)))
	for index := range r.Successful {
		if key := r.createdKey(index); key != "" {
			keys[index] = key
		}
	}
	for index := range r.Success {
		if r.Successful[index] == nil {
			if key := r.createdKey(index); key != "" {
				keys[index] = key
			}
		}
	}
	return keys
}

// A contradictory receipt is not an undo target.
func (r batchReceipts) createdKey(index string) string {
	var key string
	if raw := r.Success[index]; raw != nil {
		if json.Unmarshal(raw, &key) != nil || strings.TrimSpace(key) == "" {
			return ""
		}
	}
	if raw := r.Successful[index]; raw != nil {
		var row struct {
			Key string `json:"key"`
		}
		if json.Unmarshal(raw, &row) != nil || key != "" && row.Key != key {
			return ""
		}
		key = row.Key
	}
	return strings.TrimSpace(key)
}

func itemsCreateHasCollections(items []map[string]any) bool {
	for _, item := range items {
		if connectorCollectionKeyFromItem(item) != "" {
			return true
		}
	}
	return false
}

// prepareItemsCreateObject unwraps one API envelope and validates its item.
// The client-supplied key may only assert that the item does not yet exist.
func prepareItemsCreateObject(index int, item map[string]any) (map[string]any, bool, error) {
	if data, ok := item["data"].(map[string]any); ok {
		if envelopeKey, outer := item["key"]; outer {
			bodyKey, inner := data["key"]
			outerKey, outerString := envelopeKey.(string)
			innerKey, innerString := bodyKey.(string)
			if !inner {
				return nil, false, usageErr(fmt.Errorf("index %d: envelope key %v requires a matching data.key, but data.key is missing", index, envelopeKey))
			}
			if !outerString || !innerString || outerKey != innerKey {
				return nil, false, usageErr(fmt.Errorf("index %d: envelope key %v does not match data.key %v", index, envelopeKey, bodyKey))
			}
		}
		item = data
		if _, nested := item["data"].(map[string]any); nested {
			key, _ := item["key"].(string)
			return nil, false, usageErr(fmt.Errorf("%s: items create accepts only one data wrapper per item", itemsCreatePosition(index, key)))
		}
	}
	rawKey, hasKey := item["key"]
	key, ok := rawKey.(string)
	if hasKey {
		if !ok {
			return nil, false, usageErr(fmt.Errorf("index %d: a Zotero item key must be a string", index))
		}
		if err := validateKeyArg("item", key); err != nil {
			return nil, false, fmt.Errorf("index %d: %w", index, err)
		}
	}
	// Zotero desktop saves an object without a type as an empty web page.
	if itemType, _ := item["itemType"].(string); strings.TrimSpace(itemType) == "" {
		return nil, false, usageErr(fmt.Errorf("%s: \"itemType\" is missing; every item needs one, such as \"journalArticle\"", itemsCreatePosition(index, key)))
	}
	if version, present := item["version"]; present && (!hasKey || !isItemsCreateZeroVersion(version)) {
		raw, err := json.Marshal(version)
		if err != nil {
			return nil, false, usageErr(err)
		}
		if !hasKey {
			return nil, false, usageErr(fmt.Errorf("%s: \"version\" is %s; an item without a key cannot specify a version (remove \"version\")", itemsCreatePosition(index, key), raw))
		}
		return nil, false, usageErr(fmt.Errorf("%s: \"version\" is %s; a keyed create accepts only an absent version or numeric zero (remove \"version\" to create the item; use items update to change it)", itemsCreatePosition(index, key), raw))
	}
	if err := validateItemLists(item, "items.create"); err != nil {
		return nil, false, fmt.Errorf("%s: %w", itemsCreatePosition(index, key), err)
	}
	if hasKey {
		item["version"] = 0
	}
	return item, hasKey, nil
}

func isItemsCreateZeroVersion(version any) bool {
	n, ok := version.(json.Number)
	if !ok {
		return false
	}
	// Check the significand without rounding a tiny non-zero number to zero.
	digits := n.String()
	if exponent := strings.IndexAny(digits, "eE"); exponent >= 0 {
		digits = digits[:exponent]
	}
	return strings.Trim(digits, "-0.") == ""
}

// useItemsCreateLegacyNumbers restores encoding/json's default number
// representation in place after version validation.
func useItemsCreateLegacyNumbers(value any) error {
	convert := func(value any) (any, error) {
		if n, ok := value.(json.Number); ok {
			return n.Float64()
		}
		return value, useItemsCreateLegacyNumbers(value)
	}
	switch value := value.(type) {
	case map[string]any:
		for field, entry := range value {
			var err error
			if value[field], err = convert(entry); err != nil {
				return err
			}
		}
	case []any:
		for i, entry := range value {
			var err error
			if value[i], err = convert(entry); err != nil {
				return err
			}
		}
	}
	return nil
}

// itemsCreatePreflightOps builds one mutation.Op per item in a JSON object
// array body, mirroring collectionCreateOps (collections_create.go) and the
// per-record preflight pattern used before other batched writes. Beyond
// running mutation.CheckGates before any network call -- CheckGates counts
// operations, not the Changes within them, so without this an N-item array
// would charge as a single planned op no matter how large N is -- these same
// ops carry the real write's per-item Apply closures below, so the pre-write
// gate and the journaled result always count the same N.
func itemsCreatePreflightOps(items []map[string]any) []mutation.Op {
	ops := make([]mutation.Op, 0, len(items))
	for i, item := range items {
		key := fmt.Sprintf("%d", i+1)
		if title, ok := item["title"].(string); ok && title != "" {
			key = title
		}
		if clientKey, ok := item["key"].(string); ok && clientKey != "" {
			key = clientKey
		}
		ops = append(ops, mutation.Op{
			ID:      fmt.Sprintf("items.create:%d", i+1),
			Key:     key,
			Kind:    "item_create",
			Changes: []mutation.Change{{Field: "item", Add: item}},
		})
	}
	return ops
}
