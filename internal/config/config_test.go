// Copyright 2026 OrgMentem and contributors. Licensed under MIT. See LICENSE.

package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zotio/internal/cliutil"

	"github.com/pelletier/go-toml/v2"
)

func TestLegacyConfigPathRejectsRelativeHome(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", "rel")
	path, err := LegacyConfigPath()
	if err == nil || !strings.Contains(err.Error(), `home directory "rel" is not absolute`) {
		t.Fatalf("LegacyConfigPath = %q, %v; want invalid home error", path, err)
	}
	if path != "" {
		t.Errorf("LegacyConfigPath = %q, want no relative path", path)
	}
}

func TestSaveCredentialPersistsAPIKeyWhereAuthHeaderReadsAndScrubsConfigFile(t *testing.T) {
	home := authConfigHome(t)
	cfgPath := filepath.Join(home, "config.toml")

	seed := "auth_header = \"legacy-header\"\naccess_token = \"legacy-bearer\"\n"
	if err := os.WriteFile(cfgPath, []byte(seed), 0o600); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	// Legacy slots survive Load only via the credentials file, so seed it too.
	if err := cliutil.SaveCredentials(&cliutil.Credentials{AuthHeaderVal: "legacy-header", AccessToken: "legacy-bearer"}); err != nil {
		t.Fatalf("seed credentials: %v", err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg.AuthHeaderVal = "legacy-header"
	cfg.AccessToken = "legacy-bearer"
	if err := cfg.SaveCredential("secret-token"); err != nil {
		t.Fatalf("SaveCredential: %v", err)
	}

	// Load() zeroes legacy slots in memory, so only the raw bytes can prove
	// SaveCredential scrubbed them from disk (config and credentials files).
	credPath, err := cliutil.CredentialsFilePath()
	if err != nil {
		t.Fatalf("credentials path: %v", err)
	}
	for _, p := range []string{cfgPath, credPath} {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		for _, stale := range []string{"legacy-header", "legacy-bearer"} {
			if strings.Contains(string(raw), stale) {
				t.Fatalf("%s still contains %q after SaveCredential:\n%s", p, stale, raw)
			}
		}
	}
	credRaw, err := os.ReadFile(credPath)
	if err != nil {
		t.Fatalf("read credentials: %v", err)
	}
	var creds cliutil.Credentials
	if err := toml.Unmarshal(credRaw, &creds); err != nil {
		t.Fatalf("decode credentials: %v", err)
	}
	if got := creds.ZoteroApiKey; got != "secret-token" {
		t.Fatalf("credentials API key = %q, want saved API key", got)
	}

	reloaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := reloaded.AuthHeader(); got != "secret-token" {
		t.Fatalf("AuthHeader() after reload = %q, want saved API key", got)
	}
	if reloaded.AccessToken != "" || reloaded.AuthHeaderVal != "" {
		t.Fatalf("legacy credential slots survived reload: auth_header=%q access_token=%q", reloaded.AuthHeaderVal, reloaded.AccessToken)
	}
	if got := reloaded.ZoteroApiKey; got != "secret-token" {
		// AuthHeader() already asserted above; this keeps the persisted-field
		// check without re-reading the file through a deleted helper.
		t.Fatalf("reloaded ZoteroApiKey = %q, want saved API key", got)
	}
}

func TestSaveUserIDKeepsInlineAPIKey(t *testing.T) {
	home := authConfigHome(t)
	cfgPath := filepath.Join(home, "config.toml")
	body := "base_url = \"http://localhost:23119/api/users/0\"\napi_key = \"inline-secret\"\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.SaveUserID("12345"); err != nil {
		t.Fatalf("SaveUserID: %v", err)
	}
	reloaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := reloaded.AuthHeader(); got != "inline-secret" {
		t.Fatalf("AuthHeader() after SaveUserID = %q, want the inline key preserved", got)
	}
	if reloaded.UserID != "12345" {
		t.Fatalf("UserID = %q, want 12345", reloaded.UserID)
	}
}

func TestSaveScrubsLegacyCredentialsWhenConfigRelocates(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	legacyPath := filepath.Join(home, "legacy.toml")
	newPath := filepath.Join(home, "new", "config.toml")
	legacy := "base_url = \"http://localhost:23119/api/users/0\"\napi_key = \"old-secret\"\naccess_token = \"old-bearer\"\nclient_secret = \"old-client-secret\"\n"
	if err := os.WriteFile(legacyPath, []byte(legacy), 0o600); err != nil {
		t.Fatalf("write legacy config: %v", err)
	}

	cfg := &Config{
		BaseURL:          "http://localhost:23119/api/users/0",
		Path:             newPath,
		legacySourcePath: legacyPath,
		envOverrides:     map[string]bool{},
	}
	if err := cfg.save(); err != nil {
		t.Fatalf("save relocated config: %v", err)
	}

	data, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatalf("read scrubbed legacy config: %v", err)
	}
	if strings.Contains(string(data), "old-secret") || strings.Contains(string(data), "old-bearer") || strings.Contains(string(data), "old-client-secret") {
		t.Fatalf("legacy config still contains credential fields after scrub:\n%s", data)
	}
	if !strings.Contains(string(data), "base_url") {
		t.Fatalf("legacy scrub removed non-credential config data:\n%s", data)
	}
}

func TestConfigJSONOmitsCredentialBearingFields(t *testing.T) {
	cfg := &Config{
		BaseURL:       "https://api.example.test/users/1",
		AuthHeaderVal: "legacy-auth-secret",
		Headers:       map[string]string{"Authorization": "header-secret"},
		AccessToken:   "access-secret",
		RefreshToken:  "refresh-secret",
		TokenExpiry:   time.Unix(1_700_000_000, 0).UTC(),
		ClientID:      "client-identifier",
		ClientSecret:  "client-secret",
		ZoteroApiKey:  "zotero-api-secret",
	}

	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	for _, field := range []string{
		"AuthHeaderVal",
		"Headers",
		"AccessToken",
		"RefreshToken",
		"TokenExpiry",
		"ClientID",
		"ClientSecret",
		"ZoteroApiKey",
	} {
		if _, ok := got[field]; ok {
			t.Errorf("json output contains credential-bearing field %q: %s", field, data)
		}
	}
	for _, secret := range []string{
		"legacy-auth-secret",
		"header-secret",
		"access-secret",
		"refresh-secret",
		"client-identifier",
		"client-secret",
		"zotero-api-secret",
	} {
		if strings.Contains(string(data), secret) {
			t.Errorf("json output contains credential-bearing value %q: %s", secret, data)
		}
	}
	if got["BaseURL"] != cfg.BaseURL {
		t.Errorf("json output BaseURL = %#v, want %q", got["BaseURL"], cfg.BaseURL)
	}
}

func TestConfigUpdateChecksAreOptIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load absent config: %v", err)
	}
	if cfg.UpdateChecksEnabled() {
		t.Fatal("absent [updates] config enabled checks")
	}

	if err := os.WriteFile(path, []byte("[updates]\ncheck = true\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load opted-in config: %v", err)
	}
	if !cfg.UpdateChecksEnabled() {
		t.Fatal("[updates].check = true did not enable checks")
	}
}

func TestSetUpdateChecksEnabledFailedPersistLeavesLiveUnchanged(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load absent config: %v", err)
	}
	if cfg.UpdateChecksEnabled() {
		t.Fatal("absent [updates] config enabled checks")
	}

	// Point the save at a directory: the persist must fail.
	cfg.Path = dir
	if err := cfg.SetUpdateChecksEnabled(true); err == nil {
		t.Fatal("SetUpdateChecksEnabled to a directory succeeded, want an error")
	}
	if cfg.UpdateChecksEnabled() {
		t.Fatal("live config reports checks enabled after a failed persist")
	}

	// The same failed write in the other direction must not stick either.
	cfg.Path = cfgPath
	if err := cfg.SetUpdateChecksEnabled(true); err != nil {
		t.Fatalf("SetUpdateChecksEnabled: %v", err)
	}
	if !cfg.UpdateChecksEnabled() {
		t.Fatal("live config does not report checks after a successful persist")
	}
	cfg.Path = dir
	if err := cfg.SetUpdateChecksEnabled(false); err == nil {
		t.Fatal("SetUpdateChecksEnabled(false) to a directory succeeded, want an error")
	}
	if !cfg.UpdateChecksEnabled() {
		t.Fatal("live config reports checks disabled after a failed persist")
	}

	// A healthy path still persists and reloads.
	cfg.Path = cfgPath
	if err := cfg.SetUpdateChecksEnabled(false); err != nil {
		t.Fatalf("SetUpdateChecksEnabled(false): %v", err)
	}
	reloaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.UpdateChecksEnabled() {
		t.Fatal("reloaded config enabled checks after persisting false")
	}
}

// Windows editors save UTF-8 with a byte order mark.
func TestLoadAcceptsByteOrderMark(t *testing.T) {
	for _, name := range []string{"ZOTERO_API_KEY", "ZOTERO_BASE_URL", "ZOTERO_USER_ID", "ZOTIO_DEMO"} {
		t.Setenv(name, "")
	}
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("\xef\xbb\xbfuser_id = \"42\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UserID != "42" {
		t.Fatalf("UserID = %q, want 42", cfg.UserID)
	}
}

// A config linked from a dotfiles repository must be rewritten in place:
// replacing the link leaves the key in the linked file after a logout.
func TestClearTokensScrubsASymlinkedConfig(t *testing.T) {
	for _, name := range []string{"ZOTERO_API_KEY", "ZOTERO_BASE_URL", "ZOTERO_USER_ID", "ZOTIO_DEMO"} {
		t.Setenv(name, "")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	target := filepath.Join(home, "dotfiles", "zotio.toml")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("api_key = \"INLINE-KEY\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "config.toml")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("creating a symlink: %v", err)
	}
	cfg, err := Load(link)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ClearTokens(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("config link was replaced: %v, %v", info, err)
	}
	data, err := os.ReadFile(target)
	if err != nil || strings.Contains(string(data), "INLINE-KEY") {
		t.Fatalf("linked config after logout = %q, %v; want no key", data, err)
	}
}

// Nix links the config into a store that refuses writes; logout must still
// remove the key from the credentials file, and from a file that one links to.
func TestClearTokensWithReadOnlyConfigTargetAndLinkedCredentials(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	for _, name := range []string{"ZOTERO_API_KEY", "ZOTERO_BASE_URL", "ZOTERO_USER_ID", "ZOTIO_DEMO"} {
		t.Setenv(name, "")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ZOTERO_DATA_DIR", filepath.Join(home, "data"))
	store := filepath.Join(home, "store")
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(store, "config.toml")
	if err := os.WriteFile(target, []byte("user_id = \"1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(store, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(store, 0o700) })
	link := filepath.Join(home, "config.toml")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("creating a symlink: %v", err)
	}
	if err := cliutil.SaveCredentials(&cliutil.Credentials{AuthHeaderVal: "STORED-KEY"}); err != nil {
		t.Fatal(err)
	}
	var credentials string
	if err := filepath.WalkDir(home, func(path string, _ os.DirEntry, err error) error {
		if err == nil && filepath.Base(path) == "credentials.toml" {
			credentials = path
		}
		return err
	}); err != nil || credentials == "" {
		t.Fatalf("credentials file = %q, %v", credentials, err)
	}
	linked := filepath.Join(home, "secrets.toml")
	if err := os.Rename(credentials, linked); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(linked, credentials); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(link)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ClearTokens(); err != nil {
		t.Fatalf("logout: %v", err)
	}
	for _, path := range []string{credentials, linked} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("%s survives the logout: %v", path, err)
		}
	}

	// A key that the store does not let go must not read as logged out.
	if err := os.Chmod(store, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("api_key = \"INLINE-KEY\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Remove(link), os.Symlink(target, link), os.Chmod(store, 0o500)); err != nil {
		t.Fatal(err)
	}
	if cfg, err = Load(link); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ClearTokens(); err == nil || !strings.Contains(err.Error(), "still holds a credential") {
		t.Fatalf("logout with a key in a read-only linked config = %v, want an error that names it", err)
	}
}

// Env files and MCP hosts pass values no shell touched: a carriage return or a
// literal ~ must not send reads and writes to the default library.
func TestLoadCleansEnvironmentValues(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.WriteFile(filepath.Join(home, "work.toml"), []byte("base_url = \"https://api.zotero.org/groups/7\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZOTERO_CONFIG", "~/work.toml\r")
	t.Setenv("ZOTERO_BASE_URL", "")
	t.Setenv("ZOTERO_API_KEY", "test-key\r\n")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BaseURL != "https://api.zotero.org/groups/7" || cfg.ZoteroApiKey != "test-key" {
		t.Fatalf("base URL = %q, key = %q; want the values of the file and the trimmed key", cfg.BaseURL, cfg.ZoteroApiKey)
	}
	t.Setenv("ZOTERO_BASE_URL", "https://api.zotero.org/groups/9\r")
	if cfg, err = Load(""); err != nil || cfg.BaseURL != "https://api.zotero.org/groups/9" {
		t.Fatalf("base URL = %q, %v; want it without the carriage return", cfg.BaseURL, err)
	}
}
