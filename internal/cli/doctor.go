// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"zotio/internal/client"
	"zotio/internal/cliutil"
	"zotio/internal/config"
	"zotio/internal/store"
	"zotio/internal/update"

	"github.com/spf13/cobra"
)

// isLocalZoteroAPI reports whether baseURL points at the Zotero desktop app's
// local HTTP server. The local connector does not require an API key, so doctor
// downgrades the missing-key check from ERROR to OK when this returns true.
func isLocalZoteroAPI(baseURL string) bool {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	if parsed.Port() != "23119" {
		return false
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

// looksLikeDoctorInterstitial reports whether the response body matches a known
// bot-detection challenge page (Cloudflare, Akamai, Vercel, AWS WAF, DataDome,
// PerimeterX). Only fires on the doctor probe — used to distinguish "transport
// reached the wall" from "transport failed entirely." Returns the vendor name
// when matched, or empty string when no match.
//
// Markers are anchored to <title> or vendor-specific strings to avoid
// false-positives on benign content. For example, a recipe titled "Just A
// Moment of Pause Cookies" must NOT match the Cloudflare challenge marker;
// only "<title>just a moment" (the actual interstitial title) does.
func looksLikeDoctorInterstitial(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	limit := len(body)
	if limit > 8192 {
		limit = 8192
	}
	prefix := strings.ToLower(string(body[:limit]))
	if !strings.Contains(prefix, "<title") {
		// Every bot interstitial we recognize sets a <title>; bodies without
		// one are body-only API responses, not challenge pages.
		return ""
	}
	switch {
	case strings.Contains(prefix, "<title>just a moment") || // CF JS challenge
		strings.Contains(prefix, "challenges.cloudflare.com") || // CF Turnstile
		(strings.Contains(prefix, "attention required") && strings.Contains(prefix, "cloudflare")):
		return "Cloudflare"
	case strings.Contains(prefix, "akamai") && (strings.Contains(prefix, "request unsuccessful") || strings.Contains(prefix, "access denied")):
		return "Akamai"
	case strings.Contains(prefix, "x-vercel-mitigated") || strings.Contains(prefix, "x-vercel-challenge-token") ||
		(strings.Contains(prefix, "vercel") && strings.Contains(prefix, "challenge")):
		return "Vercel"
	case strings.Contains(prefix, "request blocked") && strings.Contains(prefix, "aws waf"):
		return "AWS WAF"
	case strings.Contains(prefix, "datadome") && (strings.Contains(prefix, "blocked") || strings.Contains(prefix, "captcha") || strings.Contains(prefix, "challenge")):
		return "DataDome"
	case strings.Contains(prefix, "perimeterx") || strings.Contains(prefix, "px-captcha"):
		return "PerimeterX"
	}
	return ""
}

func newDoctorCmd(flags *rootFlags) *cobra.Command {
	var failOn string
	// --ensure-live probes (and with --launch, starts
	// + waits for) the Zotero desktop local API — the remediation other commands
	// point at when a live_local_api precondition is unmet. Exits 9 if unreachable.
	var ensureLiveFlag bool
	var launchFlag bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check CLI health",
		Long: `Check CLI health.

When [updates].check is enabled, doctor also checks zotio's public GitHub
releases feed at most once a day.`,
		Example: `  zotio doctor
  zotio doctor --json
  zotio doctor --fail-on stale`,
		// Diagnostics/setup: never gated by registry preflight preconditions.
		Annotations: map[string]string{"zotio:preflight": "skip"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateDoctorFailOn(failOn); err != nil {
				return err
			}
			if ensureLiveFlag || launchFlag {
				if failOn != "" {
					return usageErr(fmt.Errorf("--fail-on judges the full report, which --ensure-live and --launch replace; run them as two commands"))
				}
				return ensureLive(cmd, flags, launchFlag)
			}
			report := map[string]any{}

			// Check config
			redactedBaseURL := ""
			cfg, err := config.Load(flags.configPath)
			if err != nil {
				report["config"] = fmt.Sprintf("error: %s", err)
			} else {
				report["config"] = "ok"
				redactedBaseURL = cliutil.RedactURL(cfg.BaseURL)
				report["config_path"] = cfg.Path
				report["base_url"] = redactedBaseURL
				if flags.libraryScopeErr != nil {
					report["config"] = fmt.Sprintf("error: %s", flags.libraryScopeErr)
				}
			}

			// Check auth. Zotero's local desktop API (localhost:23119) does not
			// require a key; only api.zotero.org and group-library access do.
			authConfigured := false
			localAPI := cfg != nil && isLocalZoteroAPI(cfg.BaseURL)
			if cfg != nil {
				header := cfg.AuthHeader()
				if header == "" {
					if localAPI {
						report["auth"] = "not required"
						report["auth_hint"] = "local Zotero API at " + redactedBaseURL + " accepts requests without a key"
					} else {
						report["auth"] = "not configured"
						report["auth_hint"] = "export ZOTERO_API_KEY=<your-key> (only needed for the web API at api.zotero.org)"
					}
				} else {
					authConfigured = true
					report["auth"] = "configured"
					report["auth_source"] = cfg.AuthSource
					if cfg.CredentialSource == "credentials file" {
						report["auth_source"] = cfg.CredentialSource
						if path, _, err := cfg.CredentialDestination(); err == nil {
							report["credentials_path"] = path
						}
					}
				}
			}

			// A read probe does not establish write permission.
			switch {
			case demoActive():
				report["writes"] = "unavailable in demo mode (ZOTIO_DEMO)"
			case localAPI && authConfigured:
				report["writes"] = "Web API key configured (reads stay local; key and write permission not checked)"
			case localAPI:
				report["writes"] = "Web API writes need ZOTERO_API_KEY; see local_writes for --via local"
			case authConfigured:
				report["writes"] = "Web API key configured (write permission not checked)"
			default:
				report["writes"] = "needs ZOTERO_API_KEY (Web API)"
			}
			// surface desktop connector reachability separately from Web API writes.
			if localAPI && !demoActive() {
				addDoctorLocalWritesReport(cmd.Context(), report, flags, cfg.BaseURL)
				conn, err := flags.newConnector()
				switch {
				case err != nil || connectorPing(cmd.Context(), conn) != nil:
					report["desktop_connector"] = "not reachable (creates use the Web API)"
				case writeGroupID(cfg, flags.group) != "":
					report["desktop_connector"] = "reachable (group creates use the Web API)"
				default:
					report["desktop_connector"] = "reachable (local-first create; stored attachments only for items created in the same connector session)"
					if !authConfigured {
						report["writes"] = "personal-library creates available through the connector; " + report["writes"].(string)
					}
				}
			}

			// Where Zotero desktop itself keeps attachment FILES. A stored
			// upload through the Web API always lands in Zotero's cloud
			// storage, so a desktop configured for WebDAV means those uploads
			// are refused rather than silently misrouted.
			if demoActive() {
				report["file_storage"] = "not checked (demo mode never reads Zotero profiles)"
				if localAPI {
					report["desktop_connector"] = "not checked (demo mode never contacts Zotero)"
				}
			} else {
				addDoctorFileStorageReport(cmd.Context(), report, flags)
			}

			// Check auth environment variables
			authEnvSet := []string{}
			authEnvRequiredMissing := []string{}
			authEnvInfo := []string{}
			if strings.TrimSpace(os.Getenv("ZOTERO_API_KEY")) != "" {
				authEnvSet = append(authEnvSet, "ZOTERO_API_KEY")
			} else if authConfigured {
				authSource, _ := report["auth_source"].(string)
				if authSource == "" {
					authSource = "config"
				}
				if path, ok := report["credentials_path"].(string); ok {
					authSource += " (" + path + ")"
				}
				authEnvInfo = append(authEnvInfo, "credentials available from "+authSource)
			} else if !localAPI {
				authEnvRequiredMissing = append(authEnvRequiredMissing, "ZOTERO_API_KEY")
			}
			switch {
			case len(authEnvRequiredMissing) > 0:
				report["env_vars"] = "ERROR missing required: " + strings.Join(authEnvRequiredMissing, ", ")
			case len(authEnvInfo) > 0 && authConfigured:
				report["env_vars"] = "OK " + strings.Join(authEnvInfo, "; ")
			case len(authEnvInfo) > 0:
				report["env_vars"] = "INFO " + strings.Join(authEnvInfo, "; ")
			case localAPI && len(authEnvSet) == 0:
				report["env_vars"] = "OK key optional for local Zotero API"
			default:
				report["env_vars"] = fmt.Sprintf("OK %d/%d available", len(authEnvSet), 1)
			}

			// Check API connectivity and validate credentials.
			//
			// The doctor uses the same client every other command uses --
			// flags.newClient() returns a *client.Client wrapping whatever
			// transport the spec declared (Surf for browser-chrome, stdlib
			// for standard). A separate stdlib http.Client would silently
			// bypass that choice and report false negatives against
			// Cloudflare-fronted, Akamai-fronted, or otherwise bot-detected
			// sites. By going through flags.newClient(), the doctor's
			// reachability verdict matches what real commands experience.
			if demoActive() {
				report["api"] = "not checked (demo mode never contacts Zotero; unset ZOTIO_DEMO to check it)"
			} else if cfg != nil && cfg.BaseURL != "" {
				c, clientErr := flags.newClient()
				if clientErr != nil {
					report["api"] = fmt.Sprintf("client init error: %s", clientErr)
				} else {
					// Use the same uncached read for both verdicts. A second
					// response cannot tell us why the first read was refused.
					c.NoCache = true
					blocked := false
					reachBody, reachErr := c.GetContext(cmd.Context(), doctorAPIProbePath, map[string]string{"limit": "1"})
					var reachAPIErr *client.APIError
					switch {
					case reachErr == nil:
						// A 200 may be HTML or JSON null. Check the list first:
						// an item's own text can contain an interstitial title.
						if page, err := decodeListPage[*struct{}](reachBody, doctorAPIProbePath); err == nil && !slices.Contains(page, nil) {
							report["api"] = "reachable"
						} else if vendor := looksLikeDoctorInterstitial(reachBody); vendor != "" {
							report["api"] = fmt.Sprintf("error: blocked by %s interstitial — the configured transport reached the wall. Try a different network, wait for the IP-level rate limit to clear, or check that the browser-chrome transport is bound correctly.", vendor)
							blocked = true
						} else {
							report["api"] = "error: expected an items array from /items?limit=1"
							blocked = true
						}
					case errors.As(reachErr, &reachAPIErr):
						// Non-2xx from the server. Inspect the response body for
						// a known interstitial first; otherwise report the status.
						status := reachAPIErr.StatusCode
						if vendor := looksLikeDoctorInterstitial([]byte(reachAPIErr.Body)); vendor != "" {
							report["api"] = fmt.Sprintf("error: blocked by %s interstitial (HTTP %d) — the configured transport reached the wall.", vendor, status)
							blocked = true
						} else {
							report["api"] = doctorAPIStatusReport(status)
						}
					default:
						// Network-level failure: DNS, connection refused, TLS,
						// transport init, etc. The transport itself didn't
						// connect.
						report["api"] = fmt.Sprintf("unreachable: %s", reachErr)
					}

					switch {
					case reachErr != nil && reachAPIErr == nil:
						if authConfigured {
							report["credentials"] = "skipped (API unreachable)"
						}
					case blocked:
						if authConfigured {
							report["credentials"] = "skipped (no usable API response)"
						}
					default:
						// CheckBaseURL allows only the Web API over HTTPS. The
						// client never sends a Web key to HTTP loopback bases.
						webAPI := strings.HasPrefix(strings.ToLower(c.BaseURL), "https://")
						if msg := doctorCredentialReport(reachAPIErr, authConfigured, localAPI, webAPI); msg != "" {
							report["credentials"] = msg
							if webAPI && authConfigured && doctorCheckFailed(msg) {
								report["writes"] = "unavailable (the Web API rejected the key for this library)"
							}
						}
					}
				}
			} else if cfg != nil && cfg.BaseURL == "" {
				report["api"] = "not configured (set base_url in config file)"
			}
			// Cache health: only reported when this CLI has a local store.
			// Surfaces rows + last_synced_at per resource, schema version,
			// and a fresh/stale/unknown verdict so agents can introspect
			// whether to trust the cached data before issuing queries.
			if err := cmd.Context().Err(); err != nil {
				return err
			}
			var cacheReport map[string]any
			if flags.libraryScopeErr != nil {
				// No library, so no mirror: the personal one would be a guess.
				cacheReport = map[string]any{"status": "unknown", "hint": "Correct the configuration first; it names no library whose cache can be checked."}
			} else {
				cacheReport = collectCacheReport(cmd.Context(), "")
			}
			if flags.groupFromBase {
				if notice := legacyGroupMirrorNotice(flags.group); notice != "" {
					cacheReport["hint"] = notice
				}
			}
			report["cache"] = cacheReport
			report["updates"] = collectUpdateReport(cmd.Context(), cfg)

			report["version"] = version
			// surface which library this invocation targets so
			// "which library am I on" is answerable; db_path already reflects it.
			if gid := activeGroupIDLocked(); flags.libraryScopeErr != nil {
				report["library"] = "unknown"
			} else if gid != "" {
				report["library"] = "group:" + gid
			} else {
				report["library"] = "personal"
			}

			// Every probe a stop cut short reads as an unreachable service, so
			// the report would be wrong: print none.
			if err := cmd.Context().Err(); err != nil {
				return err
			}
			report["status"] = doctorOverallStatus(report)

			if flags.asJSON {
				if err := printJSONFiltered(cmd.OutOrStdout(), report, flags); err != nil {
					return err
				}
				if err := cacheReportDegradedError(cacheReport); err != nil {
					return err
				}
				return doctorExitForFailOn(failOn, report)
			}

			// Human-readable output with color
			w := cmd.OutOrStdout()
			for _, ck := range doctorChecks {
				v, ok := report[ck.key]
				if !ok {
					continue
				}
				s := fmt.Sprintf("%v", v)
				indicator := green("OK")
				switch {
				case strings.HasPrefix(s, "INFO"):
					indicator = yellow("INFO")
				case strings.HasPrefix(s, "WARN"):
					indicator = yellow("WARN")
				case strings.HasPrefix(s, "OK"):
					// The rest of the line can hold paths, which are not verdicts.
				case strings.HasPrefix(s, "optional"):
					// Optional-auth CLI with no key set — informational, not a failure.
					indicator = yellow("INFO")
				case doctorCheckFailed(s) || strings.Contains(s, "not configured"):
					indicator = red("FAIL")
				case s == "not required":
					// Public APIs: no auth needed is a healthy state, not a warning.
					indicator = green("OK")
				case strings.Contains(s, "not ") || strings.Contains(s, "skipped") || strings.Contains(s, "inferred"):
					indicator = yellow("WARN")
				}
				fmt.Fprintf(w, "  %s %s: %s\n", indicator, ck.label, s)
			}
			// Print info keys without status indicator
			for _, key := range []string{"config_path", "base_url", "writes", "local_writes", "file_storage", "library", "auth_source", "version"} {
				if v, ok := report[key]; ok {
					fmt.Fprintf(w, "  %s: %v\n", key, v)
				}
				if key != "file_storage" {
					continue
				}
				// Subordinate to the file_storage line rather than independent
				// checks, mirroring renderCacheReport's db_path/hint indentation:
				// the profile the verdict came from, then the remediation hint
				// when the setup is ambiguous or a refusal needs a workaround.
				// Both exist in the JSON envelope already; without this they
				// were invisible in human output.
				if profile, ok := report["file_storage_profile"].(string); ok && profile != "" {
					// Already sanitized where the report map is built.
					fmt.Fprintf(w, "    profile: %s\n", profile)
				}
				if hint, ok := report["file_storage_hint"].(string); ok && hint != "" {
					// Not sanitized at the source; the hint text can embed a
					// WebDAV host pulled from another application's config.
					fmt.Fprintf(w, "    hint: %s\n", sanitizeForTerminal(hint))
				}
			}
			// Print auth setup hints (indented under Auth line)
			if hint, ok := report["auth_hint"]; ok {
				fmt.Fprintf(w, "  hint: %v\n", hint)
			}
			// Cache section: render after the primary health block so it
			// sits next to version info, mirroring the JSON report layout.
			if cacheAny, ok := report["cache"]; ok {
				if cacheRep, ok := cacheAny.(map[string]any); ok {
					renderCacheReport(w, cacheRep)
					if warnings, ok := cacheRep["warnings"].([]string); ok {
						for _, warning := range warnings {
							fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning)
						}
					}
				}
			}
			if err := cacheReportDegradedError(cacheReport); err != nil {
				return err
			}
			return doctorExitForFailOn(failOn, report)
		},
	}
	cmd.Flags().StringVar(&failOn, "fail-on", "", "Exit non-zero when a health level is reached: stale (exit 12 when the cache is stale, 11 on an error) or error (exit 11). Default is never.")
	cmd.Flags().BoolVar(&ensureLiveFlag, "ensure-live", false, "Check the Zotero desktop local API is reachable; exit 9 if not. Prints {\"status\":\"reachable\"} under --json instead of the full report")
	cmd.Flags().BoolVar(&launchFlag, "launch", false, "With --ensure-live, launch Zotero and wait up to 15s for the local API")
	return cmd
}

// doctorCredentialReport interprets the uncached library read. A 401/403
// is an error: every sync and read through this configuration will fail the
// same way. Any other outcome that is not a success is "unverified", not an
// error, because it says nothing about the credential itself.
func doctorCredentialReport(apiErr *client.APIError, keyConfigured, localAPI, webAPI bool) string {
	if apiErr == nil {
		if keyConfigured && webAPI {
			return "OK accepted by the API"
		}
		return ""
	}
	switch apiErr.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		switch {
		case localAPI:
			return fmt.Sprintf("error: the Zotero local API refused a library read (HTTP %d); enable Settings -> Advanced -> 'Allow other applications to communicate with Zotero'", apiErr.StatusCode)
		case !webAPI:
			return fmt.Sprintf("error: the loopback API refused a library read (HTTP %d); no Web API key was sent", apiErr.StatusCode)
		case keyConfigured:
			return fmt.Sprintf("error: the API key was rejected (HTTP %d); it is invalid, revoked, or cannot read this library", apiErr.StatusCode)
		default:
			return fmt.Sprintf("error: the API refused a library read with no key configured (HTTP %d); set ZOTERO_API_KEY", apiErr.StatusCode)
		}
	}
	return fmt.Sprintf("INFO unverified (HTTP %d on %s?limit=1)", apiErr.StatusCode, doctorAPIProbePath)
}

func collectUpdateReport(ctx context.Context, cfg *config.Config) string {
	currentVersion := Version()
	if cfg == nil || !cfg.UpdateChecksEnabled() || update.IsDevelopmentVersion(currentVersion) {
		return updateReport(ctx, cfg, nil, currentVersion, "")
	}
	cacheDir, err := cliutil.CacheDir()
	if err != nil {
		return "INFO unavailable (could not resolve the update cache directory)"
	}
	executable, _ := os.Executable()
	return updateReport(ctx, cfg, update.New(cacheDir), currentVersion, executable)
}

func updateReport(ctx context.Context, cfg *config.Config, checker *update.Checker, currentVersion, executable string) string {
	if cfg == nil {
		return "INFO skipped (configuration unavailable)"
	}
	if !cfg.UpdateChecksEnabled() {
		return "INFO disabled (set [updates].check = true to enable)"
	}
	if update.IsDevelopmentVersion(currentVersion) {
		return "INFO skipped (development build)"
	}
	if checker == nil {
		return "INFO unavailable (release check skipped)"
	}
	latest, _ := checker.Check(ctx)
	if latest == nil {
		return "INFO unavailable (release check failed; try again later)"
	}
	if update.IsNewer(latest.LatestVersion, currentVersion) {
		return fmt.Sprintf("WARN %s available — %s", latest.LatestVersion, update.UpgradeHint(executable, latest.URL))
	}
	if latest.Stale {
		// The refresh failed and the cached answer is past its freshness
		// window, so "current" is unproven: say so with the evidence's age.
		checked := "never"
		if !latest.CheckedAt.IsZero() {
			checked = latest.CheckedAt.UTC().Format("2006-01-02")
		}
		return fmt.Sprintf("INFO unavailable (release check failed; last-known latest is %s, checked %s; try again later)", latest.LatestVersion, checked)
	}
	return fmt.Sprintf("OK current (%s)", currentVersion)
}

// doctorChecks are the report keys whose value is a verdict. Every other string
// (a path, a URL, a profile name, a hint) is information.
var doctorChecks = []struct{ key, label string }{
	{"config", "Config"},
	{"auth", "Auth"},
	{"env_vars", "Env Vars"},
	{"api", "API"},
	{"credentials", "Credentials"},
	{"updates", "Updates"},
}

// doctorCheckFailed reports whether a check's value is an error. A value that
// names its own level is taken at its word: the text after it can hold a path.
func doctorCheckFailed(value string) bool {
	if strings.HasPrefix(value, "ERROR") {
		return true
	}
	for _, level := range []string{"OK", "INFO", "WARN"} {
		if strings.HasPrefix(value, level) {
			return false
		}
	}
	for _, word := range []string{"error", "unreachable", "invalid", "missing"} {
		if strings.Contains(value, word) {
			return true
		}
	}
	return false
}

// doctorSyncCommand is the sync that refreshes the store this run inspected.
func doctorSyncCommand() string {
	return libraryScopedCommand(&rootFlags{group: activeGroupIDLocked()}, "zotio sync")
}

// doctorOverallStatus reduces the report to its worst status: "error" when any
// section reports an error, "stale" when the cache section is stale, "ok"
// otherwise.
func doctorOverallStatus(report map[string]any) string {
	worstError := false
	worstStale := false
	for _, check := range doctorChecks {
		if s, ok := report[check.key].(string); ok && doctorCheckFailed(s) {
			worstError = true
		}
	}
	for _, v := range report {
		if m, ok := v.(map[string]any); ok {
			if st, _ := m["status"].(string); st == "error" {
				worstError = true
			} else if st == "stale" {
				worstStale = true
			}
		}
	}
	switch {
	case worstError:
		return "error"
	case worstStale:
		return "stale"
	}
	return "ok"
}

// validateDoctorFailOn checks the --fail-on value before the report runs.
func validateDoctorFailOn(failOn string) error {
	switch failOn {
	case "", "stale", "error":
		return nil
	}
	return usageErr(fmt.Errorf("invalid --fail-on value %q: want one of stale, error", failOn))
}

// doctorExitForFailOn returns a non-nil error when the report's worst
// status meets or exceeds the --fail-on threshold. "error" trips when any
// section reports an error (exit 11, quality gate); "stale" also trips when
// the cache section is stale (exit 12, freshness gate; an error still exits
// 11). The default empty string means never fail on status.
func doctorExitForFailOn(failOn string, report map[string]any) error {
	if err := validateDoctorFailOn(failOn); err != nil {
		return err
	}
	if failOn == "" {
		return nil
	}
	switch doctorOverallStatus(report) {
	case "error":
		return gateErr(fmt.Errorf("doctor: --fail-on=%s triggered: a check reported an error", failOn))
	case "stale":
		if failOn == "stale" {
			return freshnessErr(fmt.Errorf("doctor: --fail-on=stale triggered: the local cache is stale"))
		}
	}
	return nil
}

func cacheReportDegradedError(report map[string]any) error {
	warnings, _ := report["warnings"].([]string)
	if len(warnings) == 0 {
		return nil
	}
	return degradedErr(fmt.Errorf("doctor: %d warnings; results incomplete", len(warnings)))
}

// collectCacheReport opens the local store, reads per-resource sync state,
// and returns a map summarising cache health. Never panics on missing DB
// or open failure; returns a map with status=unknown or status=error so the
// caller can render and agents can interpret.
//
// staleAfterSpec is the CLI's configured threshold (e.g. "6h"); empty means
// use the runtime default. The default is deliberately conservative (6h)
// because the alternative is no freshness story at all.
func collectCacheReport(ctx context.Context, staleAfterSpec string) map[string]any {
	report := map[string]any{}
	dbPath, err := defaultDBPath("zotio")
	if err != nil {
		report["status"] = "error"
		report["error"] = err.Error()
		return report
	}
	report["db_path"] = dbPath

	fi, err := os.Stat(dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			report["status"] = "unknown"
			report["hint"] = "Database not created yet; run '" + doctorSyncCommand() + "' to hydrate."
			return report
		}
		report["status"] = "error"
		report["error"] = err.Error()
		return report
	}
	report["db_bytes"] = fi.Size()

	s, err := store.OpenReadOnlyDiagnosticContext(ctx, dbPath)
	if err != nil {
		report["status"] = "error"
		report["error"] = err.Error()
		return report
	}
	defer s.Close()

	var warnings []string
	if v, verr := s.SchemaVersion(); verr == nil {
		report["schema_version"] = v
		if v > store.StoreSchemaVersion {
			// Every other command refuses this mirror, however fresh it is.
			report["status"] = "error"
			report["error"] = fmt.Sprintf("database schema version %d is newer than supported version %d", v, store.StoreSchemaVersion)
			report["hint"] = "Upgrade zotio, or point ZOTERO_DATA_DIR at another store."
			return report
		}
	} else {
		warnings = append(warnings, fmt.Sprintf("reading schema version: %v", verr))
	}

	// Report what the connection actually negotiated, not what the DSN asked
	// for. Those silently diverged once: every pragma was dropped and the store
	// ran without WAL or a busy timeout while the code assumed both.
	if pragmas, perr := s.RuntimePragmas(); perr == nil {
		report["pragmas"] = pragmas
		if !strings.EqualFold(pragmas["journal_mode"], "wal") {
			report["pragma_hint"] = "journal_mode is " + pragmas["journal_mode"] +
				", not wal: readers block behind a writer and concurrent commands can self-block"
		}
		if pragmas["busy_timeout"] == "0" {
			report["busy_timeout_hint"] = "busy_timeout is 0: contention returns SQLITE_BUSY immediately instead of waiting"
		}
	} else {
		warnings = append(warnings, fmt.Sprintf("reading runtime pragmas: %v", perr))
	}

	staleAfter := 6 * time.Hour
	if staleAfterSpec != "" {
		if d, derr := time.ParseDuration(staleAfterSpec); derr == nil {
			staleAfter = d
		}
	}

	// Rows carrying a write that landed on the write plane but that the read
	// plane has not reported back yet. Sync preserves them; surfacing the count
	// makes the gap between the two planes visible instead of invisible.
	if pending, perr := s.PendingWriteCount(); perr == nil {
		report["pending_writes"] = pending
	} else {
		warnings = append(warnings, fmt.Sprintf("counting pending writes: %v", perr))
	}

	// `rows` must report what the store actually holds. sync_state.total_count is
	// the last run's fetched delta, so reporting it as "rows" made a fully
	// hydrated cache read as catastrophically empty whenever the last sync was a
	// no-op delta. Count `resources` instead and keep the delta as `last_delta`.
	storeRows := map[string]int64{}
	if countRows, cerr := s.DB().QueryContext(ctx, `SELECT resource_type, COUNT(*) FROM resources GROUP BY resource_type`); cerr == nil {
		for countRows.Next() {
			var rtype string
			var n int64
			if err := countRows.Scan(&rtype, &n); err != nil {
				warnings = append(warnings, fmt.Sprintf("counting %s rows: %v", rtype, err))
				continue
			}
			if !store.IsInternalResourceType(rtype) {
				storeRows[rtype] = n
			}
		}
		if err := countRows.Err(); err != nil {
			warnings = append(warnings, fmt.Sprintf("counting resource rows: %v", err))
		}
		countRows.Close()
	} else {
		warnings = append(warnings, fmt.Sprintf("counting resource rows: %v", cerr))
	}

	rows, qerr := s.DB().QueryContext(ctx, `SELECT resource_type, COALESCE(total_count, 0), last_synced_at,
		COALESCE(library_version, 0), COALESCE(cursor_source, ''), last_changed_at
		FROM sync_state ORDER BY resource_type`)
	if qerr != nil {
		warnings = append(warnings, fmt.Sprintf("reading sync state: %v", qerr))
		report["status"] = "error"
		report["warnings"] = warnings
		report["hint"] = "Some cache diagnostics could not be read; results are incomplete."
		return report
	}
	defer rows.Close()

	// Only what a plain sync refreshes decides the verdict: its hint could not
	// clear an old `sync --fulltext` row.
	judged := defaultSyncResources()
	var resources []map[string]any
	fresh := true
	haveJudged := false
	oldest := time.Duration(0)
	for rows.Next() {
		var rtype string
		var count, libraryVersion int64
		var cursorSource string
		var lastSynced, lastChanged store.NullTime
		if err := rows.Scan(&rtype, &count, &lastSynced, &libraryVersion, &cursorSource, &lastChanged); err != nil {
			warnings = append(warnings, fmt.Sprintf("reading sync_state row: %v", err))
			continue
		}
		// A "tail:" row is the cursor of `tail`, which no sync refreshes.
		if store.IsInternalResourceType(rtype) || strings.HasPrefix(rtype, "tail:") {
			continue
		}
		r := map[string]any{"type": rtype, "rows": storeRows[rtype], "last_delta": count}
		if libraryVersion > 0 {
			// The cursor and the plane that issued it: a cursor from the wrong
			// plane matches nothing, which used to freeze the mirror invisibly.
			r["library_version"] = libraryVersion
			if cursorSource != "" {
				r["cursor_source"] = cursorSource
			}
		}
		if lastChanged.Valid {
			r["last_changed_at"] = lastChanged.Time.UTC().Format(time.RFC3339)
			r["data_age"] = time.Since(lastChanged.Time).Round(time.Minute).String()
		} else {
			// Polls have run but never returned a record.
			r["data_age"] = "never"
		}
		judge := slices.Contains(judged, rtype)
		haveJudged = haveJudged || judge
		if lastSynced.Valid {
			r["last_synced_at"] = lastSynced.Time.UTC().Format(time.RFC3339)
			age := time.Since(lastSynced.Time)
			r["staleness"] = age.Round(time.Minute).String()
			switch {
			case age < -futureSyncClockTolerance:
				fresh = fresh && !judge
				r["note"] = "last sync time is in the future; the clock changed"
			case judge:
				fresh = fresh && age <= staleAfter
				oldest = max(oldest, age)
			}
		} else {
			r["staleness"] = "never"
			fresh = fresh && !judge
		}
		resources = append(resources, r)
	}
	if err := rows.Err(); err != nil {
		warnings = append(warnings, fmt.Sprintf("reading sync_state rows: %v", err))
	}
	report["resources"] = resources
	report["stale_after"] = staleAfter.String()
	if len(warnings) > 0 {
		report["status"] = "error"
		report["warnings"] = warnings
		report["hint"] = "Some sync state could not be read; results are incomplete."
		return report
	}

	switch {
	case !haveJudged:
		report["status"] = "unknown"
		report["hint"] = "No default sync resource has a sync record; run '" + doctorSyncCommand() + "' to hydrate."
	case fresh:
		report["status"] = "fresh"
	default:
		report["status"] = "stale"
		if oldest > staleAfter {
			report["oldest_age"] = oldest.Round(time.Minute).String()
			report["hint"] = "Some resources are older than stale_after; run '" + doctorSyncCommand() + "' to refresh."
		} else {
			report["oldest_age"] = "unknown"
			report["hint"] = "A sync time is missing or in the future; check the clock and run '" + doctorSyncCommand() + "' to refresh."
		}
	}
	return report
}

func renderCacheReport(w io.Writer, rep map[string]any) {
	status, _ := rep["status"].(string)
	indicator := green("OK")
	switch status {
	case "stale":
		indicator = yellow("WARN")
	case "error":
		indicator = red("FAIL")
	case "unknown":
		indicator = yellow("INFO")
	}
	fmt.Fprintf(w, "  %s Cache: %s\n", indicator, status)
	if v, ok := rep["db_path"]; ok {
		fmt.Fprintf(w, "    db_path: %v\n", v)
	}
	if v, ok := rep["schema_version"]; ok {
		fmt.Fprintf(w, "    schema_version: %v\n", v)
	}
	if v, ok := rep["db_bytes"]; ok {
		fmt.Fprintf(w, "    db_bytes: %v\n", v)
	}
	if v, ok := rep["stale_after"]; ok {
		fmt.Fprintf(w, "    stale_after: %v\n", v)
	}
	if v, ok := rep["oldest_age"]; ok {
		fmt.Fprintf(w, "    oldest_age: %v\n", v)
	}
	if v, ok := rep["pending_writes"]; ok {
		fmt.Fprintf(w, "    pending_writes: %v (local writes Zotero has not synced down yet)\n", v)
	}
	if resourcesAny, ok := rep["resources"]; ok {
		if resources, ok := resourcesAny.([]map[string]any); ok && len(resources) > 0 {
			fmt.Fprintf(w, "    resources:\n")
			for _, r := range resources {
				rtype, _ := r["type"].(string)
				rows := r["rows"]
				staleness, _ := r["staleness"].(string)
				line := fmt.Sprintf("      - %s: %v rows, %s", rtype, rows, staleness)
				if delta, ok := r["last_delta"].(int64); ok && delta > 0 {
					line += fmt.Sprintf(" (last delta: %d)", delta)
				}
				// The poll age alone read as healthy for a mirror that had not
				// received a record in weeks; name when data last actually moved.
				if dataAge, ok := r["data_age"].(string); ok && dataAge != staleness {
					line += fmt.Sprintf(" [data %s]", dataAge)
				}
				fmt.Fprintln(w, line)
			}
		}
	}
	if message, ok := rep["error"]; ok {
		fmt.Fprintf(w, "    error: %v\n", message)
	}
	if hint, ok := rep["hint"]; ok {
		fmt.Fprintf(w, "    hint: %v\n", hint)
	}
}

// doctorAPIProbePath is a real library route: probing "/" on the Web API
// answers 404 even when every command works, so it proves nothing.
const doctorAPIProbePath = "/items"

// doctorAPIStatusReport words a non-2xx answer to the API probe. A refused
// credential still proves the API answered (the credentials line explains it);
// any other status, a 404 above all, means the configured base does not serve
// the library and is reported as an error, never as "reachable".
func doctorAPIStatusReport(status int) string {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return fmt.Sprintf("reachable (HTTP %d on %s?limit=1; see credentials)", status, doctorAPIProbePath)
	}
	return fmt.Sprintf("error: HTTP %d on %s?limit=1; check the base URL and library", status, doctorAPIProbePath)
}
