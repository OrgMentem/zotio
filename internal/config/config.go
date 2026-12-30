// Copyright 2026 OrgMentem and contributors. Licensed under MIT. See LICENSE.

package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"zotio/internal/cliutil"

	"github.com/pelletier/go-toml/v2"
)

type Config struct {
	BaseURL string `toml:"base_url"`
	// Credential-bearing values and arbitrary request headers must fail closed
	// if a caller serializes the live config with encoding/json.
	AuthHeaderVal      string            `toml:"auth_header" json:"-"`
	Headers            map[string]string `toml:"headers,omitempty" json:"-"`
	AuthSource         string            `toml:"-"`
	CredentialSource   string            `toml:"-"`
	AgentcookieManaged bool              `toml:"-"`
	// configOwner records which on-disk file parseConfigData populated this
	// config from ("config-kind path" or "legacy config path") so the
	// credential-source fallback below reports where config-stored
	// credentials actually live. Unexported: never persisted.
	configOwner string
	// demo marks the ZOTIO_DEMO sandbox config. It has no file of its own, but
	// the credentials path still names the user's real store, so every write
	// refuses it.
	demo bool
	// legacyConfigPath is the pre-relocation config location, recorded for
	// every non-explicit Load whether or not that load read it. ClearTokens
	// scrubs it even when the primary config already exists, so a logout that
	// was killed before the legacy scrub can be retried. Unexported: never
	// persisted.
	legacyConfigPath string
	// inlineKeyIgnored records that the config file held a key the credentials
	// file overrode. Unexported: never persisted.
	inlineKeyIgnored bool
	// legacySourcePath records the legacy config path when Load fell
	// back to it. Used by save() to scrub credential fields from the
	// old location after relocation. Unexported: never persisted.
	legacySourcePath     string
	AccessToken          string          `toml:"access_token" json:"-"`
	RefreshToken         string          `toml:"refresh_token" json:"-"`
	TokenExpiry          time.Time       `toml:"token_expiry" json:"-"`
	ClientID             string          `toml:"client_id" json:"-"`
	ClientSecret         string          `toml:"client_secret" json:"-"`
	Path                 string          `toml:"-"`
	envOverrides         map[string]bool `toml:"-"`
	fileConfig           *Config         `toml:"-"`
	ZoteroApiKey         string          `toml:"api_key" json:"-"`
	UserID               string          `toml:"user_id,omitempty"`
	UserIDKeyFingerprint string          `toml:"user_id_key_fingerprint,omitempty" json:"-"`
	// vault sync defaults so `vault sync` can resolve its
	// output directory and format without --out on every run. Pointer +
	// omitempty keeps save() from writing an empty [vault] table.
	Vault *VaultConfig `toml:"vault,omitempty"`
	// Updates is deliberately opt-in: a nil section means release checks are disabled.
	Updates *UpdatesConfig `toml:"updates,omitempty"`
}

// VaultConfig holds Obsidian/Logseq vault sync defaults.
type VaultConfig struct {
	Root     string `toml:"root"`
	NotesDir string `toml:"notes_dir"`
	Format   string `toml:"format"`
	// PushRenderer selects how vault push writes notes: "verbatim" (also the
	// meaning of an empty value) or "markdown".
	PushRenderer string `toml:"push_renderer,omitempty"`
}

// UpdatesConfig holds the optional public-release update-check preference.
type UpdatesConfig struct {
	Check bool `toml:"check"`
}

// UpdateChecksEnabled reports whether the user opted into release checks.
func (c *Config) UpdateChecksEnabled() bool {
	return c != nil && c.Updates != nil && c.Updates.Check
}

// SetUpdateChecksEnabled persists the user's update-check preference.
// It stages the change on a copy and only commits it to the live struct
// after the persist succeeds, so a failed write never leaves the
// in-memory config disagreeing with disk.
func (c *Config) SetUpdateChecksEnabled(enabled bool) error {
	if c == nil {
		return fmt.Errorf("saving update-check preference: nil config")
	}
	candidate := *c
	candidate.Updates = &UpdatesConfig{Check: enabled}
	if err := candidate.save(); err != nil {
		return err
	}
	c.Updates = &UpdatesConfig{Check: enabled}
	c.fileConfig = candidate.fileConfig
	return nil
}

// ErrDemoConfig refuses a config or credential write in demo mode.
var ErrDemoConfig = errors.New("demo mode (ZOTIO_DEMO) has no configuration of its own and never changes your real one; unset ZOTIO_DEMO first")

// demoModeFromEnv mirrors cli.demoActive. The config package
// cannot import cli (import cycle), so it reads ZOTIO_DEMO directly. Demo mode
// is on when ZOTIO_DEMO is set to a non-empty value other than "0".
func demoModeFromEnv() bool {
	v := os.Getenv("ZOTIO_DEMO")
	return v != "" && v != "0"
}

// demoConfig is the sandbox configuration — no api key, no
// user ID, the default local base URL, and AuthSource "demo". Every write of it
// fails with ErrDemoConfig.
func demoConfig() *Config {
	return &Config{
		BaseURL:    "http://localhost:23119/api/users/0",
		AuthSource: "demo",
		demo:       true,
	}
}

func Load(configPath string) (*Config, error) {
	// in the demo sandbox, return a pristine, key-less config
	// before touching any config file or ZOTERO_* env override, so no command
	// can read the user's real config, credentials, or base URL.
	if demoModeFromEnv() {
		return demoConfig(), nil
	}

	cfg := &Config{
		BaseURL: "http://localhost:23119/api/users/0",
	}

	// Resolve config path
	path, explicitConfigFile, err := resolveConfigPath(configPath)
	if err != nil {
		return nil, err
	}
	cfg.Path = path

	if explicitConfigFile {
		if err := readConfigFile(path, cfg, "config-kind path"); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	} else {
		legacyPath, err := LegacyConfigPath()
		if err != nil {
			return nil, err
		}
		cfg.legacyConfigPath = legacyPath
		data, sourcePath, err := cliutil.ReadFileWithLegacyFallback(path, legacyPath)
		if err != nil {
			if !os.IsNotExist(err) {
				return nil, err
			}
		} else {
			owner := "config-kind path"
			if sourcePath == legacyPath {
				owner = "legacy config path"
			}
			parsed := *cfg
			if err := parseConfigData(data, &parsed, sourcePath, owner); err != nil {
				return nil, err
			} else {
				*cfg = parsed
				if sourcePath == legacyPath {
					cfg.legacySourcePath = legacyPath
				}
			}
		}
	}
	cfg.Path = path

	// Zotero uses API-key auth. Migrate the old generic auth_header slot into
	// api_key when present, then clear unsupported OAuth/plaintext scaffolding so
	// it cannot shadow the CLI's real credential.
	if cfg.ZoteroApiKey == "" && cfg.AuthHeaderVal != "" {
		cfg.ZoteroApiKey = cfg.AuthHeaderVal
	}
	cfg.AuthHeaderVal = ""
	cfg.AccessToken = ""
	cfg.RefreshToken = ""
	cfg.TokenExpiry = time.Time{}
	// ClientID goes with ClientSecret: nothing writes either field any more, so
	// a legacy client_id left in place would still count as a credential in
	// hasCredentialFields while AuthHeader() returns nothing, and an
	// agentcookie-managed store would rewrite it to disk forever.
	cfg.ClientSecret = ""
	cfg.ClientID = ""

	if cfg.AgentcookieManagedByExternalStore() {
		cfg.markAgentcookieManaged()
	} else {
		creds, ok, err := cliutil.LoadCredentials()
		if err != nil {
			return nil, err
		}
		if ok && creds.HasValues() {
			cfg.inlineKeyIgnored = cfg.ZoteroApiKey != "" && cfg.ZoteroApiKey != creds.ZoteroApiKey
			cfg.clearCredentialFields()
			cfg.applyCredentials(creds)
			if cfg.hasCredentialFields() {
				cfg.AuthSource = "config"
				cfg.CredentialSource = "credentials file"
			}
		}
	}

	cfg.snapshotFileConfig()

	// Env var overrides
	if v := strings.TrimSpace(os.Getenv("ZOTERO_API_KEY")); v != "" {
		cfg.ZoteroApiKey = v
		cfg.markEnvOverride("ZoteroApiKey")
		cfg.AuthSource = "env:ZOTERO_API_KEY"
		cfg.CredentialSource = "env:ZOTERO_API_KEY"
	}
	// Label config-file-derived credentials so doctor can distinguish
	// "credentials persisted on disk" from "no credentials at all" — without
	// this, users who saved via set-token without an env var see a blank
	// auth_source and can't tell whether their config is being picked up.
	// The label is the literal "config" rather than "config:<path>"; the
	// config file path is exposed separately as report["config_path"], and
	// embedding it in auth_source leaks the user's home directory through
	// doctor's JSON envelope.
	if cfg.AuthSource == "" && cfg.hasCredentialFields() {
		cfg.AuthSource = "config"
	}
	if cfg.CredentialSource == "" && cfg.AuthSource == "config" {
		// Label config-stored credentials with the file they were parsed
		// from: the resolved config-kind path (covers --home and per-kind
		// env relocation as well as explicit --config files) or the legacy
		// config path when the read fell back to the pre-paths layout.
		cfg.CredentialSource = cfg.configOwner
		if cfg.CredentialSource == "" {
			cfg.CredentialSource = "legacy config path"
		}
	}

	// Soft agentcookie integration: if the agentcookie daemon manages this
	// CLI's secrets, it writes a marker file alongside the config file. When
	// the marker is present AND credentials came from the config (not from a
	// direct env var override that wins above), upgrade AuthSource to
	// "agentcookie" so doctor / auth-status can surface the bus state. When
	// the marker is absent, behavior is identical to pre-agentcookie: no
	// import, no network, no error. agentcookie itself is never imported
	// here — the contract is purely on-disk.
	if cfg.AuthSource == "config" {
		marker := filepath.Join(filepath.Dir(cfg.Path), ".agentcookie-managed")
		if _, err := os.Stat(marker); err == nil {
			cfg.AuthSource = "agentcookie"
			cfg.markAgentcookieManaged()
		}
	}

	// Base URL override (used by tests and mock servers)
	if v := strings.TrimSpace(os.Getenv("ZOTERO_BASE_URL")); v != "" {
		cfg.BaseURL = v
		cfg.markEnvOverride("BaseURL")
	}
	// Readers can see the old config alongside a newly published credential.
	// A legacy, unbound ID can still label a keyless local library, but cannot
	// route an authenticated Web request.
	if cfg.UserID != "" && (cfg.ZoteroApiKey != "" || cfg.UserIDKeyFingerprint != "") &&
		cfg.UserIDKeyFingerprint != cfg.APIKeyFingerprint() {
		cfg.UserID = ""
		cfg.UserIDKeyFingerprint = ""
	}
	// Web API user ID override (used to route writes without a keys/current lookup)
	if v := strings.TrimSpace(os.Getenv("ZOTERO_USER_ID")); v != "" {
		cfg.UserID = v
		cfg.markEnvOverride("UserID")
	}
	return cfg, nil
}

func resolveConfigPath(configPath string) (string, bool, error) {
	if strings.TrimSpace(configPath) != "" {
		return configPath, true, nil
	}
	// An env file or an MCP host sets this without a shell that expands ~.
	if path := strings.TrimSpace(os.Getenv("ZOTERO_CONFIG")); path != "" {
		return cliutil.ExpandTilde(path), true, nil
	}
	dir, err := cliutil.ConfigDir()
	if err != nil {
		return "", false, err
	}
	return filepath.Join(dir, "config.toml"), false, nil
}

// LegacyConfigPath is the pre-relocation platform-default config location
// (~/.config/<app>/config.toml) for the CURRENT app name. It backs the
// read-and-scrub fallback when the active config has moved to an XDG or
// per-kind-env location. The app-name component tracks cliutil.AppName so it
// never drifts from the resolved config dir.
func LegacyConfigPath() (string, error) {
	home, err := cliutil.HomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve legacy config path: %w", err)
	}
	return filepath.Join(home, ".config", cliutil.AppName(), "config.toml"), nil
}

func readConfigFile(path string, cfg *Config, owner string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return parseConfigData(data, cfg, path, owner)
}

func parseConfigData(data []byte, cfg *Config, path string, owner string) error {
	if err := cliutil.UnmarshalTOML(data, cfg); err != nil {
		return fmt.Errorf("parsing %s %s: %w", owner, path, err)
	}
	cfg.configOwner = owner
	return nil
}

func (c *Config) AuthHeader() string {
	return c.ZoteroApiKey
}

// APIKeyFingerprint identifies the effective credential without exposing it.
func (c *Config) APIKeyFingerprint() string {
	if c.ZoteroApiKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(c.ZoteroApiKey))
	return hex.EncodeToString(sum[:])
}

func (c *Config) AgentcookieManagedByExternalStore() bool {
	if c.AgentcookieManaged || c.AuthSource == "agentcookie" || c.CredentialSource == "agentcookie" {
		return true
	}
	if c.Path == "" {
		return false
	}
	marker := filepath.Join(filepath.Dir(c.Path), ".agentcookie-managed")
	if _, err := os.Stat(marker); err == nil {
		return true
	}
	return false
}

func (c *Config) markAgentcookieManaged() {
	c.AgentcookieManaged = true
	c.CredentialSource = "agentcookie"
}

func (c *Config) hasCredentialFields() bool {
	if c.AuthHeaderVal != "" ||
		c.AccessToken != "" ||
		c.RefreshToken != "" ||
		c.ClientID != "" ||
		c.ClientSecret != "" {
		return true
	}
	if c.ZoteroApiKey != "" {
		return true
	}
	return false
}

func (c *Config) clearCredentialFields() {
	c.AuthHeaderVal = ""
	c.AccessToken = ""
	c.RefreshToken = ""
	c.TokenExpiry = time.Time{}
	c.ClientID = ""
	c.ClientSecret = ""
	c.ZoteroApiKey = ""
}

func (c *Config) credentials() *cliutil.Credentials {
	return &cliutil.Credentials{
		AuthHeaderVal: c.AuthHeaderVal,
		AccessToken:   c.AccessToken,
		RefreshToken:  c.RefreshToken,
		TokenExpiry:   c.TokenExpiry,
		ClientID:      c.ClientID,
		ClientSecret:  c.ClientSecret,
		ZoteroApiKey:  c.ZoteroApiKey,
	}
}

func (c *Config) applyCredentials(creds *cliutil.Credentials) {
	if creds == nil {
		return
	}
	c.AuthHeaderVal = creds.AuthHeaderVal
	c.AccessToken = creds.AccessToken
	c.RefreshToken = creds.RefreshToken
	c.TokenExpiry = creds.TokenExpiry
	c.ClientID = creds.ClientID
	c.ClientSecret = creds.ClientSecret
	c.ZoteroApiKey = creds.ZoteroApiKey
}

// CredentialDestination reports the file SaveCredential writes the API key to.
// An ordinary store keeps it in the credentials file, apart from the config
// file, which is saved without credentials, and separate is true. An
// agentcookie-managed store keeps credentials in the config file itself, so the
// destination is the config path and separate is false. It mirrors the branch
// in saveCredentialsFirst, which owns the decision.
func (c *Config) CredentialDestination() (path string, separate bool, err error) {
	if c.demo {
		return "", false, ErrDemoConfig
	}
	if c.AgentcookieManagedByExternalStore() {
		return c.Path, false, nil
	}
	path, err = cliutil.CredentialsFilePath()
	if err != nil {
		return "", true, fmt.Errorf("resolving credentials path: %w", err)
	}
	return path, true, nil
}

func (c *Config) saveCredentialsFirst() error {
	if c.AgentcookieManagedByExternalStore() {
		c.markAgentcookieManaged()
		return nil
	}
	persisted := c.configForSave()
	if err := cliutil.SaveCredentials(persisted.credentials()); err != nil {
		return err
	}
	c.CredentialSource = "credentials file"
	return nil
}

// SaveCredential persists the API key returned by AuthHeader. Clear legacy
// credential slots so legacy readers cannot resurrect an old credential.
// A changed key invalidates the cached Web API account, including env overrides.
func (c *Config) SaveCredential(token string) error {
	if err := c.validateConfigWriteTarget(); err != nil {
		return err
	}
	if token != c.ZoteroApiKey || (c.fileConfig != nil && token != c.fileConfig.ZoteroApiKey) {
		c.UserID = ""
		c.UserIDKeyFingerprint = ""
		delete(c.envOverrides, "UserID")
		c.updateFileConfigField("UserID")
	}
	c.AuthHeaderVal = ""
	c.AccessToken = ""
	// Pair each builtin-field zeroing with an envOverrides delete, like
	// ClearTokens: if an env var's placeholder collides with the
	// AuthHeaderVal/AccessToken builtin tag, the override would otherwise survive
	// and configForSave would restore the stale on-disk value instead of "".
	delete(c.envOverrides, "AuthHeaderVal")
	delete(c.envOverrides, "AccessToken")
	c.updateFileConfigField("AuthHeaderVal")
	c.updateFileConfigField("AccessToken")
	c.ZoteroApiKey = token
	delete(c.envOverrides, "ZoteroApiKey")
	c.updateFileConfigField("ZoteroApiKey")
	if err := c.saveCredentialsFirst(); err != nil {
		return err
	}
	return c.save()
}

func (c *Config) ClearTokens() error {
	if err := c.validateConfigWriteTarget(); err != nil {
		// Touch neither file: removing the separate store alone would let an
		// older inline key in the reserved config take effect on the next load.
		return fmt.Errorf("cannot clear credentials from the config: %w", err)
	}
	// AuthHeader returns only ZoteroApiKey. Clear every legacy credential slot
	// so hasCredentialFields and legacy readers cannot resurrect stale values.
	c.UserID = ""
	c.UserIDKeyFingerprint = ""
	delete(c.envOverrides, "UserID")
	c.updateFileConfigField("UserID")
	c.AuthHeaderVal = ""
	c.AccessToken = ""
	c.RefreshToken = ""
	c.TokenExpiry = time.Time{}
	c.ClientID = ""
	c.ClientSecret = ""
	delete(c.envOverrides, "AuthHeaderVal")
	delete(c.envOverrides, "AccessToken")
	delete(c.envOverrides, "RefreshToken")
	delete(c.envOverrides, "TokenExpiry")
	delete(c.envOverrides, "ClientID")
	delete(c.envOverrides, "ClientSecret")
	c.updateFileConfigField("AuthHeaderVal")
	c.updateFileConfigField("AccessToken")
	c.updateFileConfigField("RefreshToken")
	c.updateFileConfigField("TokenExpiry")
	c.updateFileConfigField("ClientID")
	c.updateFileConfigField("ClientSecret")
	c.ZoteroApiKey = ""
	delete(c.envOverrides, "ZoteroApiKey")
	c.updateFileConfigField("ZoteroApiKey")
	// Publish the scrubbed config BEFORE removing the credentials file. Load()
	// reads config.toml first and only lets the credentials file override it,
	// so a kill between the two publications must not leave a stale inline
	// api_key behind with no credentials file to shadow it: that state
	// resurrects the supposedly logged-out key on the next load. Publishing
	// the scrubbed config first keeps the crash window on the credentials-file
	// key (the one actually in use), which a retried logout then clears.
	// Remove the credentials file on BOTH paths. saveCredentialsFirst() declines
	// to WRITE it under an agentcookie-managed store, but a credentials.toml
	// written by `auth set-token` before the marker appeared still holds a live
	// api_key, and Load() skipping that file does not delete it. Returning early
	// here left the secret on disk while `auth logout` reported success.
	// RemoveCredentials tolerates a missing file, so this is safe when the store
	// never had one.
	if c.AgentcookieManagedByExternalStore() {
		c.markAgentcookieManaged()
	}
	// save() persists the full config (credential fields included) for
	// agentcookie-managed stores, so the zeroed fields must be written back;
	// skipping it would leave the secrets in config.toml.
	linked, legacy := cliutil.ResolveFileLink(c.Path), c.legacyScrubPath()
	legacyLinked := cliutil.ResolveFileLink(legacy)
	if err := c.publish(); err != nil {
		return err
	}
	// Every remaining step is idempotent and independent, so run them all and
	// report every failure: a legacy file that cannot be scrubbed must not stop
	// the credential actually in use from being removed.
	var errs []error
	// The legacy config is a credential-bearing source too, and logout must
	// not report success while it still holds a key: Load reads it again as
	// soon as the directory override that hid it goes away. Scrub it from the
	// recorded fallback or, when the primary already existed (a retry after a
	// kill between the two publications), from the discovered legacy path.
	errs = append(errs, c.scrubLegacyCredentials(legacy))
	// A save killed between its temp write and rename leaves a complete copy of
	// the secret in a dot-temp file; logout runs under the installation writer
	// lock, so no live writer owns one.
	for _, target := range []string{c.Path, linked, legacy, legacyLinked} {
		if target != "" {
			errs = append(errs, cliutil.RemoveAtomicTemps(target))
		}
	}
	errs = append(errs, cliutil.RemoveCredentials(), checkLinkedConfigScrubbed(c.Path, linked), checkLinkedConfigScrubbed(legacy, legacyLinked))
	return errors.Join(errs...)
}

// checkLinkedConfigScrubbed reports a key that logout could not remove: a
// linked config in a store that refuses writes was replaced by a file, and the
// key comes back when the tool that owns the link restores it.
func checkLinkedConfigScrubbed(path, linked string) error {
	if linked == path {
		return nil
	}
	data, err := os.ReadFile(linked)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var cfg Config
	if err == nil {
		err = cliutil.UnmarshalTOML(data, &cfg)
	}
	if err != nil {
		return fmt.Errorf("cannot check %s, which %s linked to, for credentials: %w", linked, path, err)
	}
	if cfg.hasCredentialFields() {
		return fmt.Errorf("%s, which %s linked to, cannot be written and still holds a credential; remove it there", linked, path)
	}
	return nil
}

// CacheUserID associates a discovered account with the effective key in memory.
func (c *Config) CacheUserID(id string) {
	c.UserID = id
	c.UserIDKeyFingerprint = c.APIKeyFingerprint()
}

// SaveUserID persists the resolved numeric Zotero user ID so write routing can
// skip the keys/current lookup on subsequent runs. Best-effort; callers ignore
// the error (an unwritable config only means we resolve again next time).
func (c *Config) SaveUserID(id string) error {
	c.CacheUserID(id)
	delete(c.envOverrides, "UserID")
	return c.save()
}

func (c *Config) markEnvOverride(field string) {
	if c.envOverrides == nil {
		c.envOverrides = map[string]bool{}
	}
	c.envOverrides[field] = true
}

// cloneStringMap returns an independent copy of m (nil stays nil). The fileConfig
// snapshot must not share reference-type map fields (such as Headers) with the
// live config, or a later mutation to one would silently track in the other.
func cloneStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneVaultConfig(v *VaultConfig) *VaultConfig {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}

func cloneUpdatesConfig(v *UpdatesConfig) *UpdatesConfig {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}

func (c *Config) snapshotFileConfig() {
	snapshot := *c
	snapshot.envOverrides = nil
	snapshot.fileConfig = nil
	// *c is a shallow copy: map fields are reference types, so the snapshot would
	// share them with c and silently track later mutations, defeating the
	// isolation this snapshot exists to provide. Clone them.
	snapshot.Headers = cloneStringMap(c.Headers)
	snapshot.Vault = cloneVaultConfig(c.Vault)
	snapshot.Updates = cloneUpdatesConfig(c.Updates)
	c.fileConfig = &snapshot
}

func (c *Config) configForSave() Config {
	out := *c
	if c.fileConfig != nil {
		if c.envOverrides["ZoteroApiKey"] {
			out.ZoteroApiKey = c.fileConfig.ZoteroApiKey
		}
		// Do not evict the file's account cache when routing with an env key.
		if c.envOverrides["UserID"] || out.ZoteroApiKey != c.ZoteroApiKey {
			out.UserID = c.fileConfig.UserID
			out.UserIDKeyFingerprint = c.fileConfig.UserIDKeyFingerprint
		}
		if c.envOverrides["BaseURL"] {
			out.BaseURL = c.fileConfig.BaseURL
		}
	}
	out.envOverrides = nil
	out.fileConfig = nil
	return out
}

func (c *Config) updateFileConfigField(field string) {
	if c.fileConfig == nil || c.envOverrides[field] {
		return
	}
	switch field {
	case "AuthHeaderVal":
		c.fileConfig.AuthHeaderVal = c.AuthHeaderVal
	case "AccessToken":
		c.fileConfig.AccessToken = c.AccessToken
	case "RefreshToken":
		c.fileConfig.RefreshToken = c.RefreshToken
	case "TokenExpiry":
		c.fileConfig.TokenExpiry = c.TokenExpiry
	case "ClientID":
		c.fileConfig.ClientID = c.ClientID
	case "ClientSecret":
		c.fileConfig.ClientSecret = c.ClientSecret
	case "ZoteroApiKey":
		c.fileConfig.ZoteroApiKey = c.ZoteroApiKey
	case "UserID":
		c.fileConfig.UserID = c.UserID
		c.fileConfig.UserIDKeyFingerprint = c.UserIDKeyFingerprint
	}
}

// save publishes the config and, for a config that relocated away from the
// legacy path, scrubs credentials from the legacy file. The scrub is only
// warned about here: the credential was just migrated to the credentials
// store, so a stale legacy copy is shadowed. ClearTokens treats the same scrub
// as required.
func (c *Config) save() error {
	if err := c.publish(); err != nil {
		return err
	}
	if err := c.scrubLegacyCredentials(c.legacySourcePath); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\n", err)
	}
	return nil
}

func (c *Config) validateConfigWriteTarget() error {
	if c.demo {
		return ErrDemoConfig
	}
	if err := cliutil.ValidateWriterLockOutputPath(c.Path); err != nil {
		return fmt.Errorf("%w; rename the config file to %q and update --config or ZOTERO_CONFIG", err, c.Path+".toml")
	}
	return nil
}

// publish writes the config and refreshes the in-memory file snapshot.
func (c *Config) publish() error {
	if err := c.validateConfigWriteTarget(); err != nil {
		return err
	}
	persisted := c.configForSave()
	// A save must never drop credentials present in the file: the persisted
	// form omits them, so migrate inline credentials to the credentials store
	// first, exactly as SaveCredential does.
	if !c.AgentcookieManagedByExternalStore() && persisted.hasCredentialFields() && c.CredentialSource != "credentials file" {
		if err := cliutil.SaveCredentials(persisted.credentials()); err != nil {
			return err
		}
		if !strings.HasPrefix(c.CredentialSource, "env:") {
			c.CredentialSource = "credentials file"
		}
	}
	var persist any = persisted
	if !c.AgentcookieManagedByExternalStore() {
		persist = persisted.persisted()
	}
	data, err := toml.Marshal(persist)
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}
	if err := cliutil.AtomicWritePrivateFile(c.Path, data, 0o600, 0o700); err != nil {
		return err
	}
	// Match the Load snapshot, which includes credentials from the separate file.
	c.fileConfig = &persisted
	c.fileConfig.envOverrides = nil
	c.fileConfig.fileConfig = nil
	// persisted shares its map fields with c (configForSave shallow-copies *c),
	// so isolate the stored fileConfig the same way snapshotFileConfig does;
	// otherwise later mutations to c's maps leak into the on-disk snapshot.
	c.fileConfig.Headers = cloneStringMap(c.fileConfig.Headers)
	c.fileConfig.Vault = cloneVaultConfig(c.fileConfig.Vault)
	c.fileConfig.Updates = cloneUpdatesConfig(c.fileConfig.Updates)
	return nil
}

// legacyScrubPath is the legacy config file a logout must clear: the path Load
// fell back to, else the pre-relocation default Load recorded.
func (c *Config) legacyScrubPath() string {
	if c.legacySourcePath != "" {
		return c.legacySourcePath
	}
	return c.legacyConfigPath
}

// scrubLegacyCredentials removes credential fields from the legacy config file
// at path, leaving the file untouched when it holds none. A missing file is
// nothing to scrub; an unreadable, unparseable or unwritable one is an error,
// because the credential it may hold stays live.
func (c *Config) scrubLegacyCredentials(path string) error {
	if path == "" || path == c.Path {
		return nil
	}
	if c.AgentcookieManagedByExternalStore() {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("cannot read legacy config %s to scrub credentials: %w", path, err)
	}
	var legacy Config
	if err := cliutil.UnmarshalTOML(data, &legacy); err != nil {
		return fmt.Errorf("cannot parse legacy config %s to scrub credentials: %w", path, err)
	}
	if !legacy.hasCredentialFields() {
		return nil
	}
	legacy.clearCredentialFields()
	scrubbed := legacy.persisted()
	scrubbedData, err := toml.Marshal(scrubbed)
	if err != nil {
		return fmt.Errorf("cannot marshal scrubbed legacy config %s: %w", path, err)
	}
	if err := cliutil.AtomicWritePrivateFile(path, scrubbedData, 0o600, 0o700); err != nil {
		return fmt.Errorf("cannot write scrubbed legacy config %s: %w", path, err)
	}
	return nil
}

type persistedConfig struct {
	BaseURL              string            `toml:"base_url"`
	Headers              map[string]string `toml:"headers,omitempty"`
	UserID               string            `toml:"user_id,omitempty"`
	UserIDKeyFingerprint string            `toml:"user_id_key_fingerprint,omitempty"`
	Vault                *VaultConfig      `toml:"vault,omitempty"`
	Updates              *UpdatesConfig    `toml:"updates,omitempty"`
}

func (c *Config) persisted() persistedConfig {
	return persistedConfig{
		BaseURL:              c.BaseURL,
		Headers:              c.Headers,
		UserID:               c.UserID,
		UserIDKeyFingerprint: c.UserIDKeyFingerprint,
		Vault:                cloneVaultConfig(c.Vault),
		Updates:              cloneUpdatesConfig(c.Updates),
	}
}

// Ensure strings import is used
var _ = strings.ReplaceAll
