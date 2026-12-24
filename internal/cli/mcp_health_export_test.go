// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestHealthJSONNoStore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	data, err := mustResolveMCPLibrary(t).HealthJSON(context.Background(), "")
	if err != nil {
		t.Fatalf("HealthJSON returned error: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("HealthJSON returned invalid JSON: %v", err)
	}
	if got["synced"] != false {
		t.Fatalf("synced = %v, want false", got["synced"])
	}
	if got["note"] != "local store not synced; run sync" {
		t.Fatalf("note = %v, want local store not synced note", got["note"])
	}
}

// A mirror without a completed items pass must not read as a clean library.
func TestHealthJSONRefusesUnfinishedItemsMirror(t *testing.T) {
	seedMCPGraphStore(t) // items, but no items checkpoint

	data, err := mustResolveMCPLibrary(t).HealthJSON(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if _, report := got["findings"]; report || got["synced"] != false {
		t.Fatalf("health = %s, want synced:false and no report", data)
	}
}

// HealthJSON checks ctx before the audit starts, so only cancellation during
// the audit reaches these queries. Every check the health resource runs must
// return the request's cancellation instead of finishing its SQL; the two live
// checks are off for MCP and skip without a query.
func TestHealthResourceAuditHonorsCancelledContext(t *testing.T) {
	db := seedHealthStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for _, chk := range selectHealthChecks(healthPresets["all"]) {
		_, skip, err := chk.run(ctx, db, newHealthCtx("all", false))
		if err == nil && skip != nil {
			continue
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("check %s error = %v, want context.Canceled", chk.kind, err)
		}
	}

	if _, err := assembleHealthReport(ctx, db, newHealthCtx("all", false), "all", healthPresets["all"], "", scopeResult{All: true, Expr: "library"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("assembleHealthReport error = %v, want context.Canceled", err)
	}
}
