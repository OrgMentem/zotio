// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"zotio/internal/client"
	"zotio/internal/store"
)

// isNetworkError returns true for errors caused by network connectivity issues
// (DNS, connection refused, timeout). HTTP 4xx/5xx errors are NOT network errors.
//
// Timeouts (context deadlines, http.Client timeouts) count as network errors:
// a slow API should serve the mirror, not fail the read. User cancellation
// never counts — an interrupted read must stay interrupted instead of
// printing local rows the user did not ask for.
func isNetworkError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	var bodyReadErr *client.BodyReadError
	if errors.As(err, &bodyReadErr) {
		return true
	}
	var proxyConnectErr *client.ProxyConnectError
	if errors.As(err, &proxyConnectErr) {
		return true
	}
	var urlErr *url.Error
	if As(err, &urlErr) {
		// url.Error wraps the underlying network error
		err = urlErr.Err
	}
	var netErr *net.OpError
	if As(err, &netErr) {
		return true
	}
	var dnsErr *net.DNSError
	if As(err, &dnsErr) {
		return true
	}
	// Timeout-indicating errors that carry no net.OpError (http.Client
	// timeouts, TLS handshake timeouts, context deadlines surviving the
	// url.Error unwrap above).
	var timeoutErr interface{ Timeout() bool }
	if As(err, &timeoutErr) && timeoutErr.Timeout() {
		return true
	}
	// APIError contains only an HTTP status and response body; it cannot wrap
	// a transport error. Never inspect its server-controlled text for markers.
	return false
}

// openStoreForRead opens the local SQLite store for reading.
// Returns nil, nil if the database file does not exist (no sync has been run).
func openStoreForRead(ctx context.Context, cliName string) (*store.Store, error) {
	dbPath, err := defaultDBPath(cliName)
	if err != nil {
		return nil, err
	}
	return openStorePathForRead(ctx, dbPath)
}

func openStorePathForRead(ctx context.Context, dbPath string) (*store.Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil, nil
	}
	return store.OpenReadOnlyContext(ctx, dbPath)
}

// openStoreForWrite opens the local SQLite store for a path that intentionally
// updates the local mirror or its sidecar evidence.
func openStoreForWrite(ctx context.Context, cliName string) (*store.Store, error) {
	dbPath, err := defaultDBPath(cliName)
	if err != nil {
		return nil, err
	}
	return store.OpenWithContext(ctx, dbPath)
}

// openExistingStoreForWrite opens an already-synced local store for an
// intentional write without creating a mirror for libraries that have not been
// synced yet.
func openExistingStoreForWrite(ctx context.Context, cliName string) (*store.Store, error) {
	dbPath, err := defaultDBPath(cliName)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil, nil
	}
	return store.OpenWithContext(ctx, dbPath)
}

// syncCommandFor renders a sync command for the library this process reads: a
// group run must name its group, or the advice would sync the personal mirror.
func syncCommandFor(command string) string {
	return libraryScopedCommand(&rootFlags{group: activeGroupIDLocked()}, command)
}

// localProvenance builds a DataProvenance for local data reads.
func localProvenance(db *store.Store, resourceType, reason string) DataProvenance {
	return localProvenanceContext(context.Background(), db, resourceType, reason)
}

// localProvenanceContext is localProvenance bound to a request context, so a
// cancelled generic local read stops the sync-state lookup instead of running
// it to completion. The lookup stays best-effort: a sync-state error leaves
// SyncedAt unset rather than failing the read.
func localProvenanceContext(ctx context.Context, db *store.Store, resourceType, reason string) DataProvenance {
	prov := DataProvenance{
		Source:       "local",
		Reason:       reason,
		ResourceType: resourceType,
	}
	_, lastSynced, _, err := db.GetSyncStateContext(ctx, resourceType)
	if err == nil && !lastSynced.IsZero() {
		prov.SyncedAt = &lastSynced
	}
	return prov
}

func attachFreshness(prov DataProvenance, flags *rootFlags) DataProvenance {
	if flags != nil {
		prov.Freshness = flags.freshnessMeta
	}
	return prov
}

// isLocalListRead detects generated list commands that still pass isList=false.
// base resource paths ("/collections", "/tags",
// "/searches") contain no concrete item key, so local mode must list rows
// instead of treating the resource name as an ID.
func isLocalListRead(resourceType string, isList bool, path string) bool {
	if isList {
		return true
	}
	return strings.Trim(path, "/") == resourceType
}

// validateJSONReadBody rejects a complete but malformed response before it can
// become a successful read or enter the mirror.
func validateJSONReadBody(data json.RawMessage, params map[string]string) error {
	if client.ExpectsJSON(params) && !json.Valid(data) {
		return apiErr(errors.New("response body is not valid JSON"))
	}
	return nil
}

// resolveRead dispatches a GET request to either the live API or local store
// based on the --data-source flag. Returns the response data and provenance metadata.
//
// Parameters:
//   - c: the HTTP client for live API calls
//   - flags: root flags containing dataSource setting
//   - resourceType: the store resource type name (e.g., "links", "domains")
//   - isList: true for list endpoints, false for get-by-ID endpoints
//   - path: the API path (e.g., "/links" or "/links/abc123")
//   - params: query parameters for the API call
//   - headers: per-endpoint required headers (e.g. cal-api-version, Stripe-Version)
//     baked in by the command template at codegen time. Pass nil when the endpoint
//     declares no per-endpoint header overrides. Without this parameter, store-backed
//     reads on per-endpoint-versioned APIs silently get the wrong response shape
//     (cal-com retro #334 F1).
func resolveRead(ctx context.Context, c *client.Client, flags *rootFlags, resourceType string, isList bool, path string, params map[string]string, headers map[string]string) (json.RawMessage, DataProvenance, error) {
	return resolveReadViaClient(ctx, c, flags, resourceType, isList, path, params, func() (json.RawMessage, error) {
		return c.GetWithHeadersContext(ctx, path, params, headers)
	})
}

// resolveReadViaClient is resolveRead with the live fetch supplied by the
// caller, so a list read can walk pages (resolveListRead) while sharing the
// data-source dispatch, validation, write-through cache and mirror fallback.
func resolveReadViaClient(ctx context.Context, c *client.Client, flags *rootFlags, resourceType string, isList bool, path string, params map[string]string, fetchLive func() (json.RawMessage, error)) (json.RawMessage, DataProvenance, error) {
	if raw := params["limit"]; raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil {
			if limitErr := validateLimitFlag("--limit", n); limitErr != nil {
				return nil, DataProvenance{}, limitErr
			}
		}
	}
	switch flags.dataSource {
	case "local":
		data, prov, err := resolveLocal(ctx, resourceType, isList, path, params, "user_requested")
		noteIncompleteMirror(flags, prov, err)
		return data, attachFreshness(prov, flags), err

	case "live":
		data, err := fetchLive()
		if err != nil {
			return nil, DataProvenance{}, err
		}
		if err := validateJSONReadBody(data, params); err != nil {
			return nil, DataProvenance{}, err
		}
		return data, attachFreshness(DataProvenance{Source: "live"}, flags), nil

	default: // "auto"
		data, err := fetchLive()
		if err == nil {
			if validationErr := validateJSONReadBody(data, params); validationErr != nil {
				return nil, DataProvenance{}, validationErr
			}
			if !flags.dryRun {
				writeThroughCacheForPath(ctx, c, resourceType, path, data)
			}
			return data, attachFreshness(DataProvenance{Source: "live"}, flags), nil
		}
		if !isNetworkError(err) && !isNoEndpointError(err) {
			// Other HTTP 4xx/5xx errors propagate — not a fallback case
			return nil, DataProvenance{}, err
		}
		// Network error or the local API answering "No endpoint found" (the
		// Zotero desktop API lacks the route) — try the local fallback. The
		// live attempt may have consumed the caller's deadline, so the mirror
		// read runs detached from it: a timeout that still failed the fallback
		// would make the documented offline resilience unreachable.
		// Cancellation never reaches this branch (it is not a network error),
		// so detaching only drops an already-expired timeout, never a user
		// interrupt.
		fallbackData, fallbackProv, fallbackErr := resolveLocal(context.WithoutCancel(ctx), resourceType, isList, path, params, "api_unreachable")
		if fallbackErr != nil {
			var coded *cliError
			if errors.As(fallbackErr, &coded) {
				switch coded.code {
				case 2:
					return nil, DataProvenance{}, fallbackErr
				case 3:
					// The mirror is synced and lacks the key: it does not exist.
					return nil, DataProvenance{}, notFoundErr(fmt.Errorf("Zotero API unreachable and the requested key is not in the local mirror (%w)\n\nOriginal error: %w", fallbackErr, err))
				}
			}
			return nil, DataProvenance{}, preconditionErr(fmt.Errorf("Zotero API unreachable and the local mirror cannot answer (%w). Run '%s' to enable offline access.\n\nOriginal error: %w", fallbackErr, syncCommandFor("zotio sync"), err))
		}
		noteIncompleteMirror(flags, fallbackProv, nil)
		if !flags.quiet {
			fmt.Fprintf(os.Stderr, "note: Zotero API unreachable; serving the local mirror (synced %s)\n", mirrorAge(fallbackProv.SyncedAt))
		}
		return fallbackData, attachFreshness(fallbackProv, flags), nil
	}
}

// isNoEndpointError reports the local Zotero API's 404 "No endpoint found"
// answer, which means the desktop API lacks the route rather than the item.
func isNoEndpointError(err error) bool {
	var apiError *client.APIError
	return errors.As(err, &apiError) && apiError.StatusCode == http.StatusNotFound && strings.Contains(apiError.Body, "No endpoint found")
}

// mirrorAge renders how long ago the mirror was synced for stderr notes.
func mirrorAge(syncedAt *time.Time) string {
	if syncedAt == nil {
		return "unknown"
	}
	d := time.Since(*syncedAt)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d hours ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}

// requireMirrorOnlySource is the guard for commands that can only read the
// local mirror: an explicit --data-source live cannot be honored, so it is a
// usage error instead of a silent override. Provenance for such reads must
// carry reason "local_only" and synced_at (localProvenance does both).
func requireMirrorOnlySource(flags *rootFlags, cmdPath string) error {
	if flags != nil && flags.dataSource == "live" {
		return usageErr(fmt.Errorf("%s reads the local mirror only; --data-source live is not supported (use auto or local)", cmdPath))
	}
	return nil
}

// requireLiveOnlySource is the counterpart for commands that the local mirror
// cannot serve: an explicit --data-source local is a usage error. source names
// what the command reads.
func requireLiveOnlySource(flags *rootFlags, cmdPath, source string) error {
	if err := demoLiveRefusal(cmdPath); err != nil {
		return err
	}
	if flags != nil && flags.dataSource == "local" {
		return usageErr(fmt.Errorf("%s reads %s only; --data-source local is not supported (use auto or live)", cmdPath, source))
	}
	return nil
}

// writeThroughCacheForPath upserts live API results into the local SQLite store
// so FTS search covers everything the user has looked up, not just explicit
// syncs. It is best-effort: the live result already succeeded, so a cache write
// failure only warns on stderr and never fails the read.
//
// The stored resource is derived from the endpoint path, not the caller's label.
// Collection child endpoints (/collections/{key}/items, /collections/{key}/tags)
// return item and tag rows while their commands label the read "collections";
// upserting those rows under "collections" poisoned the mirror until the next
// full collections sync, so the path decides the stored resource here.
func writeThroughCacheForPath(ctx context.Context, c *client.Client, resourceType, path string, data json.RawMessage) {
	// schema/type lists (itemTypes, itemFields, …) are read-only reference
	// data, not library content — skip the cache.
	if resourceType == "schema" {
		return
	}
	// The demo database holds the sample library only.
	if demoActive() {
		return
	}
	target := cacheTargetResource(resourceType, path)
	// Only verified sync snapshots may publish Web tag rows. A cached
	// or scoped read can return a removed tag or a scope-specific count.
	if target == "tags" && (c == nil || !isLocalZoteroAPI(c.Plane())) {
		return
	}
	dbPath, err := defaultDBPath("zotio")
	if err != nil {
		return
	}
	db, err := store.OpenWithContext(ctx, dbPath)
	if err != nil {
		return
	}
	defer db.Close()

	// Object versions are per plane, so a row from another plane than the
	// mirror's can outrank every copy later syncs read and freeze it.
	if c != nil {
		plane, err := db.RecordedPlaneContext(ctx, target)
		if err != nil || (plane != "" && plane != c.Plane()) {
			return
		}
	}

	// Collect candidate rows to upsert from various response shapes
	var candidates []json.RawMessage

	// Try direct array first
	if json.Unmarshal(data, &candidates) != nil || len(candidates) == 0 {
		candidates = nil
		// Try object — check for common envelope patterns (results, data, items)
		var envelope map[string]json.RawMessage
		if json.Unmarshal(data, &envelope) == nil {
			for _, key := range []string{"results", "data", "items"} {
				if raw, ok := envelope[key]; ok {
					var arr []json.RawMessage
					if json.Unmarshal(raw, &arr) == nil && len(arr) > 0 {
						candidates = arr
						break
					}
				}
			}
			// Single-object Zotero detail responses are keyed by "key";
			// tag rows by "tag"; some non-Zotero resources still use "id".
			// Anything else (rendered formats, error text) is not rows.
			if candidates == nil {
				if _, ok := envelope["id"]; !ok {
					if _, ok := envelope["key"]; !ok {
						if _, ok := envelope["tag"]; !ok {
							return
						}
					}
				}
				candidates = []json.RawMessage{data}
			}
		}
	}

	// Only rows shaped like the target resource are stored: a scoped child
	// read must never land rows under a resource they do not belong to, and
	// rendered formats (bibtex, ris, …) carry no row identity at all.
	rows, err := ownLibraryRows(ctx, db, filterWriteThroughRows(target, candidates))
	if err != nil || len(rows) == 0 {
		return
	}
	if err := db.UpsertReadCacheContext(ctx, target, rows); err != nil {
		fmt.Fprintf(os.Stderr, "warning: write-through cache failed for %q: %v\n", target, err)
	}
}

// cacheTargetResource maps a live read endpoint to the mirror resource its
// response rows belong to. Item-list and tag-list child endpoints return rows
// of another resource than the collection label their commands carry, so they
// resolve to that resource here; every other endpoint keeps the caller's
// label. An empty path (the label-only wrapper) never remaps.
func cacheTargetResource(resourceType, path string) string {
	if _, isList, err := parseTagListPath(path); err == nil && isList {
		return "tags"
	}
	if _, _, _, itemList := parseItemListPath(path); itemList {
		return "items"
	}
	if segs := strings.Split(strings.Trim(path, "/"), "/"); len(segs) == 2 && segs[0] == "tags" {
		return "tags"
	}
	return resourceType
}

// writeThroughIDMarkers is the row-identity field each mirrored Zotero
// resource is keyed by. Rows missing it are not cacheable under that resource.
var writeThroughIDMarkers = map[string]string{
	"items":       "key",
	"items-trash": "key",
	"collections": "key",
	"tags":        "tag",
}

// filterWriteThroughRows drops response rows that do not carry the target
// resource's identity field. Resources without a known marker keep every
// candidate, preserving the historical behavior for non-Zotero shapes.
func filterWriteThroughRows(target string, candidates []json.RawMessage) []json.RawMessage {
	marker, known := writeThroughIDMarkers[target]
	if !known {
		return candidates
	}
	rows := make([]json.RawMessage, 0, len(candidates))
	for _, raw := range candidates {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			continue
		}
		rawID, ok := obj[marker]
		if !ok {
			continue
		}
		var id string
		if err := json.Unmarshal(rawID, &id); err != nil || strings.TrimSpace(id) == "" {
			continue
		}
		rows = append(rows, raw)
	}
	return rows
}

// resolveLocal reads data from the local SQLite store.
// Item-list endpoints are routed through resolveLocalItemList so supported
// Zotero filters/scopes are applied locally. Other endpoints fall back to a
// generic resource dump and warn when request params cannot be reproduced.
func resolveLocal(ctx context.Context, resourceType string, isList bool, path string, params map[string]string, reason string) (json.RawMessage, DataProvenance, error) {
	db, err := openStoreForRead(ctx, "zotio")
	if err != nil {
		return nil, DataProvenance{}, fmt.Errorf("opening local database: %w\nRun '%s' first.", err, syncCommandFor("zotio sync"))
	}
	if db == nil {
		return nil, DataProvenance{}, preconditionErr(fmt.Errorf("no local data. Run '%s' first", syncCommandFor("zotio sync")))
	}
	defer db.Close()

	prov := localProvenanceContext(ctx, db, resourceType, reason)
	unfinished, err := requireLocalListSynced(ctx, db, path)
	if err != nil {
		return nil, DataProvenance{}, err
	}

	// Zotero-aware local item query planner. For item-list reads
	// (/items, /items/top, /collections/{key}/items[/top]) it applies the
	// scopes it can reproduce locally (itemType, tag, collection, top-level,
	// quick-search, sort, direction, limit, start) instead of dumping all
	// synced rows. Keyed on the path so it also covers the collection-items
	// command, which labels its resource "collections".
	if data, handled, qErr := resolveLocalItemList(ctx, db, path, params); handled {
		if qErr != nil {
			return nil, DataProvenance{}, qErr
		}
		itemProv := localProvenanceContext(ctx, db, "items", reason)
		itemProv.Scoped = true
		itemProv.unfinishedPass = unfinished
		return data, itemProv, nil
	}

	if data, handled, qErr := resolveLocalTagList(ctx, db, path, params); handled {
		if qErr != nil {
			return nil, DataProvenance{}, qErr
		}
		tagProv := localProvenanceContext(ctx, db, "tags", reason)
		tagProv.Scoped = true
		tagProv.unfinishedPass = unfinished
		return data, tagProv, nil
	}

	if data, handled, qErr := resolveLocalTagGet(ctx, db, path); handled {
		if qErr != nil {
			return nil, DataProvenance{}, qErr
		}
		tagProv := localProvenanceContext(ctx, db, "tags", reason)
		tagProv.Scoped = true
		return data, tagProv, nil
	}

	if data, handled, qErr := resolveLocalCollectionChildren(ctx, db, path, params); handled {
		if qErr != nil {
			return nil, DataProvenance{}, qErr
		}
		childProv := localProvenanceContext(ctx, db, "collections", reason)
		childProv.Scoped = true
		return data, childProv, nil
	}

	if data, handled, qErr := resolveLocalTrashList(ctx, db, resourceType, isList, path, params); handled {
		if qErr != nil {
			return nil, DataProvenance{}, qErr
		}
		trashProv := localProvenanceContext(ctx, db, "items-trash", reason)
		trashProv.Scoped = true
		return data, trashProv, nil
	}
	if resourceType == "schema" {
		return resolveLocalSchema(ctx, db, path, params, reason)
	}
	// /collections/top is a scoped endpoint, not a collection keyed "top".
	// Local parity for top-level collection filtering is not implemented.
	if resourceType == "collections" && strings.Trim(path, "/") == "collections/top" {
		return nil, DataProvenance{}, preconditionErr(fmt.Errorf("the local mirror cannot list top-level collections only; use --data-source live, or 'zotio collections list' for all collections"))
	}

	// Warn only when this generic read carries filters local data can't
	// reproduce. limit/start are applied below, so they never warrant a warning.
	// The warning stays scoped to genuinely unreproducible filters; item-list
	// filters returned above are already applied.
	if hasUnreproducibleParams(params) {
		fmt.Fprintf(os.Stderr, "warning: local data may be unfiltered — this endpoint's filters are not applied to cached data\n")
	}

	// list-shaped base paths must dump all local rows
	// even when the generated command passed isList=false.
	if isLocalListRead(resourceType, isList, path) {
		if _, _, err := parseLocalPagination(params); err != nil {
			return nil, DataProvenance{}, err
		}
		raw, err := db.ListContext(ctx, resourceType, 0) // 0 = no limit, return all synced data
		if err != nil {
			return nil, DataProvenance{}, fmt.Errorf("querying local store: %w", err)
		}
		// Filter out empty/invalid records (empty arrays, null, whitespace-only)
		// that can end up in the store from pagination boundary artifacts.
		var items []json.RawMessage
		for _, r := range raw {
			trimmed := strings.TrimSpace(string(r))
			if trimmed == "" || trimmed == "null" || trimmed == "[]" || trimmed == "{}" {
				continue
			}
			items = append(items, r)
		}
		if len(items) == 0 {
			_, lastSynced, _, err := db.GetSyncStateContext(ctx, resourceType)
			if err != nil {
				return nil, DataProvenance{}, fmt.Errorf("querying local %q sync state: %w", resourceType, err)
			}
			if lastSynced.IsZero() {
				return nil, DataProvenance{}, preconditionErr(fmt.Errorf("no local data for %q. Run '%s' first", resourceType, syncCommandFor("zotio sync")))
			}
			return json.RawMessage("[]"), prov, nil
		}
		// apply start
		// offset then limit so paginated local list reads mirror the live API
		// (limit is also re-applied by the caller's truncateJSONArray).
		items = paginateLocalRows(items, params)
		if len(items) == 0 {
			return json.RawMessage("[]"), prov, nil
		}
		// Marshal []json.RawMessage into a single JSON array
		data, err := json.Marshal(items)
		if err != nil {
			return nil, DataProvenance{}, fmt.Errorf("marshaling local data: %w", err)
		}
		return data, prov, nil
	}

	if format := params["format"]; format != "" && format != "json" {
		return nil, DataProvenance{}, preconditionErr(fmt.Errorf("--format %s requires the live API; the local mirror holds the item JSON only", format))
	}

	// Get by ID — extract and unescape the final path segment as the ID.
	parts := strings.Split(strings.TrimRight(path, "/"), "/")
	encodedID := parts[len(parts)-1]
	id, err := url.PathUnescape(encodedID)
	if err != nil {
		return nil, DataProvenance{}, fmt.Errorf("unescaping local resource ID %q: %w", encodedID, err)
	}

	item, err := db.GetContext(ctx, resourceType, id)
	// A live item read also answers for an item in the trash, which the mirror
	// holds only under items-trash.
	if errors.Is(err, store.ErrNotFound) && resourceType == "items" {
		item, err = db.GetContext(ctx, "items-trash", id)
	}
	if errors.Is(err, store.ErrNotFound) {
		// A key absent from a synced mirror does not exist there (exit 3); a
		// resource that was never synced says nothing about the key, so the
		// store itself is the missing precondition (exit 9).
		if _, lastSynced, _, syncErr := db.GetSyncStateContext(ctx, resourceType); syncErr == nil && lastSynced.IsZero() {
			return nil, DataProvenance{}, preconditionErr(fmt.Errorf("no local data for %q. Run '%s' first", resourceType, syncCommandFor("zotio sync")))
		}
		return nil, DataProvenance{}, notFoundErr(fmt.Errorf("resource %q with ID %q not found in local store (not in the local mirror)", resourceType, id))
	}
	if err != nil {
		return nil, DataProvenance{}, fmt.Errorf("querying local store: %w", err)
	}
	return item, prov, nil
}

// localSchemaResources names the mirrored resource of each schema endpoint.
var localSchemaResources = map[string]string{
	"/itemTypes":            "schema",
	"/itemFields":           "schema-item-fields",
	"/creatorFields":        "schema-creator-fields",
	"/itemTypeFields":       "schema-item-type-fields",
	"/itemTypeCreatorTypes": "schema-item-type-creator-types",
}

// resolveLocalSchema answers a schema endpoint from the mirror. Every schema
// command labels its read "schema", so the path decides the resource. The two
// per-type endpoints are mirrored as one whole response per item type.
func resolveLocalSchema(ctx context.Context, db *store.Store, path string, params map[string]string, reason string) (json.RawMessage, DataProvenance, error) {
	resource, ok := localSchemaResources[path]
	if !ok {
		return nil, DataProvenance{}, preconditionErr(fmt.Errorf("%s is not mirrored; it requires the live API", path))
	}
	var data json.RawMessage
	var err error
	if itemType := params["itemType"]; itemType != "" {
		data, err = db.GetContext(ctx, resource, itemType)
	} else {
		var rows []json.RawMessage
		if rows, err = db.ListContext(ctx, resource, 0); err == nil && len(rows) == 0 {
			err = store.ErrNotFound
		}
		if err == nil {
			data, err = json.Marshal(rows)
		}
	}
	if errors.Is(err, store.ErrNotFound) {
		if _, lastSynced, _, syncErr := db.GetSyncStateContext(ctx, resource); syncErr == nil && !lastSynced.IsZero() && params["itemType"] != "" {
			return nil, DataProvenance{}, notFoundErr(fmt.Errorf("the mirrored Zotero schema has no item type %q", params["itemType"]))
		}
		return nil, DataProvenance{}, preconditionErr(fmt.Errorf("%s is not in the local mirror for this request; run '%s' first", path, syncCommandFor("zotio sync --resources "+resource)))
	}
	if err != nil {
		return nil, DataProvenance{}, fmt.Errorf("querying local store: %w", err)
	}
	return data, localProvenanceContext(ctx, db, resource, reason), nil
}

// reproducibleLocalParams are request params a generic local list read can
// honor. Only pagination is reproducible by the generic dump; every other
// non-empty request param must trigger its unfiltered-data warning.
var reproducibleLocalParams = map[string]bool{"limit": true, "start": true}

// hasUnreproducibleParams reports whether params contains any request parameter
// a generic local read cannot reproduce (anything outside reproducibleLocalParams).
func hasUnreproducibleParams(params map[string]string) bool {
	for k, v := range params {
		if v == "" {
			continue
		}
		if !reproducibleLocalParams[k] {
			return true
		}
	}
	return false
}

// parseLocalPagination validates the shared Zotero list pagination domain.
// Zero preserves the CLI's unbounded/no-offset semantics.
func parseLocalPagination(params map[string]string) (limit, start int, err error) {
	for _, param := range []struct {
		name string
		dest *int
	}{
		{name: "limit", dest: &limit},
		{name: "start", dest: &start},
	} {
		v := params[param.name]
		if v == "" {
			continue
		}
		n, parseErr := strconv.Atoi(v)
		if parseErr != nil {
			return 0, 0, usageErr(fmt.Errorf("invalid %s %q: must be an integer", param.name, v))
		}
		if n < 0 && param.name == "limit" {
			return 0, 0, validateLimitFlag("--limit", n)
		}
		if n < 0 {
			return 0, 0, usageErr(fmt.Errorf("invalid %s %q: must be non-negative", param.name, v))
		}
		*param.dest = n
	}
	return limit, start, nil
}

// paginateLocalRows applies the Zotero start offset then limit to a generic
// local list result so paginated reads mirror the live API. An out-of-range
// start yields an empty slice (a live page past the end)..
func paginateLocalRows(rows []json.RawMessage, params map[string]string) []json.RawMessage {
	if start, _ := strconv.Atoi(params["start"]); start > 0 {
		if start >= len(rows) {
			return nil
		}
		rows = rows[start:]
	}
	if limit, _ := strconv.Atoi(params["limit"]); limit > 0 && limit < len(rows) {
		rows = rows[:limit]
	}
	return rows
}

// resolveLocalTagList reproduces /tags and /collections/{key}/tags through the
// dedicated tag read model. Unknown filters fail instead of falling through to
// a collection read whose last path segment would be misread as an item key.
func resolveLocalTagList(ctx context.Context, db *store.Store, path string, params map[string]string) (json.RawMessage, bool, error) {
	collectionKey, isList, err := parseTagListPath(path)
	if err != nil {
		return nil, true, err
	}
	if !isList {
		return nil, false, nil
	}
	supported := map[string]bool{"q": true, "qmode": true, "limit": true, "start": true}
	for key, value := range params {
		if value != "" && !supported[key] {
			return nil, true, fmt.Errorf("unsupported local tag parameter %q", key)
		}
	}

	limit, start, err := parseLocalPagination(params)
	if err != nil {
		return nil, true, err
	}
	rows, err := db.QueryTagsContext(ctx, store.TagQuery{
		Query:      params["q"],
		QueryMode:  params["qmode"],
		Collection: collectionKey,
		Limit:      limit,
		Start:      start,
	})
	if err != nil {
		return nil, true, fmt.Errorf("local tag query: %w", err)
	}
	if len(rows) == 0 {
		return json.RawMessage("[]"), true, nil
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return nil, true, fmt.Errorf("marshaling local tags: %w", err)
	}
	return data, true, nil
}

func parseTagListPath(path string) (collectionKey string, isList bool, err error) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case len(segs) == 1 && segs[0] == "tags":
		return "", true, nil
	case len(segs) == 3 && segs[0] == "collections" && segs[2] == "tags":
		key, unescapeErr := url.PathUnescape(segs[1])
		if unescapeErr != nil {
			return "", true, fmt.Errorf("unescaping local collection key %q: %w", segs[1], unescapeErr)
		}
		if key == "" {
			return "", true, fmt.Errorf("local collection key cannot be empty")
		}
		return key, true, nil
	default:
		return "", false, nil
	}
}

// resolveLocalTagGet reproduces /tags/{name}, whose live response is a list
// because one name can exist as both a manual and an automatic tag.
func resolveLocalTagGet(ctx context.Context, db *store.Store, path string) (json.RawMessage, bool, error) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) != 2 || segs[0] != "tags" {
		return nil, false, nil
	}
	name, err := url.PathUnescape(segs[1])
	if err != nil {
		return nil, true, fmt.Errorf("unescaping local tag name %q: %w", segs[1], err)
	}
	if name == "" {
		return nil, true, fmt.Errorf("local tag name cannot be empty")
	}
	rows, err := db.QueryTagsContext(ctx, store.TagQuery{Name: name})
	if err != nil {
		return nil, true, fmt.Errorf("local tag query: %w", err)
	}
	if len(rows) == 0 {
		if err := requireLocalResourceHydrated(ctx, db, "tags"); err != nil {
			return nil, true, err
		}
		return json.RawMessage("[]"), true, nil
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return nil, true, fmt.Errorf("marshaling local tags: %w", err)
	}
	return data, true, nil
}

// resolveLocalCollectionChildren reproduces /collections/{key}/collections, the
// subcollection list a recursive collection walk depends on. Without it the
// generic fallback reads the trailing "collections" segment as a collection key
// and reports the resource missing, so an offline `collections export` could
// never descend past the root collection.
//
// Child rows are ordered by name then key, matching mcp_graph.go's collection
// tree so both surfaces present one subcollection order.
func resolveLocalCollectionChildren(ctx context.Context, db *store.Store, path string, params map[string]string) (json.RawMessage, bool, error) {
	parentKey, isList, err := parseCollectionChildrenPath(path)
	if err != nil {
		return nil, true, err
	}
	if !isList {
		return nil, false, nil
	}
	for key, value := range params {
		if value != "" && !reproducibleLocalParams[key] {
			return nil, true, fmt.Errorf("unsupported local subcollection parameter %q", key)
		}
	}
	limit, start, err := parseLocalPagination(params)
	if err != nil {
		return nil, true, err
	}
	children, err := db.QueryCollectionChildrenContext(ctx, store.CollectionQuery{Parent: parentKey, Limit: limit, Start: start})
	if err != nil {
		return nil, true, fmt.Errorf("local subcollection query: %w", err)
	}
	if len(children) == 0 {
		// A collection with no children is a valid answer, but an unsynced
		// mirror is not: both look like zero rows, so the sync checkpoint
		// decides which one this is.
		if err := requireLocalResourceHydrated(ctx, db, "collections"); err != nil {
			return nil, true, err
		}
		return json.RawMessage("[]"), true, nil
	}
	data, err := json.Marshal(children)
	if err != nil {
		return nil, true, fmt.Errorf("marshaling local subcollections: %w", err)
	}
	return data, true, nil
}

func parseCollectionChildrenPath(path string) (parentKey string, isList bool, err error) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) != 3 || segs[0] != "collections" || segs[2] != "collections" {
		return "", false, nil
	}
	key, unescapeErr := url.PathUnescape(segs[1])
	if unescapeErr != nil {
		return "", true, fmt.Errorf("unescaping local collection key %q: %w", segs[1], unescapeErr)
	}
	if key == "" {
		return "", true, fmt.Errorf("local collection key cannot be empty")
	}
	return key, true, nil
}

func requireLocalResourceHydrated(ctx context.Context, db *store.Store, resourceType string) error {
	totalRows, err := db.CountContext(ctx, resourceType)
	if err != nil {
		return fmt.Errorf("counting local %s: %w", resourceType, err)
	}
	if totalRows > 0 {
		return nil
	}
	_, lastSynced, _, err := db.GetSyncStateContext(ctx, resourceType)
	if err != nil {
		return fmt.Errorf("querying local %s sync state: %w", resourceType, err)
	}
	if lastSynced.IsZero() {
		return preconditionErr(fmt.Errorf("no local data for %q. Run '%s' first", resourceType, syncCommandFor("zotio sync")))
	}
	return nil
}

// requireLocalListSynced gates a local item, children, tag or collection
// member list on the sync state of the resource it lists. Rows alone are no
// evidence: live reads cache single objects into a mirror no sync ever
// filled. A resource with no completed pass and no unfinished one holding rows
// is an exit-9 precondition; an unfinished first pass answers with its prefix
// and reports the resource so the caller can say so. Other paths pass.
func requireLocalListSynced(ctx context.Context, db *store.Store, path string) (unfinished string, err error) {
	var resource string
	var states []string
	if _, _, topOnly, isList := parseItemListPath(path); isList {
		resource, states = "items", []string{"items"}
		if topOnly {
			states = append(states, "items-top")
		}
	} else if collectionKey, isTagList, tagErr := parseTagListPath(path); tagErr == nil && isTagList {
		resource = "tags"
		if collectionKey != "" {
			resource = "items"
		}
		states = []string{resource}
	} else {
		return "", nil
	}
	started := false
	for _, state := range states {
		cursor, lastSynced, _, err := db.GetSyncStateContext(ctx, state)
		if err != nil {
			return "", fmt.Errorf("querying local %s sync state: %w", state, err)
		}
		if !lastSynced.IsZero() {
			return "", nil
		}
		started = started || cursor != ""
	}
	if started {
		rows, err := db.CountContext(ctx, resource)
		if err != nil {
			return "", fmt.Errorf("counting local %s: %w", resource, err)
		}
		if rows > 0 {
			return resource, nil
		}
	}
	return "", preconditionErr(fmt.Errorf("no local data for %q. Run '%s' first", resource, syncCommandFor("zotio sync")))
}

// noteIncompleteMirror warns that a local list answered from the prefix an
// unfinished first sync stored. The result is partial and no output field says
// so, so --quiet does not hide it.
func noteIncompleteMirror(flags *rootFlags, prov DataProvenance, err error) {
	if err != nil || prov.unfinishedPass == "" {
		return
	}
	fmt.Fprintf(os.Stderr, "warning: the local mirror is incomplete: the first sync of %s has not finished; run '%s' to complete it\n", prov.unfinishedPass, libraryScopedCommand(flags, "zotio sync"))
}

// resolveLocalTrashList reproduces the live /items/trash list's default order
// and SQL pagination. A completed empty sync is valid local data; the absence
// of both rows and a sync timestamp remains a loud hydration error.
func resolveLocalTrashList(ctx context.Context, db *store.Store, resourceType string, isList bool, path string, params map[string]string) (json.RawMessage, bool, error) {
	if resourceType != "items-trash" || !isLocalListRead(resourceType, isList, path) {
		return nil, false, nil
	}

	limit, start, err := parseLocalPagination(params)
	if err != nil {
		return nil, true, err
	}
	rows, err := db.QueryTrashContext(ctx, store.TrashQuery{Limit: limit, Start: start})
	if err != nil {
		return nil, true, fmt.Errorf("querying local trash: %w", err)
	}
	if len(rows) == 0 {
		totalRows, countErr := db.CountContext(ctx, "items-trash")
		if countErr != nil {
			return nil, true, fmt.Errorf("counting local trash: %w", countErr)
		}
		if totalRows == 0 {
			_, lastSynced, _, stateErr := db.GetSyncStateContext(ctx, "items-trash")
			if stateErr != nil {
				return nil, true, fmt.Errorf("querying local trash sync state: %w", stateErr)
			}
			if lastSynced.IsZero() {
				return nil, true, preconditionErr(fmt.Errorf("no local data for %q. Run '%s' first", resourceType, syncCommandFor("zotio sync")))
			}
		}
		return json.RawMessage("[]"), true, nil
	}

	data, err := json.Marshal(rows)
	if err != nil {
		return nil, true, fmt.Errorf("marshaling local trash: %w", err)
	}
	return data, true, nil
}

// resolveLocalItemList runs the Zotero-aware item query planner when the path
// is an item-list endpoint and its requested scope is locally reproducible.
// It returns (nil, false, nil) for non-item-list paths. Unsupported item scopes
// return a precondition error rather than falling through to an unscoped dump.
// An empty match yields a JSON empty array, which mirrors a live list that
// matched nothing.
func resolveLocalItemList(ctx context.Context, db *store.Store, path string, params map[string]string) (json.RawMessage, bool, error) {
	collectionKey, parentKey, topOnly, isList := parseItemListPath(path)
	if !isList {
		return nil, false, nil
	}

	// The mirror cannot reproduce version scopes or rendered bibliography output.
	for _, param := range []string{"since", "format"} {
		if params[param] != "" {
			flag := param
			if param == "since" {
				flag = "since-version"
			}
			return nil, true, preconditionErr(fmt.Errorf("--%s requires the live API; local item reads cannot reproduce this request", flag))
		}
	}
	// Zotero also sorts by addedBy and numItems, which the mirror does not hold.
	switch field := params["sort"]; {
	case field == "addedBy" || field == "numItems":
		return nil, true, preconditionErr(fmt.Errorf("--sort %s requires the live API; local item reads cannot reproduce this order", field))
	case !store.SupportsItemSort(field):
		return nil, true, usageErr(fmt.Errorf("unknown --sort field %q", field))
	}
	filters, err := localItemFilters(ctx, db, params["itemType"], params["tag"])
	if err != nil {
		return nil, true, err
	}
	q := store.ItemQuery{
		Filters:    filters,
		Collection: collectionKey,
		// The desktop's collection item lists carry the members' child
		// attachments and notes; /top then restricts to top-level items.
		CollectionChildren: true,
		Parent:             parentKey,
		TopOnly:            topOnly,
		Sort:               params["sort"],
		Direction:          params["direction"],
	}
	limit, start, err := parseLocalPagination(params)
	if err != nil {
		return nil, true, err
	}
	q.Limit = limit
	q.Start = start
	if params["q"] != "" {
		q.Keys, err = localQuickSearch(ctx, db, params["q"], params["qmode"], topOnly)
		if err != nil {
			return nil, true, err
		}
		// The quick search already applied the top-level restriction, and keeps
		// a child that was named by its key.
		q.TopOnly = false
	}
	items, err := db.QueryItemsContext(ctx, q)
	if err != nil {
		return nil, true, fmt.Errorf("local item query: %w", err)
	}
	if len(items) == 0 {
		return json.RawMessage("[]"), true, nil
	}
	data, err := json.Marshal(items)
	if err != nil {
		return nil, true, fmt.Errorf("marshaling local items: %w", err)
	}
	return data, true, nil
}

var (
	// quickSearchSplit and quickSearchKey are parseSearchString and
	// isValidObjectKey from the desktop's searchConditions.js and utilities.
	quickSearchSplit = regexp.MustCompile(`(?m)[\s\p{Z}]*("[^"]*")[\s\p{Z}]*|"[\s\p{Z}]|[\s\p{Z}]"|^"|"$|'[\s\p{Z}]|[\s\p{Z}]'|^'|'$|[\s\p{Z}]`)
	quickSearchKey   = regexp.MustCompile(`^[23456789ABCDEFGHIJKLMNPQRSTUVWXYZ]{8}$`)
)

// quickSearchTerms splits a quick search into the words and quoted phrases
// that must all match.
func quickSearchTerms(query string) []string {
	var terms []string
	add := func(part string) {
		if part == "" {
			return
		}
		if len(part) >= 2 && part[0] == '"' && part[len(part)-1] == '"' {
			part = part[1 : len(part)-1]
		}
		terms = append(terms, part)
	}
	last := 0
	for _, m := range quickSearchSplit.FindAllStringSubmatchIndex(query, -1) {
		add(query[last:m[0]])
		if m[2] >= 0 {
			add(query[m[2]:m[3]])
		}
		last = m[1]
	}
	add(query[last:])
	return terms
}

// quickSearchContains is the desktop's `value LIKE '%term%'` over normalized
// text, where % and _ in the term are wildcards.
func quickSearchContains(term string) func(string) bool {
	needle := savedSearchNormalize(term)
	if !strings.ContainsAny(needle, "%_") {
		return func(value string) bool { return strings.Contains(savedSearchNormalize(value), needle) }
	}
	pattern := strings.NewReplacer("%", ".*", "_", ".").Replace(regexp.QuoteMeta(needle))
	like := regexp.MustCompile("(?s)" + pattern)
	return func(value string) bool { return like.MatchString(savedSearchNormalize(value)) }
}

// localQuickSearch returns the keys the desktop's default quick search
// (qmode=titleCreatorYear) selects: every term is a substring of a title,
// publication title, short title, court, citation key, year or creator name,
// or is the item's key. Only top-level items match, except a child named by
// its key; outside a /top list that child's other terms may match its parent.
func localQuickSearch(ctx context.Context, db *store.Store, query, qmode string, topOnly bool) ([]string, error) {
	if qmode != "" && qmode != "titleCreatorYear" {
		// "everything" also searches attachment full text through Zotero's own
		// word index, which the mirror cannot reproduce.
		return nil, preconditionErr(fmt.Errorf("qmode=%s requires the live API; local item reads cannot reproduce this search", qmode))
	}
	rows, err := db.QueryItemsContext(ctx, store.ItemQuery{})
	if err != nil {
		return nil, fmt.Errorf("local item query: %w", err)
	}
	items := make([]*savedSearchItem, 0, len(rows))
	byKey := make(map[string]*savedSearchItem, len(rows))
	for _, raw := range rows {
		if it, ok := decodeSavedSearchItem(raw); ok {
			items = append(items, it)
			byKey[it.key] = it
		}
	}

	var fields []string
	for _, name := range []string{"title", "publicationTitle", "shortTitle"} {
		fields = append(fields, savedSearchTextFields[name]...)
	}
	fields = append(fields, "court", "citationKey")

	terms := quickSearchTerms(query)
	matchers := make([]func(*savedSearchItem) bool, len(terms))
	keyTerms := make(map[string]bool)
	for i, term := range terms {
		if quickSearchKey.MatchString(term) {
			keyTerms[term] = true
		}
		contains := quickSearchContains(term)
		// Only digits and LIKE wildcards can match a year, and only a term of
		// at most four characters unless one of them is "%". Reading the year
		// decodes the item again, so no other term asks for it.
		yearTerm := strings.Trim(term, "0123456789%_") == "" && (len(term) <= 4 || strings.Contains(term, "%"))
		matchers[i] = func(it *savedSearchItem) bool {
			if it.key == term {
				return true
			}
			for _, field := range fields {
				if value, ok := it.fields[field]; ok && contains(value) {
					return true
				}
			}
			for _, creator := range it.creators {
				if contains(creator.name) {
					return true
				}
			}
			if !yearTerm {
				return false
			}
			year := localItemYear(it)
			return year != "" && contains(year)
		}
	}

	keys := []string{}
item:
	for _, it := range items {
		if it.isChild() && !keyTerms[it.key] {
			continue
		}
		for _, matches := range matchers {
			if matches(it) {
				continue
			}
			if parent := byKey[it.parent]; topOnly || !it.canHaveParentLink() || parent == nil || !matches(parent) {
				continue item
			}
		}
		keys = append(keys, it.key)
	}
	return keys, nil
}

// localItemYear is the year Zotero's quick search reads: that of the parsed
// date, or "" when the item has no date this mirror can parse.
func localItemYear(it *savedSearchItem) string {
	var row struct {
		Meta struct {
			ParsedDate string `json:"parsedDate"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(it.raw, &row); err == nil && len(row.Meta.ParsedDate) >= 4 {
		return row.Meta.ParsedDate[:4]
	}
	for _, field := range []string{"date", "dateDecided", "dateEnacted", "issueDate"} {
		if date, ok := savedSearchItemDate(it.fields[field]); ok {
			return date[:4]
		}
	}
	return ""
}

// localItemFilters parses the itemType and tag parameters into store filters,
// in the order the desktop applies them. Tags match as Zotero matches them:
// ignoring case, accents, and quote and dash forms.
func localItemFilters(ctx context.Context, db *store.Store, itemType, tag string) ([]store.ItemFilter, error) {
	var filters []store.ItemFilter
	if itemType != "" {
		names, err := db.ItemTypeNames(ctx)
		if err != nil {
			return nil, fmt.Errorf("reading local item types: %w", err)
		}
		values, negate := parseSearchSyntax(itemType)
		filter := store.ItemFilter{Negate: negate}
		for _, v := range values {
			// Never nil: an unknown type must encode as [], because SQL reads
			// the JSON null as a value and would drop every row of a negation.
			spellings := []string{}
			for _, name := range names {
				if strings.EqualFold(name, v) {
					spellings = append(spellings, name)
				}
			}
			filter.Terms = append(filter.Terms, spellings)
		}
		filters = append(filters, filter)
	}
	if tag == "" {
		return filters, nil
	}
	names, err := db.ItemTagNames(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading local tag names: %w", err)
	}
	spellings := make(map[string][]string, len(names))
	for _, name := range names {
		folded := savedSearchNormalize(name)
		spellings[folded] = append(spellings[folded], name)
	}
	values, negate := parseSearchSyntax(tag)
	filter := store.ItemFilter{Tag: true, Negate: negate}
	for _, v := range values {
		filter.Terms = append(filter.Terms, spellings[savedSearchNormalize(v)])
	}
	return append(filters, filter), nil
}

// parseSearchSyntax splits one Zotero API search parameter: a leading "-"
// negates, `\-` is a literal leading dash, and "||" separates alternatives
// (buildSearchFromSearchSyntax in the desktop's server_localAPI.js).
func parseSearchSyntax(value string) (terms []string, negate bool) {
	value, negate = strings.CutPrefix(value, "-")
	if strings.HasPrefix(value, `\-`) {
		value = value[1:]
	}
	terms = strings.Split(value, "||")
	for i := range terms {
		terms[i] = strings.TrimSpace(terms[i])
	}
	return terms, negate
}

// parseItemListPath classifies a Zotero API path as an item-list endpoint and
// extracts the collection key, parent key, and top-level flag. Recognizes
// /items, /items/top, /collections/{key}/items[/top], and
// /items/{key}/children (scoped to a parent's child items)..
func parseItemListPath(path string) (collectionKey, parentKey string, topOnly, isList bool) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case len(segs) == 1 && segs[0] == "items":
		return "", "", false, true
	case len(segs) == 2 && segs[0] == "items" && segs[1] == "top":
		return "", "", true, true
	case len(segs) == 3 && segs[0] == "items" && segs[2] == "children":
		return "", segs[1], false, true
	case len(segs) >= 3 && segs[0] == "collections" && segs[2] == "items":
		return segs[1], "", len(segs) >= 4 && segs[3] == "top", true
	}
	return "", "", false, false
}

// Ensure time import is used (compilation guard).
var _ = time.Now
