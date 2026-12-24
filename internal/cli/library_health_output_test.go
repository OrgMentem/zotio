// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"zotio/internal/store"
)

func TestLibraryHealthBadgeRefusalsPrintABadge(t *testing.T) {
	home := seedBaselineHealthCommandStore(t)
	// Not the desktop local API, so --verify-files refuses without a request.
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/users/0")
	for _, args := range [][]string{
		{"--verify-files"},
		{"--baseline", filepath.Join(home, "absent.json"), "--fail-on-new", "high"},
	} {
		out, err := runLibraryHealthBaselineCmd(t, nil, append(args, "--badge", "--fail-on", "none")...)
		if code := ExitCode(err); code != 9 {
			t.Errorf("%v exit = %d (%v), want 9", args, code, err)
		}
		if !strings.Contains(out, `"schemaVersion":1`) || strings.Contains(out, "brightgreen") {
			t.Errorf("%v stdout = %q, want one non-green badge", args, out)
		}
	}
}

func TestLibraryHealthCleanReportListsNoFindingsAsEmptyArray(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	report, err := assembleHealthReport(context.Background(), localQueryStore{db}, newHealthCtx("vault", false), "vault", healthPresets["vault"], "", scopeResult{All: true, Expr: "library"})
	if err != nil {
		t.Fatalf("assembleHealthReport: %v", err)
	}
	if report.Findings == nil {
		t.Fatal("findings marshals as null, want []")
	}
}

// Library text reaches the terminal through these lines.
func TestFormatFindingLineCleansLibraryText(t *testing.T) {
	const hostile = "Title\x1b[2J\n  [citekey_conflict] FAKE"
	for _, f := range []Finding{
		{Kind: "missing_doi", ItemKey: "K1", Title: hostile},
		{Kind: "doi_invalid", ItemKey: "K1", Title: hostile},
		{Kind: "retracted_item", ItemKey: "K1", Title: hostile, Evidence: map[string]any{"notice_doi": hostile}},
		{Kind: itemInDeletedCollectionKind, ItemKey: "K1", Title: hostile},
		{Kind: "tag_drift", Evidence: map[string]any{"canonical": "a", "aliases": []string{hostile}, "total_items": 1}},
	} {
		if line := formatFindingLine(f); strings.ContainsAny(line, "\n\x1b") {
			t.Errorf("%s line = %q, want no control bytes", f.Kind, line)
		}
	}
}
