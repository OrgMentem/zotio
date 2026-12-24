// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"zotio/internal/store"
)

func TestHealthJSONScopesCommandsToTheGroup(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("ZOTERO_PROFILE", "")
	t.Setenv("ZOTERO_GROUP", "123")
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/users/0")
	path, err := defaultDBPathFor("123", "zotio")
	if err != nil {
		t.Fatalf("db path: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", baselineSeedHealthItems()); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.SaveSyncState("items", "", 9); err != nil {
		t.Fatalf("sync state: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	data, err := mustResolveMCPLibrary(t).HealthJSON(context.Background(), "")
	if err != nil {
		t.Fatalf("HealthJSON: %v", err)
	}
	var report healthReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var commands []string
	for _, f := range report.Findings {
		if f.RecommendedAction != nil && f.RecommendedAction.Command != "" {
			commands = append(commands, f.RecommendedAction.Command)
		}
	}
	for _, step := range report.RemediationPlan {
		commands = append(commands, step.Command)
	}
	if len(commands) == 0 {
		t.Fatal("no copyable commands")
	}
	for _, command := range commands {
		if !strings.Contains(command, "--group 123") {
			t.Errorf("command %q does not name the group", command)
		}
	}
}
