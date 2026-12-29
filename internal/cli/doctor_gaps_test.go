// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"zotio/internal/connector"
	"zotio/internal/store"
)

func TestDoctorLooksLikeDoctorInterstitial(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "cloudflare title",
			body: `<!doctype html><html><head><title>Just a moment...</title></head><body>Checking your browser before accessing Zotero.</body></html>`,
			want: "Cloudflare",
		},
		{
			name: "cloudflare turnstile",
			body: `<html><head><title>Checking your browser</title></head><script src="https://challenges.cloudflare.com/turnstile/v0/api.js"></script></html>`,
			want: "Cloudflare",
		},
		{
			name: "akamai denied",
			body: `<html><head><title>Access Denied</title></head><body>Akamai request unsuccessful.</body></html>`,
			want: "Akamai",
		},
		{
			name: "vercel challenge",
			body: `<html><head><title>Security Check</title></head><body>Vercel challenge token required.</body></html>`,
			want: "Vercel",
		},
		{
			name: "aws waf blocked",
			body: `<html><head><title>Request blocked</title></head><body>Request blocked by AWS WAF.</body></html>`,
			want: "AWS WAF",
		},
		{
			name: "datadome captcha",
			body: `<html><head><title>Captcha required</title></head><body>DataDome captcha challenge.</body></html>`,
			want: "DataDome",
		},
		{
			name: "perimeterx captcha",
			body: `<html><head><title>Access</title></head><body><div id="px-captcha">PerimeterX</div></body></html>`,
			want: "PerimeterX",
		},
		{
			name: "normal json",
			body: `{"items":[],"title":"Just a moment"}`,
			want: "",
		},
		{
			name: "empty",
			body: ``,
			want: "",
		},
		{
			name: "benign title text outside title tag",
			body: `<html><head><title>Recipe</title></head><body>Just a moment of pause cookies with Cloudflare frosting.</body></html>`,
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := looksLikeDoctorInterstitial([]byte(tt.body)); got != tt.want {
				t.Fatalf("looksLikeDoctorInterstitial(): want %q, got %q", tt.want, got)
			}
		})
	}
}

func TestDoctorExitForFailOn(t *testing.T) {
	healthy := map[string]any{
		"config": "ok",
		"cache":  map[string]any{"status": "fresh"},
	}
	stale := map[string]any{
		"config": "ok",
		"cache":  map[string]any{"status": "stale"},
	}
	mapError := map[string]any{
		"cache": map[string]any{"status": "error"},
	}
	stringError := map[string]any{
		"api": "unreachable: timeout",
	}

	tests := []struct {
		name    string
		failOn  string
		report  map[string]any
		wantErr bool
	}{
		{name: "empty ignores healthy", failOn: "", report: healthy, wantErr: false},
		{name: "empty ignores errors", failOn: "", report: mapError, wantErr: false},
		{name: "error healthy passes", failOn: "error", report: healthy, wantErr: false},
		{name: "error ignores stale", failOn: "error", report: stale, wantErr: false},
		{name: "error catches map status", failOn: "error", report: mapError, wantErr: true},
		{name: "error catches string status", failOn: "error", report: stringError, wantErr: true},
		{name: "stale healthy passes", failOn: "stale", report: healthy, wantErr: false},
		{name: "stale catches stale", failOn: "stale", report: stale, wantErr: true},
		{name: "stale catches error", failOn: "stale", report: mapError, wantErr: true},
		{name: "unknown policy errors", failOn: "missing", report: healthy, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := doctorExitForFailOn(tt.failOn, tt.report)
			if (err != nil) != tt.wantErr {
				t.Fatalf("doctorExitForFailOn(%q): want error %t, got %v", tt.failOn, tt.wantErr, err)
			}
		})
	}
}

func TestDoctorCollectCacheReport(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	dbPath := filepath.Join(home, ".local", "share", "zotio", "data.db")
	s, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()

	if err := s.SaveSyncState("items", "", 12); err != nil {
		t.Fatalf("save fresh sync state: %v", err)
	}
	if err := s.SaveSyncState("collections", "", 3); err != nil {
		t.Fatalf("save stale sync state: %v", err)
	}
	// The stored row count and the last fetched delta must be reported
	// separately: a hydrated store whose last sync was a small (or empty) delta
	// previously read as "0 rows".
	for i := range 40 {
		if err := s.Upsert("items", fmt.Sprintf("ITEM%02d", i), json.RawMessage(`{"key":"x"}`)); err != nil {
			t.Fatalf("seed item row: %v", err)
		}
	}
	for i := range 7 {
		if err := s.Upsert("collections", fmt.Sprintf("COLL%02d", i), json.RawMessage(`{"key":"x"}`)); err != nil {
			t.Fatalf("seed collection row: %v", err)
		}
	}
	staleAt := time.Now().Add(-3 * time.Hour)
	if _, err := s.DB().Exec(`UPDATE sync_state SET last_synced_at = ? WHERE resource_type = ?`, staleAt, "collections"); err != nil {
		t.Fatalf("age sync state: %v", err)
	}

	rep := collectCacheReport(context.Background(), "1h")
	if got := rep["status"]; got != "stale" {
		t.Fatalf("status: want stale, got %v", got)
	}
	if got := rep["db_path"]; got != dbPath {
		t.Fatalf("db_path: want %q, got %v", dbPath, got)
	}
	if got := rep["stale_after"]; got != "1h0m0s" {
		t.Fatalf("stale_after: want 1h0m0s, got %v", got)
	}
	if _, ok := rep["oldest_age"].(string); !ok {
		t.Fatalf("oldest_age missing from stale report: %#v", rep)
	}

	resources, ok := rep["resources"].([]map[string]any)
	if !ok {
		t.Fatalf("resources has unexpected type %T", rep["resources"])
	}
	byType := doctorTestResourcesByType(resources)
	doctorTestAssertResource(t, byType, "collections", int64(7), false)
	doctorTestAssertResource(t, byType, "items", int64(40), false)
	if got := byType["items"]["last_delta"]; got != int64(12) {
		t.Fatalf("items last_delta: want 12, got %v", got)
	}
	if got := byType["collections"]["last_delta"]; got != int64(3) {
		t.Fatalf("collections last_delta: want 3, got %v", got)
	}
}

func TestDoctorCollectCacheReportMissingDatabase(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	rep := collectCacheReport(context.Background(), "1h")
	if got := rep["status"]; got != "unknown" {
		t.Fatalf("status: want unknown, got %v", got)
	}
	if !strings.Contains(rep["hint"].(string), "sync") {
		t.Fatalf("hint should tell the user how to hydrate the cache, got %v", rep["hint"])
	}
}

func TestDoctorCacheScanFailureDegradesReportAndExit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	dbPath := filepath.Join(home, ".local", "share", "zotio", "data.db")
	s, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := s.SaveSyncState("items", "cursor", 1); err != nil {
		t.Fatalf("save sync state: %v", err)
	}
	if _, err := s.DB().Exec(`UPDATE sync_state SET total_count = 'not-a-count' WHERE resource_type = 'items'`); err != nil {
		t.Fatalf("make malformed sync state: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	rep := collectCacheReport(context.Background(), "1h")
	if got := rep["status"]; got != "error" {
		t.Fatalf("status: want error, got %v", got)
	}
	if warnings, _ := rep["warnings"].([]string); len(warnings) != 1 {
		t.Fatalf("warnings = %#v, want one scan failure", rep["warnings"])
	}

	cmd := newDoctorCmd(doctorGapsTestFlags(t))
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	err = cmd.Execute()
	if code := ExitCode(err); code != 13 {
		t.Fatalf("doctor exit code = %d, want 13 (err=%v)", code, err)
	}
	var report map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode doctor report: %v\n%s", err, stdout.String())
	}
	cache, _ := report["cache"].(map[string]any)
	if cache["status"] == "fresh" {
		t.Fatalf("cache report incorrectly fresh after scan failure: %#v", cache)
	}
	if stderr.Len() != 0 {
		t.Fatalf("JSON mode should not print cache warnings to stderr: %s", stderr.String())
	}
}

func TestDoctorCacheDiagnosticQueryFailuresDegradeReport(t *testing.T) {
	for _, tc := range []struct {
		name        string
		dropTable   string
		wantWarning string
	}{
		{name: "resource count", dropTable: "resources", wantWarning: "counting resource rows"},
		{name: "pending writes", dropTable: "pending_writes", wantWarning: "counting pending writes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			dbPath := filepath.Join(home, ".local", "share", "zotio", "data.db")
			s, err := store.OpenWithContext(context.Background(), dbPath)
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			if err := s.SaveSyncState("items", "", 1); err != nil {
				t.Fatalf("save sync state: %v", err)
			}
			if _, err := s.DB().Exec(`DROP TABLE ` + tc.dropTable); err != nil {
				t.Fatalf("drop %s: %v", tc.dropTable, err)
			}
			if err := s.Close(); err != nil {
				t.Fatalf("close store: %v", err)
			}

			rep := collectCacheReport(context.Background(), "1h")
			if got := rep["status"]; got != "error" {
				t.Fatalf("status = %v, want error; report=%#v", got, rep)
			}
			warnings, _ := rep["warnings"].([]string)
			if !slices.ContainsFunc(warnings, func(warning string) bool {
				return strings.Contains(warning, tc.wantWarning)
			}) {
				t.Fatalf("warnings = %#v, want %q", warnings, tc.wantWarning)
			}
		})
	}
}

func TestDoctorCleanCacheReportsFreshAndExitsZero(t *testing.T) {
	fastRetryBackoff(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	dbPath := filepath.Join(home, ".local", "share", "zotio", "data.db")
	s, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := s.SaveSyncState("items", "", 1); err != nil {
		t.Fatalf("save sync state: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	cmd := newDoctorCmd(doctorGapsTestFlags(t))
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("doctor with a fresh cache: %v", err)
	}
	var report map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode doctor report: %v\n%s", err, stdout.String())
	}
	cache, _ := report["cache"].(map[string]any)
	if got := cache["status"]; got != "fresh" {
		t.Fatalf("status: want fresh, got %v", got)
	}
}

// doctorGapsTestFlags keeps a doctor run off the developer's live Zotero: the
// zero-value rootFlags a test literal produces means timeout 0, i.e. an HTTP
// client with no deadline, so the reachability probe at doctor.go:289 blocks
// forever against a listening but unresponsive localhost:23119. Production
// always gets the 30s persistent-flag default.
func doctorGapsTestFlags(t *testing.T) *rootFlags {
	t.Helper()
	t.Setenv("ZOTERO_API_KEY", "")
	oldConnectorPing := connectorPing
	connectorPing = func(context.Context, *connector.Client) error {
		return errors.New("connector ping disabled in test")
	}
	t.Cleanup(func() { connectorPing = oldConnectorPing })
	return &rootFlags{asJSON: true, timeout: 50 * time.Millisecond}
}

func TestDoctorRenderCacheReport(t *testing.T) {
	rep := map[string]any{
		"status":         "stale",
		"db_path":        "/tmp/zotio/data.db",
		"schema_version": 1,
		"db_bytes":       int64(4096),
		"stale_after":    "1h0m0s",
		"oldest_age":     "3h0m0s",
		"resources": []map[string]any{
			{"type": "collections", "rows": int64(3), "staleness": "3h0m0s", "last_delta": int64(0)},
			{"type": "items", "rows": int64(12), "staleness": "5m0s", "last_delta": int64(4)},
		},
		"hint": "Some resources are older than stale_after; run 'zotio sync' to refresh.",
	}

	var buf bytes.Buffer
	renderCacheReport(&buf, rep)
	out := buf.String()
	for _, want := range []string{
		"WARN Cache: stale",
		"db_path: /tmp/zotio/data.db",
		"schema_version: 1",
		"db_bytes: 4096",
		"stale_after: 1h0m0s",
		"oldest_age: 3h0m0s",
		"resources:",
		"- collections: 3 rows, 3h0m0s\n",
		"- items: 12 rows, 5m0s (last delta: 4)",
		"hint: Some resources are older than stale_after",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("rendered cache report missing %q in:\n%s", want, out)
		}
	}
}

func doctorTestResourcesByType(resources []map[string]any) map[string]map[string]any {
	byType := make(map[string]map[string]any, len(resources))
	for _, resource := range resources {
		rtype, _ := resource["type"].(string)
		byType[rtype] = resource
	}
	return byType
}

func doctorTestAssertResource(t *testing.T, resources map[string]map[string]any, rtype string, rows int64, never bool) {
	t.Helper()
	resource, ok := resources[rtype]
	if !ok {
		t.Fatalf("resource %q missing from %#v", rtype, resources)
	}
	if got := resource["rows"]; got != rows {
		t.Fatalf("%s rows: want %d, got %v", rtype, rows, got)
	}
	if _, ok := resource["last_synced_at"].(string); !ok && !never {
		t.Fatalf("%s last_synced_at missing from %#v", rtype, resource)
	}
	if got := resource["staleness"]; (got == "never") != never {
		t.Fatalf("%s staleness never=%t, got %v", rtype, never, got)
	}
}

func TestDoctorCacheCannotDeclareOnlyFulltextFresh(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_DATA_DIR", t.TempDir())
	path, err := defaultDBPath("zotio")
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenWithContext(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SaveSyncState("fulltext", "", 0); err != nil {
		t.Fatal(err)
	}
	if rep := collectCacheReport(t.Context(), "1h"); rep["status"] != "unknown" {
		t.Fatalf("cache = %v, want no freshness verdict without a default resource", rep)
	}
}

func TestDoctorCacheIgnoresTailCursorAndRejectsNewerSchema(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path, err := defaultDBPath("zotio")
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenWithContext(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SaveSyncState("items", "", 0); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveLibraryVersion("tail:items", "https://api.zotero.org/users/1", 6); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveSyncState("fulltext", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().Exec(`UPDATE sync_state SET last_synced_at = ? WHERE resource_type = 'fulltext'`, time.Now().Add(-48*time.Hour).UTC()); err != nil {
		t.Fatal(err)
	}
	if rep := collectCacheReport(context.Background(), "1h"); rep["status"] != "fresh" {
		t.Fatalf("cache = %v, want fresh: no plain sync refreshes the tail cursor or the full text", rep)
	}
	if _, err := db.DB().Exec(fmt.Sprintf("PRAGMA user_version = %d", store.StoreSchemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	if rep := collectCacheReport(context.Background(), "1h"); rep["status"] != "error" {
		t.Fatalf("cache = %v, want error for a schema this binary refuses", rep)
	}
}
