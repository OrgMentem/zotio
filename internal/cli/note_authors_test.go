// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zotio/internal/store"
)

// noteAuthorsItem is a synthetic item with n creators: Author01, Author02, ...
func noteAuthorsItem(t *testing.T, n int) json.RawMessage {
	t.Helper()
	creators := make([]map[string]any, 0, n)
	for i := 1; i <= n; i++ {
		creators = append(creators, map[string]any{"creatorType": "author", "lastName": fmt.Sprintf("Author%02d", i)})
	}
	raw, err := json.Marshal(map[string]any{"key": "K1", "version": 1, "data": map[string]any{
		"key": "K1", "itemType": "journalArticle", "title": "T", "citationKey": "many2020", "date": "2020", "creators": creators,
	}})
	if err != nil {
		t.Fatalf("marshal item: %v", err)
	}
	return raw
}

func TestNoteAuthorsBound(t *testing.T) {
	for _, tc := range []struct {
		creators, want int
		last           string
	}{
		{creators: 8, want: 8, last: "Author08"},
		{creators: 50, want: 50, last: "Author50"},
		{creators: 51, want: 51, last: "et al."},
		{creators: 3000, want: 51, last: "et al."},
	} {
		got := vaultItemMeta(noteAuthorsItem(t, tc.creators)).Authors
		if len(got) != tc.want || got[len(got)-1] != tc.last {
			t.Errorf("%d creators: got %d entries ending in %q, want %d ending in %q", tc.creators, len(got), got[len(got)-1], tc.want, tc.last)
		}
	}

	// A creator without a name is not a cut author.
	unnamed := make([]any, 0, 51)
	for range 50 {
		unnamed = append(unnamed, map[string]any{"lastName": "A"})
	}
	if got := noteAuthors(append(unnamed, map[string]any{})); len(got) != 50 || got[49] != "A" {
		t.Errorf("unnamed 51st creator: got %d entries ending in %q, want 50 names", len(got), got[len(got)-1])
	}
}

// The marker is not a person, so no format may link it to a note.
func TestNoteAuthorsMarkerIsNotLinked(t *testing.T) {
	raw := noteAuthorsItem(t, 51)
	note, err := noteMetadataFromItem(raw)
	if err != nil {
		t.Fatalf("noteMetadataFromItem: %v", err)
	}
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct{ got, want string }{
		"vault obsidian":    {renderVaultNote(vaultItemMeta(raw), "", "obsidian"), "  - \"[[Author50]]\"\n  - \"et al.\"\n"},
		"vault logseq":      {renderVaultNote(vaultItemMeta(raw), "", "logseq"), "[[Author50]], et al.\n"},
		"template standard": {renderStandardNoteTemplate(note, nil, false, now), `"Author50", "et al."]`},
		"template obsidian": {renderStandardNoteTemplate(note, nil, true, now), `"[[Author50]]", "et al."]`},
		"template logseq":   {renderLogseqNoteTemplate(note, nil, now), "[[Author50]], et al.\n"},
	} {
		if !strings.Contains(tc.got, tc.want) {
			t.Errorf("%s: missing %q in:\n%s", name, tc.want, tc.got)
		}
	}
}

// Citations and bundle annotations share the item metadata but keep their
// three names.
func TestNoteAuthorsLeaveCitationsUnchanged(t *testing.T) {
	raw := noteAuthorsItem(t, 8)
	bundle, _ := newSummarizeBundle(raw)
	if want := "Author01; Author02; Author03 (2020). T"; bundle.Citation != want {
		t.Errorf("citation = %q, want %q", bundle.Citation, want)
	}
	items := collectionBundleAnnotationItems([]json.RawMessage{raw}, map[string][]json.RawMessage{
		"K1": {json.RawMessage(`{"key":"AN1","data":{"key":"AN1","itemType":"annotation","parentItem":"ATT1","annotationText":"x"}}`)},
	})
	if len(items) != 1 || strings.Join(items[0].Authors, ",") != "Author01,Author02,Author03" {
		t.Errorf("bundle annotation items = %+v, want the first three authors", items)
	}
}

// A note written with the old three-name list changes once, counts against
// --max-changes, and is stable afterwards.
func TestVaultSyncCompletesThreeAuthorNoteOnce(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	seed := func(n int) {
		db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer db.Close()
		if _, _, err := db.UpsertBatch("items", []json.RawMessage{noteAuthorsItem(t, n)}); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	vault := t.TempDir()
	path := filepath.Join(vault, "many2020.md")
	args := []string{"--vault", vault}
	apply := &rootFlags{asJSON: true, yes: true, maxChanges: 1}

	seed(3)
	runVaultSync(t, apply, args)
	old, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read note: %v", err)
	}
	seed(8)

	refused := newVaultSyncCmd(&rootFlags{asJSON: true, yes: true, maxChanges: 0})
	refused.SilenceErrors, refused.SilenceUsage = true, true
	refused.SetArgs(args)
	if err := refused.Execute(); err == nil {
		t.Fatal("sync with --max-changes 0 succeeded, want a refusal")
	}
	if got, _ := os.ReadFile(path); string(got) != string(old) {
		t.Fatalf("refused sync changed the note:\n%s", got)
	}

	if out := runVaultSync(t, apply, args); !strings.Contains(out, `"updated"`) {
		t.Fatalf("first sync did not update the note:\n%s", out)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read note: %v", err)
	}
	const third = "  - \"[[Author03]]\"\n"
	want := strings.Replace(string(old), third, third+`  - "[[Author04]]"
  - "[[Author05]]"
  - "[[Author06]]"
  - "[[Author07]]"
  - "[[Author08]]"
`, 1)
	if string(got) != want {
		t.Fatalf("note = \n%s\nwant\n%s", got, want)
	}
	if out := runVaultSync(t, &rootFlags{asJSON: true, yes: true, maxChanges: 0}, args); !strings.Contains(out, `"unchanged"`) {
		t.Fatalf("second sync was not a no-op:\n%s", out)
	}
}
