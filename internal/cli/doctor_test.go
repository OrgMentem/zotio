// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zotio/internal/config"
	"zotio/internal/connector"
	"zotio/internal/update"
	"zotio/internal/zoteroprefs"
)

func TestIsLocalZoteroAPI(t *testing.T) {
	tests := []struct {
		name    string
		baseURL string
		want    bool
	}{
		{name: "localhost", baseURL: "http://localhost:23119/api/users/0", want: true},
		{name: "ipv4 loopback", baseURL: "http://127.0.0.1:23119/api/users/0", want: true},
		{name: "ipv6 loopback", baseURL: "http://[::1]:23119/api/users/0", want: true},
		{name: "web api", baseURL: "https://api.zotero.org/users/0", want: false},
		{name: "localhost suffix", baseURL: "http://localhost.example:23119/api/users/0", want: false},
		{name: "ipv4 suffix", baseURL: "http://127.0.0.1.example:23119/api/users/0", want: false},
		{name: "wrong port", baseURL: "http://localhost:1234/api/users/0", want: false},
		{name: "missing port", baseURL: "http://localhost/api/users/0", want: false},
		{name: "malformed", baseURL: "http://[::1/api/users/0", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isLocalZoteroAPI(tt.baseURL); got != tt.want {
				t.Fatalf("isLocalZoteroAPI(%q): want %t, got %t", tt.baseURL, tt.want, got)
			}
		})
	}
}

func TestDoctorReportRedactsBaseURL(t *testing.T) {
	fastRetryBackoff(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTIO_DEMO", "0")
	t.Setenv("ZOTERO_API_KEY", "")
	t.Setenv("ZOTERO_BASE_URL", "")

	oldConnectorPing := connectorPing
	connectorPing = func(context.Context, *connector.Client) error {
		return errors.New("connector ping disabled")
	}
	t.Cleanup(func() { connectorPing = oldConnectorPing })

	rawBaseURL := "http://u:sekret@localhost:23119/api/users/0?token=abc&x=1"
	flags := &rootFlags{
		asJSON:     true,
		configPath: doctorTestConfigFile(t, rawBaseURL),
		timeout:    50 * time.Millisecond,
	}
	cmd := newDoctorCmd(flags)
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true

	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("doctor: %v; stderr=%s", err, errOut.String())
	}

	var report map[string]any
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode doctor report: %v; stdout=%s", err, out.String())
	}

	wantBaseURL := "http://***@localhost:23119/api/users/0?token=***&x=1"
	if got := report["base_url"]; got != wantBaseURL {
		t.Fatalf("report base_url: want %q, got %v", wantBaseURL, got)
	}
	hint, _ := report["auth_hint"].(string)
	if !strings.Contains(hint, wantBaseURL) {
		t.Fatalf("auth_hint = %q, want redacted base URL %q", hint, wantBaseURL)
	}
	if strings.Contains(hint, "sekret") || strings.Contains(hint, "token=abc") {
		t.Fatalf("auth_hint leaked raw base URL secret: %q", hint)
	}
}

func doctorTestConfigFile(t *testing.T, baseURL string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("base_url = "+strconv.Quote(baseURL)+"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestDoctorUpdateRows(t *testing.T) {
	now := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v1.2.3","html_url":"https://github.com/OrgMentem/zotio/releases/tag/v1.2.3"}`))
	}))
	defer server.Close()

	enabled := &config.Config{Updates: &config.UpdatesConfig{Check: true}}
	newChecker := func() *update.Checker {
		return update.NewWithOptions(update.Options{
			DataDir:     t.TempDir(),
			ReleasesURL: server.URL,
			Client:      server.Client(),
			Now:         func() time.Time { return now },
		})
	}

	if got := updateReport(context.Background(), &config.Config{}, nil, "1.2.3", ""); !strings.HasPrefix(got, "INFO disabled") {
		t.Fatalf("disabled row = %q", got)
	}
	if got := updateReport(context.Background(), enabled, newChecker(), "1.2.3", ""); got != "OK current (1.2.3)" {
		t.Fatalf("current row = %q", got)
	}
	if got := updateReport(context.Background(), enabled, newChecker(), "1.2.2", "/opt/homebrew/Caskroom/zotio/1.2.2/zotio"); got != "WARN 1.2.3 available — brew upgrade zotio" {
		t.Fatalf("behind row = %q", got)
	}
	if got := updateReport(context.Background(), enabled, newChecker(), "v1.2.3-rc.1", ""); !strings.HasPrefix(got, "WARN 1.2.3 available") {
		t.Fatalf("release-candidate row = %q, want the stable release reported as available", got)
	}
	if got := updateReport(context.Background(), enabled, nil, "dev", ""); got != "INFO skipped (development build)" {
		t.Fatalf("development row = %q", got)
	}
}

// The JSON envelope has always carried file_storage_profile and
// file_storage_hint; the human renderer at one point dropped both, so an
// operator running plain `zotio doctor` had no way to see the actionable
// remediation (e.g. pinning ZOTERO_PROFILE_DIR) that --json exposed. This
// exercises the actual command's human output path, not the report map
// directly, so it fails if the rendering is removed rather than just the
// data.
func TestDoctorHumanOutputShowsFileStorageProfileAndHint(t *testing.T) {
	fastRetryBackoff(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTIO_DEMO", "0")
	t.Setenv("ZOTERO_API_KEY", "")
	t.Setenv("ZOTERO_BASE_URL", "")

	oldConnectorPing := connectorPing
	connectorPing = func(context.Context, *connector.Client) error {
		return errors.New("connector ping disabled")
	}
	t.Cleanup(func() { connectorPing = oldConnectorPing })

	dir := t.TempDir()
	writeTestPrefs(t, dir, `
user_pref("extensions.zotero.sync.storage.protocol", "webdav");
user_pref("extensions.zotero.sync.storage.url", "nas.example.com/zotero");
`)
	ambiguous, err := zoteroprefs.LoadProfile(dir)
	if err != nil {
		t.Fatalf("LoadProfile: %v", err)
	}
	ambiguous.Ambiguous = true
	ambiguous.ProfileCount = 2

	oldLoad := loadZoteroFileStorage
	loadZoteroFileStorage = func() (zoteroprefs.FileStorage, error) { return ambiguous, nil }
	resetZoteroFileStorageCache()
	t.Cleanup(func() { loadZoteroFileStorage = oldLoad; resetZoteroFileStorageCache() })

	flags := &rootFlags{
		configPath: doctorTestConfigFile(t, "http://localhost:23119/api/users/0"),
		timeout:    50 * time.Millisecond,
	}
	cmd := newDoctorCmd(flags)
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true

	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("doctor: %v; stderr=%s", err, errOut.String())
	}

	stdout := out.String()
	if !strings.Contains(stdout, "profile: "+ambiguous.ProfilePath) {
		t.Fatalf("human output missing file_storage_profile line:\n%s", stdout)
	}
	if !strings.Contains(stdout, zoteroprefs.ProfileDirEnv) {
		t.Fatalf("human output missing file_storage_hint's profile-pinning instruction:\n%s", stdout)
	}
}

// runDoctorAgainst runs `doctor --json --fail-on error` against a base URL with
// an API key configured and returns the decoded report and the command error.
func runDoctorAgainst(t *testing.T, baseURL string, home ...string) (map[string]any, error) {
	t.Helper()
	if len(home) == 0 {
		home = []string{t.TempDir()}
	}
	t.Setenv("HOME", home[0])
	t.Setenv("ZOTIO_DEMO", "0")
	t.Setenv("ZOTERO_API_KEY", "test-key")
	t.Setenv("ZOTERO_BASE_URL", "")
	oldConnectorPing := connectorPing
	connectorPing = func(context.Context, *connector.Client) error {
		return errors.New("connector ping disabled")
	}
	t.Cleanup(func() { connectorPing = oldConnectorPing })

	// One path per HOME: the response cache is keyed by it, so a second run
	// with the same HOME can meet the first run's entries.
	configPath := filepath.Join(home[0], "doctor.toml")
	if err := os.WriteFile(configPath, []byte("base_url = "+strconv.Quote(baseURL)+"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	flags := &rootFlags{
		asJSON:     true,
		configPath: configPath,
		timeout:    2 * time.Second,
	}
	cmd := newDoctorCmd(flags)
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	_ = cmd.Flags().Set("fail-on", "error")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	var report map[string]any
	if jsonErr := json.Unmarshal(out.Bytes(), &report); jsonErr != nil {
		t.Fatalf("decode doctor report: %v; stdout=%s", jsonErr, out.String())
	}
	return report, err
}

func runDoctorWebProbe(t *testing.T, status int) (map[string]any, error) {
	t.Helper()
	withDefaultTransport(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/users/123/items" || r.Header.Get("Zotero-API-Key") != "test-key" {
			return nil, errors.New("expected an authenticated library read")
		}
		return testHTTPResponse(status, "[]"), nil
	}))
	return runDoctorAgainst(t, "https://api.zotero.org/users/123")
}

// A rejected key answers every path with a 4xx. Reachability alone must not
// make that look healthy: doctor is the preflight agents and CI trust.
func TestDoctorReportsRejectedCredentialsAsError(t *testing.T) {
	report, err := runDoctorWebProbe(t, http.StatusForbidden)
	if writes, _ := report["writes"].(string); !strings.Contains(writes, "rejected") {
		t.Errorf("writes = %q, want the rejection", writes)
	}
	if got, _ := report["credentials"].(string); !strings.HasPrefix(got, "error:") {
		t.Fatalf("credentials = %q, want an error verdict", got)
	}
	if got := report["status"]; got != "error" {
		t.Fatalf("status = %v, want error", got)
	}
	if code := ExitCode(err); code != 11 {
		t.Fatalf("--fail-on error exit code = %d (err %v), want 11", code, err)
	}
}

func TestDoctorReportsAcceptedCredentialsAsOK(t *testing.T) {
	report, err := runDoctorWebProbe(t, http.StatusOK)
	if err != nil {
		t.Fatalf("doctor against a healthy server: %v", err)
	}
	if got := report["credentials"]; got != "OK accepted by the API" {
		t.Fatalf("credentials = %v, want accepted", got)
	}
}

// A non-auth failure of the probe says nothing about the key: it must not be
// reported as a credential error.
func TestDoctorCredentialProbeLeavesNonAuthFailuresUnverified(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer server.Close()
	report, _ := runDoctorAgainst(t, server.URL)
	got, _ := report["credentials"].(string)
	if !strings.HasPrefix(got, "INFO unverified") {
		t.Fatalf("probe verdict = %q, want INFO unverified", got)
	}
}

// The desktop answers 403 to everything when "Allow other applications" is off.
func TestDoctorCredentialProbeNamesDisabledLocalAPI(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Local API is not enabled", http.StatusForbidden)
	}))
	defer server.Close()
	redirectConnectorDialsToFixture(t, server)
	report, _ := runDoctorAgainst(t, "http://localhost:23119/api/users/0")
	got, _ := report["credentials"].(string)
	if !strings.HasPrefix(got, "error:") || !strings.Contains(got, "Allow other applications") {
		t.Fatalf("probe verdict = %q, want an error naming the desktop setting", got)
	}
}

func TestDoctorCannotLoseARefusedReadToASecondProbe(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()
	report, err := runDoctorAgainst(t, srv.URL)
	if ExitCode(err) != 11 || report["status"] != "error" || attempts.Load() != 1 {
		t.Fatalf("report = %v, err = %v; want one failed loopback probe", report, err)
	}
	if strings.Contains(fmt.Sprint(report["writes"], report["credentials"]), "rejected") {
		t.Fatalf("loopback refusal blamed a key the client never sent: %v", report)
	}
	if report, err := runDoctorAgainst(t, srv.URL); err != nil || strings.Contains(fmt.Sprint(report["credentials"]), "accepted") {
		t.Fatalf("loopback success cannot verify a Web API key: report = %v, err = %v", report, err)
	}
}

func TestDoctorRequiresAnItemsList(t *testing.T) {
	for _, body := range []string{"null", `[null]`, `<html>Sign in</html>`, `[{"key":"ABCD2345"}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		report, err := runDoctorAgainst(t, srv.URL)
		srv.Close()
		if ExitCode(err) != 11 || report["status"] != "error" || !strings.HasPrefix(fmt.Sprint(report["credentials"]), "skipped") {
			t.Errorf("body %q: report = %v, err = %v; want a failed probe with no credential verdict", body, report, err)
		}
	}
}

// A failed refresh that falls back to an expired cached release must not read
// as "OK current": the latest release is unknown, and the row says how old the
// evidence is. A healthy refresh recovers the verdict.
func TestDoctorUpdateRowReportsStaleWhenRefreshFails(t *testing.T) {
	now := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	var tag atomic.Value
	tag.Store("v1.2.3")
	var failing atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"tag_name":"` + tag.Load().(string) + `","html_url":"https://example.test/release"}`))
	}))
	defer server.Close()

	enabled := &config.Config{Updates: &config.UpdatesConfig{Check: true}}
	dataDir := t.TempDir()
	checkerAt := func(at time.Time) *update.Checker {
		return update.NewWithOptions(update.Options{
			DataDir:     dataDir,
			ReleasesURL: server.URL,
			Client:      server.Client(),
			Now:         func() time.Time { return at },
		})
	}
	// Seed the cache three days ago with the installed version as the latest.
	if got := updateReport(context.Background(), enabled, checkerAt(now.Add(-72*time.Hour)), "1.2.3", ""); got != "OK current (1.2.3)" {
		t.Fatalf("seed row = %q", got)
	}

	failing.Store(true)
	got := updateReport(context.Background(), enabled, checkerAt(now), "1.2.3", "")
	if strings.HasPrefix(got, "OK") || !strings.Contains(got, "2026-07-15") {
		t.Fatalf("row after a failed refresh = %q, want a stale verdict naming the last check date", got)
	}

	failing.Store(false)
	tag.Store("v1.2.4")
	got = updateReport(context.Background(), enabled, checkerAt(now), "1.2.3", "")
	if !strings.HasPrefix(got, "WARN 1.2.4 available") {
		t.Fatalf("row after recovery = %q, want the newer release reported", got)
	}
}

// The Web API answers 404 at "/" even when it works, so "/" proves nothing; a
// base whose library route is 404 is broken and must never read "reachable".
func TestDoctorReportsLibraryRoute404AsError(t *testing.T) {
	var probed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/items" {
			probed.Store(true)
		}
		http.Error(w, "Not found", http.StatusNotFound)
	}))
	defer server.Close()

	report, _ := runDoctorAgainst(t, server.URL)
	if !probed.Load() {
		t.Fatal("doctor never probed the library route")
	}
	got, _ := report["api"].(string)
	if strings.Contains(got, "reachable") || !strings.HasPrefix(got, "error: HTTP 404 on /items") {
		t.Fatalf("api = %q, want an error naming HTTP 404 on /items", got)
	}
}

// A bot wall answers in place of the API, so neither reachability nor the
// credentials were checked.
func TestDoctorFailsOnInterstitial(t *testing.T) {
	fastRetryBackoff(t)
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`<html><head><title>Just a moment...</title></head></html>`))
		}))
		report, err := runDoctorAgainst(t, server.URL)
		server.Close()
		if err == nil || report["status"] != "error" {
			t.Errorf("HTTP %d: status = %v, err = %v; want an error", status, report["status"], err)
		}
		if credentials, _ := report["credentials"].(string); !strings.HasPrefix(credentials, "skipped") {
			t.Errorf("HTTP %d: credentials = %q, want skipped", status, credentials)
		}
	}
}

// Reachability must come from a request, not from the response cache.
func TestDoctorDoesNotReportReachableFromCache(t *testing.T) {
	fastRetryBackoff(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// An empty list is never cached, so answer with a record.
		_, _ = w.Write([]byte(`[{"key":"ABCD2345"}]`))
	}))
	baseURL := server.URL + "/users/1" // Only a library path is cached.
	if report, err := runDoctorAgainst(t, baseURL); err != nil || report["api"] != "reachable" {
		t.Fatalf("live server: api = %v, err = %v", report["api"], err)
	}
	home := os.Getenv("HOME")
	server.Close()
	report, err := runDoctorAgainst(t, baseURL, home)
	if err == nil || !strings.Contains(fmt.Sprint(report["api"]), "unreachable") {
		t.Fatalf("closed server: api = %v, err = %v; want unreachable", report["api"], err)
	}
}

// Paths, URLs and hints are not verdicts: a home folder named "terrorin" or a
// config below "missing-tests" must not turn a healthy setup into an error.
func TestDoctorStatusJudgesOnlyTheChecks(t *testing.T) {
	healthy := func() map[string]any {
		return map[string]any{
			"config":      "ok",
			"config_path": "/Users/terrorin/missing-tests/config.toml",
			"auth_hint":   "invalid is a word in a hint",
			"env_vars":    "OK credentials available from credentials file (/Users/terrorin/credentials.toml)",
			"api":         "reachable",
			"cache":       map[string]any{"status": "fresh"},
		}
	}
	if got := doctorOverallStatus(healthy()); got != "ok" {
		t.Errorf("healthy report = %q, want ok", got)
	}
	for key, value := range map[string]any{
		"config":      "error: parsing config",
		"env_vars":    "ERROR missing required: ZOTERO_API_KEY",
		"api":         "unreachable: connection refused",
		"credentials": "invalid (HTTP 403)",
		"cache":       map[string]any{"status": "error"},
	} {
		report := healthy()
		report[key] = value
		if got := doctorOverallStatus(report); got != "error" {
			t.Errorf("%s = %v: status %q, want error", key, value, got)
		}
	}
}

func TestDoctorSyncHintNamesTheInspectedGroup(t *testing.T) {
	saved := activeGroupIDLocked()
	t.Cleanup(func() { setActiveGroupID(saved) })
	t.Setenv("HOME", t.TempDir())
	setActiveGroupID("123")
	report := collectCacheReport(context.Background(), "")
	if hint, _ := report["hint"].(string); !strings.Contains(hint, "zotio sync --group 123") {
		t.Fatalf("hint = %q, want the sync of group 123", hint)
	}
}
