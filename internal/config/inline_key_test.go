// Copyright 2026 OrgMentem and contributors. Licensed under MIT. See LICENSE.

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInlineKeyIgnored(t *testing.T) {
	for _, tc := range []struct {
		name, config, credentials string
		managed, want             bool
	}{
		{name: "different key", config: `api_key = "B"`, credentials: `api_key = "A"`, want: true},
		{name: "legacy auth_header", config: `auth_header = "B"`, credentials: `api_key = "A"`, want: true},
		{name: "credentials without a key", config: `api_key = "B"`, credentials: `client_id = "x"`, want: true},
		{name: "same key", config: `api_key = "A"`, credentials: `api_key = "A"`},
		{name: "no inline key", config: `user_id = "1"`, credentials: `api_key = "A"`},
		{name: "no credentials", config: `api_key = "B"`},
		{name: "agentcookie store", config: `api_key = "B"`, credentials: `api_key = "A"`, managed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agentcookieTestIsolate(t)
			dir := t.TempDir()
			t.Setenv("ZOTERO_DATA_DIR", dir)
			path := filepath.Join(dir, "explicit.toml")
			files := map[string]string{path: tc.config}
			if tc.credentials != "" {
				files[filepath.Join(dir, "credentials.toml")] = tc.credentials
			}
			if tc.managed {
				files[filepath.Join(dir, ".agentcookie-managed")] = ""
			}
			for name, body := range files {
				if err := os.WriteFile(name, []byte(body+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.InlineKeyIgnored(); got != tc.want {
				t.Fatalf("InlineKeyIgnored() = %v, want %v", got, tc.want)
			}
			if !tc.want {
				return
			}
			// The warning promises that a save removes the key; hold it to that.
			if err := cfg.SetUpdateChecksEnabled(true); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), `B`) {
				t.Fatalf("saved config still holds the ignored key:\n%s", data)
			}
		})
	}
}
