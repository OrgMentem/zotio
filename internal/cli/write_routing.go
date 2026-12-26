// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Hybrid write routing. The Zotero local API is read-only, so when the CLI is
// pointed at it, mutating commands route to the Web API (api.zotero.org) while reads
// stay local. resolveWebWriteBase builds the Web API base for the configured key;
// fetchZoteroUserID resolves the numeric user ID once (cached to config).

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"zotio/internal/config"
	"zotio/internal/connector"
)

// zoteroWebAPIBase is the Zotero Web API root. A package var so tests can point the
// write-routing resolver at an httptest server.
var zoteroWebAPIBase = "https://api.zotero.org"

var connectorPing = func(ctx context.Context, c *connector.Client) error {
	return c.Ping(ctx)
}

// connectorBaseFromAPIBase maps the configured local data API base
// (http://localhost:23119/api/users/0) to the desktop Connector API root.
func connectorBaseFromAPIBase(baseURL string) (string, bool) {
	if !isLocalZoteroAPI(baseURL) {
		return "", false
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return "", false
	}
	return strings.ToLower(parsed.Scheme) + "://" + parsed.Host + "/connector", true
}

// errDemoConnector refuses the desktop connector in demo mode. The demo config
// points at the default local base, where the user's real Zotero answers, and
// the connector needs no key, so nothing else would stop a demo create from
// landing in the real library.
var errDemoConnector = errors.New("demo mode (ZOTIO_DEMO) never uses the desktop connector, which would reach your real library; unset ZOTIO_DEMO first")

// newConnector returns a desktop Connector API client for a local Zotero base URL.
func (f *rootFlags) newConnector() (*connector.Client, error) {
	if demoActive() {
		return nil, preconditionErr(errDemoConnector)
	}
	cfg, err := config.Load(f.configPath)
	if err != nil {
		return nil, configErr(err)
	}
	if f.group != "" {
		cfg.BaseURL = rewriteLibraryPrefix(cfg.BaseURL, f.group)
	}
	base, ok := connectorBaseFromAPIBase(cfg.BaseURL)
	if !ok {
		return nil, fmt.Errorf("the desktop connector is only available with a local Zotero base URL")
	}
	c := connector.New(base, f.timeout)
	f.observeJournalConnectorWrites(c)
	return c, nil
}

const (
	// connectorRecordTime is what one record of a batch may take. Zotero 11
	// needs 55 to 70 ms on a fast machine.
	connectorRecordTime = 250 * time.Millisecond
	// slowImportRecords is the size from which an import announces its wait.
	slowImportRecords = 200
)

// allowConnectorTime extends the deadline of a connector client for a save of
// many records. Zotero answers only after the last one, and giving up earlier
// leaves every record with an unknown outcome while Zotero goes on saving. A
// --timeout that the user chose stays.
func (f *rootFlags) allowConnectorTime(c *connector.Client, records int) {
	if !f.timeoutChosen {
		c.HTTP.Timeout += time.Duration(records) * connectorRecordTime
	}
}

// webRouteCause records WHY the Web API uploader was selected. It is captured
// at the moment of the decision because the decision is not recoverable from
// later state: re-probing the connector to explain an earlier routing choice
// reports what is true NOW, which can contradict what actually happened. A
// desktop that finished starting between the two probes turned an automatic
// fallback into a report that the operator had forced --via web.
type webRouteCause int

const (
	// webRouteCauseNone: the connector carried the write, so nothing to explain.
	webRouteCauseNone webRouteCause = iota
	// webRouteCauseExplicitWeb: the operator passed --via web.
	webRouteCauseExplicitWeb
	// webRouteCauseGroup: a group target, which the connector has no parameter for.
	webRouteCauseGroup
	// webRouteCauseNonLocalBase: the configured base is not a local Zotero API.
	webRouteCauseNonLocalBase
	// webRouteCauseConnectorUnavailable: a local base whose connector did not
	// answer. The classified reason travels in createRoute.detail.
	webRouteCauseConnectorUnavailable
)

// createRoute is the immutable record of one item-creation routing decision.
type createRoute struct {
	via    string
	cause  webRouteCause
	detail string
}

// resolveCreateVia chooses the item-creation write route. --via affects only
// create operations; updates/deletes/tags keep using the Web API write path.
func (f *rootFlags) resolveCreateVia(ctx context.Context, collectionRequested bool) (string, error) {
	route, err := f.resolveCreateRoute(ctx, collectionRequested)
	return route.via, err
}

// resolveCreateRoute is resolveCreateVia plus the reason for the choice, for
// callers that must explain the routing rather than merely follow it.
func (f *rootFlags) resolveCreateRoute(ctx context.Context, collectionRequested bool) (createRoute, error) {
	switch f.via {
	case "", "auto":
		cfg, err := config.Load(f.configPath)
		if err != nil {
			return createRoute{}, configErr(err)
		}
		if writeGroupID(cfg, f.group) != "" {
			// The desktop connector has no group parameter; keep group writes on Web API.
			return createRoute{via: "web", cause: webRouteCauseGroup}, nil
		}
		if !isLocalZoteroAPI(cfg.BaseURL) {
			return createRoute{via: "web", cause: webRouteCauseNonLocalBase}, nil
		}
		conn, err := f.newConnector()
		if errors.Is(err, errDemoConnector) {
			return createRoute{}, err
		}
		if err != nil {
			return createRoute{via: "web", cause: webRouteCauseNonLocalBase}, nil
		}
		if err := connectorPing(ctx, conn); err != nil {
			return createRoute{
				via:    "web",
				cause:  webRouteCauseConnectorUnavailable,
				detail: describeConnectorPingFailure(ctx, err),
			}, nil
		}
		return createRoute{via: "connector", cause: webRouteCauseNone}, nil
	case "web":
		return createRoute{via: "web", cause: webRouteCauseExplicitWeb}, nil
	case localWriteVia:
		return createRoute{via: localWriteVia}, nil
	case "connector":
		cfg, err := config.Load(f.configPath)
		if err != nil {
			return createRoute{}, configErr(err)
		}
		if writeGroupID(cfg, f.group) != "" {
			return createRoute{}, fmt.Errorf("--via connector cannot honor --group or a group base URL; use --via web for group writes")
		}
		conn, err := f.newConnector()
		if errors.Is(err, errDemoConnector) {
			return createRoute{}, err
		}
		if err != nil {
			return createRoute{}, fmt.Errorf("--via connector requires a local Zotero base URL")
		}
		if err := connectorPing(ctx, conn); err != nil {
			return createRoute{}, preconditionErr(fmt.Errorf("--via connector set but desktop Zotero is not reachable on :23119: %w", err))
		}
		return createRoute{via: "connector", cause: webRouteCauseNone}, nil
	default:
		return createRoute{}, fmt.Errorf("invalid --via value %q: must be auto, connector, web, or local", f.via)
	}
}

var errMissingWriteKey = errors.New("writes require a Zotero Web API key: run zotio auth set-token --stdin or set ZOTERO_API_KEY; with Zotero 10, zotio auth local and --via local need no key")

// writeGroupID names the group library a write belongs to: the --group selector,
// or the group a base URL such as http://localhost:23119/api/groups/123 names.
// Reads follow that base, so a write that ignored it would land in the personal
// library.
func writeGroupID(cfg *config.Config, group string) string {
	if group != "" || cfg == nil {
		return group
	}
	if kind, id, ok := baseURLLibraryPrefix(cfg.BaseURL); ok && kind == "groups" {
		return id
	}
	return ""
}

// resolveWebWriteBase returns the Web API base URL writes should target.
// A missing key is a precondition failure with credential setup guidance.
// For a group the path needs only the group ID; for a personal library it needs
// the configured user ID override, a key-bound cached ID, or a keys/current
// lookup that is persisted to config.
func resolveWebWriteBase(ctx context.Context, cfg *config.Config, group string, timeout time.Duration) (string, error) {
	if cfg == nil || cfg.AuthHeader() == "" {
		return "", preconditionErr(errMissingWriteKey)
	}
	if group = writeGroupID(cfg, group); group != "" {
		return zoteroWebAPIBase + "/groups/" + group, nil
	}
	id := cfg.UserID
	if id == "" {
		resolved, err := fetchZoteroUserID(ctx, cfg, timeout)
		if err != nil {
			return "", err
		}
		id = resolved
		_ = cfg.SaveUserID(id) // best-effort cache; re-resolved next run if it fails
	}
	return zoteroWebAPIBase + "/users/" + id, nil
}

// resolveWebWriteBaseWithoutPersist resolves the Web API base for the personal
// library without persisting the resolved user ID. This is the read-only path
// (e.g. items bibliography via newWebReadClient): persisting would be a whole-file
// config save outside the installation writer lock, so two concurrent reads can
// race their saves and a concurrent auth/profile/config writer's unrelated fields
// can be clobbered by a stale snapshot. Atomic temp+rename prevents torn files,
// not lost updates. Only an apply (--yes without --dry-run) uses
// resolveWebWriteBase, which persists, so every preview resolves via this one.
func resolveWebWriteBaseWithoutPersist(ctx context.Context, cfg *config.Config, group string, timeout time.Duration) (string, error) {
	if cfg == nil || cfg.AuthHeader() == "" {
		return "", nil
	}
	if group = writeGroupID(cfg, group); group != "" {
		return zoteroWebAPIBase + "/groups/" + group, nil
	}
	id := cfg.UserID
	if id == "" {
		resolved, err := fetchZoteroUserID(ctx, cfg, timeout)
		if err != nil {
			return "", err
		}
		id = resolved
		// Use the resolved ID for this invocation only. Persisting would be a
		// whole-file save outside the installation writer lock, so keep it
		// in-memory. Intentionally not calling cfg.SaveUserID here.
		cfg.CacheUserID(id)
	}
	return zoteroWebAPIBase + "/users/" + id, nil
}

// keyMetadataStatusError is a non-200 answer from keys/current.
type keyMetadataStatusError struct{ status int }

func (e *keyMetadataStatusError) Error() string {
	return fmt.Sprintf("keys/current returned HTTP %d", e.status)
}

// routeResolutionErr classifies a failure to resolve the Web write route:
// 401/403 from keys/current is an auth failure (exit 4); any other failure
// (transport, 429, 5xx) is a precondition (exit 9) with a recovery hint.
func routeResolutionErr(err error) error {
	var coded *cliError
	if errors.As(err, &coded) {
		return err
	}
	wrapped := fmt.Errorf("could not resolve Zotero Web API write route: %w", err)
	var statusErr *keyMetadataStatusError
	if errors.As(err, &statusErr) && (statusErr.status == http.StatusUnauthorized || statusErr.status == http.StatusForbidden) {
		return authErr(wrapped)
	}
	return preconditionErr(fmt.Errorf("%w; cannot reach the Zotero Web API to resolve your user ID; check the network, or set ZOTERO_USER_ID", wrapped))
}

const maxKeyMetadataResponseBytes int64 = 1 << 20

func fetchCurrentKeyMetadata(ctx context.Context, cfg *config.Config, timeout time.Duration) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, zoteroWebAPIBase+"/keys/current", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Zotero-API-Key", cfg.AuthHeader())
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	client := sameOriginExternalFetchHTTPClient(&http.Client{Timeout: timeout}, false)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &keyMetadataStatusError{status: resp.StatusCode}
	}
	body, err := readCappedExternalBody(resp.Body, maxKeyMetadataResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("reading keys/current response: %w", err)
	}
	return body, nil
}

// userIDCache memoizes resolved user IDs for the life of the process, keyed by
// API origin plus a hash of the credential, so repeated previews (and the
// workflow/MCP in-process runs) do not hit keys/current every time. The key
// itself is never stored or logged; persistence stays apply-only.
var userIDCache sync.Map // string -> string

func userIDCacheKey(cfg *config.Config) string {
	return zoteroWebAPIBase + "|" + cfg.APIKeyFingerprint()
}

// fetchZoteroUserID resolves the numeric Zotero user ID for the configured key via
// the Web API keys/current endpoint, memoized in-process.
func fetchZoteroUserID(ctx context.Context, cfg *config.Config, timeout time.Duration) (string, error) {
	cacheKey := userIDCacheKey(cfg)
	if v, ok := userIDCache.Load(cacheKey); ok {
		return v.(string), nil
	}
	body, err := fetchCurrentKeyMetadata(ctx, cfg, timeout)
	if err != nil {
		return "", fmt.Errorf("resolving Zotero user ID: %w", err)
	}
	var meta struct {
		UserID json.Number `json:"userID"`
	}
	if err := json.Unmarshal(body, &meta); err != nil {
		return "", fmt.Errorf("parsing keys/current response: %w", err)
	}
	if meta.UserID.String() == "" {
		return "", fmt.Errorf("keys/current returned no userID")
	}
	userIDCache.Store(cacheKey, meta.UserID.String())
	return meta.UserID.String(), nil
}

// keyGroupWriteAccess reports whether the configured API key can WRITE to the
// given group, read from /keys/current access. This is the accurate writability
// signal for `groups inspect`: the group's editing *policy* (data.libraryEditing)
// is near-always non-empty and does not reflect the key's per-group permission.
// known=false when there is no key or the lookup fails, so callers report
// "unknown" rather than over-claiming write access.
func keyGroupWriteAccess(ctx context.Context, cfg *config.Config, timeout time.Duration, groupID string) (canWrite bool, known bool) {
	if cfg == nil || cfg.AuthHeader() == "" {
		return false, false
	}
	body, err := fetchCurrentKeyMetadata(ctx, cfg, timeout)
	if err != nil {
		return false, false
	}
	var payload struct {
		Access struct {
			Groups map[string]struct {
				Write bool `json:"write"`
			} `json:"groups"`
		} `json:"access"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return false, false
	}
	if g, ok := payload.Access.Groups[groupID]; ok {
		return g.Write, true
	}
	if all, ok := payload.Access.Groups["all"]; ok {
		return all.Write, true
	}
	return false, true
}
