// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// HealthJSON runs the local library-health report for scopeExpr and returns its
// indented JSON form for MCP callers.
func (l MCPLibrary) HealthJSON(ctx context.Context, scopeExpr string) ([]byte, error) {
	db, err := l.openStoreForRead(ctx)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return json.MarshalIndent(map[string]any{
			"synced": false,
			"note":   "local store not synced; run sync",
		}, "", "  ")
	}
	defer db.Close()
	// A report over part of the library reads as a clean one.
	ready, _, err := importItemsMirrorReady(ctx, db)
	if err != nil {
		return nil, err
	}
	if !ready {
		return json.MarshalIndent(map[string]any{
			"synced": false,
			"note":   "the items mirror has no completed sync pass, so a report would cover only part of the library; run sync",
		}, "", "  ")
	}
	qs := localQueryStore{db}
	flags := l.scopeFlags(ctx)

	trimmed := strings.TrimSpace(scopeExpr)
	scope := scopeResult{All: true, Expr: "library"}
	if trimmed != "" && trimmed != "library" {
		spec, err := parseScopeSpec(trimmed)
		if err != nil {
			return nil, err
		}
		scope, err = resolveScopeLive(ctx, flags, qs, spec)
		if err != nil {
			return nil, err
		}
		if scope.Precondition != "" {
			return json.MarshalIndent(map[string]any{
				"scope":        scope.Expr,
				"precondition": scope.Precondition,
				"detail":       scope.PreconditionDetail,
				"note":         "scope requires the Zotero desktop local API, which is not available; open Zotero and retry",
			}, "", "  ")
		}
	}
	if err := validateHealthItemScope(ctx, flags, qs, scope); err != nil {
		return nil, err
	}

	var syncedAt *time.Time
	_, lastSynced, _, err := db.GetSyncStateContext(ctx, "items")
	if err != nil {
		return nil, err
	}
	if !lastSynced.IsZero() {
		syncedAt = &lastSynced
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	healthCtx := &healthContext{
		src:    FindingSource{Kind: "local", SyncedAt: syncedAt},
		preset: "all",
		limit:  0,
		flags:  flags,
	}

	report, err := assembleHealthReport(ctx, qs, healthCtx, "all", healthPresets["all"], "", scope)
	if err != nil {
		return nil, err
	}
	scopeHealthReportCommands(&report, flags)
	return json.MarshalIndent(report, "", "  ")
}
