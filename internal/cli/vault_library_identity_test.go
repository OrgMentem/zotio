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

	"zotio/internal/client"
	"zotio/internal/store"
)

// These tests share one vault directory between the personal library
// (users/42) and group 77, which both hold item ABCD2345 with citekey
// smith2024. A note's identity is the pair (library, key): no command may
// rebind, rewrite, read, or resolve another library's note.

const (
	sharedKey     = "ABCD2345"
	sharedCitekey = "smith2024"
)

const (
	personalLibraryJSON = `{"type":"user","id":42}`
	groupLibraryJSON    = `{"type":"group","id":77}`
)

// vaultLibraryItem is a mirrored item row. lib is its "library" member as
// Zotero serves it, or "" for a row that names no library.
func vaultLibraryItem(lib, key, citekey, title, relations string) json.RawMessage {
	rel, library := "", ""
	if relations != "" {
		rel = `,"relations":` + relations
	}
	if lib != "" {
		library = `"library":` + lib + `,`
	}
	return json.RawMessage(fmt.Sprintf(`{"key":%q,"version":1,%s"data":{"key":%q,"itemType":"journalArticle","title":%q,"citationKey":%q%s}}`,
		key, library, key, title, citekey, rel))
}

// seedVaultLibraries isolates HOME, caches personal user ID userID (none when
// ""), and seeds the personal and group-77 mirrors. It leaves the personal
// library active.
func seedVaultLibraries(t *testing.T, userID string, personal, group []json.RawMessage) {
	t.Helper()
	saved := activeGroupIDLocked()
	t.Cleanup(func() { setActiveGroupID(saved) })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", "")
	t.Setenv("ZOTERO_USER_ID", "")
	cfg := filepath.Join(t.TempDir(), "config.toml")
	if userID != "" {
		writeFile(t, cfg, "user_id = \""+userID+"\"\n")
	}
	t.Setenv("ZOTERO_CONFIG", cfg)
	for _, lib := range []struct {
		group string
		items []json.RawMessage
	}{{"77", group}, {"", personal}} {
		setActiveGroupID(lib.group)
		db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		if _, _, err := db.UpsertBatch("items", lib.items); err != nil {
			t.Fatalf("seed: %v", err)
		}
		_ = db.Close()
	}
}

func seedSharedVaultLibraries(t *testing.T) {
	t.Helper()
	seedVaultLibraries(t, "42",
		[]json.RawMessage{vaultLibraryItem(personalLibraryJSON, sharedKey, sharedCitekey, "Personal title", "")},
		[]json.RawMessage{vaultLibraryItem(groupLibraryJSON, sharedKey, sharedCitekey, "Group title", "")})
}

type vaultSyncJSON struct {
	Counts  map[string]int    `json:"counts"`
	Results []vaultSyncResult `json:"results"`
}

func syncVaultAs(t *testing.T, group, vault string) (vaultSyncJSON, error) {
	t.Helper()
	setActiveGroupID(group)
	defer setActiveGroupID("")
	out, err := vltRun(t, newVaultSyncCmd, rootFlags{asJSON: true, yes: true, maxChanges: -1, allowDestructive: true, group: group}, "--vault", vault)
	var report vaultSyncJSON
	if jerr := json.Unmarshal([]byte(out), &report); jerr != nil {
		t.Fatalf("decode sync report %q: %v (run err %v)", out, jerr, err)
	}
	return report, err
}

func setVaultNotesRegion(t *testing.T, path, text string) {
	t.Helper()
	s := readNote(t, path)
	bi, ei := strings.Index(s, vaultNotesBegin), strings.Index(s, vaultNotesEnd)
	if bi < 0 || ei < bi {
		t.Fatalf("note %s has no notes region:\n%s", path, s)
	}
	writeFile(t, path, s[:bi+len(vaultNotesBegin)]+"\n"+text+"\n"+s[ei:])
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

// Sync of each library touches only its own note: the group sync used to find
// the personal note by item key alone and overwrite its library and managed
// content while keeping the personal user's notes.
func TestVaultSharedVaultSyncKeepsEachLibrarysNote(t *testing.T) {
	seedSharedVaultLibraries(t)
	vault := t.TempDir()
	personalPath := filepath.Join(vault, sharedCitekey+".md")
	groupPath := filepath.Join(vault, sharedCitekey+"--"+sharedKey+".md")

	if _, err := syncVaultAs(t, "", vault); err != nil {
		t.Fatalf("personal sync: %v", err)
	}
	setVaultNotesRegion(t, personalPath, "personal thoughts")
	personal := mustReadFile(t, personalPath)

	report, err := syncVaultAs(t, "77", vault)
	if err != nil {
		t.Fatalf("group sync: %v", err)
	}
	if len(report.Results) != 1 || report.Results[0].File != filepath.Base(groupPath) || report.Results[0].Status != "created" {
		t.Fatalf("group sync results = %+v, want a new %s", report.Results, filepath.Base(groupPath))
	}
	vltAssertUnchanged(t, personalPath, personal)
	group := readNote(t, groupPath)
	for _, want := range []string{"zotero_library: groups/77", "Group title"} {
		if !strings.Contains(group, want) {
			t.Fatalf("group note missing %q:\n%s", want, group)
		}
	}
	setVaultNotesRegion(t, groupPath, "group thoughts")
	groupBytes := mustReadFile(t, groupPath)

	// Re-syncs in either order find their own note and change nothing.
	for _, lib := range []string{"", "77"} {
		report, err := syncVaultAs(t, lib, vault)
		if err != nil {
			t.Fatalf("re-sync %q: %v", lib, err)
		}
		if report.Counts["unchanged"] != 1 || len(report.Results) != 1 {
			t.Fatalf("re-sync %q = %+v, want its one note unchanged", lib, report)
		}
	}
	vltAssertUnchanged(t, personalPath, personal)
	vltAssertUnchanged(t, groupPath, groupBytes)
	if s := string(personal); !strings.Contains(s, "zotero_library: users/42") || !strings.Contains(s, "Personal title") {
		t.Fatalf("personal note lost its identity:\n%s", s)
	}
}

// A note written before zotero_library existed still names its library in the
// zotero://select link, and a note that names none is adopted only when the
// vault holds no other library's notes.
func TestVaultSyncLegacyNoteOwnership(t *testing.T) {
	legacyLinked := "---\nzotero_key: " + sharedKey + "\nzotero: \"zotero://select/library/items/" + sharedKey + "\"\n---\n\n## Notes\n" +
		vaultNotesBegin + "\nlegacy thoughts\n" + vaultNotesEnd + "\n"
	legacyBare := "---\nzotero_key: " + sharedKey + "\n---\n\n## Notes\n" + vaultNotesBegin + "\nlegacy thoughts\n" + vaultNotesEnd + "\n"

	t.Run("personal link keeps working for the personal library", func(t *testing.T) {
		seedSharedVaultLibraries(t)
		vault := t.TempDir()
		path := filepath.Join(vault, "legacy.md")
		writeFile(t, path, legacyLinked)
		report, err := syncVaultAs(t, "", vault)
		if err != nil || len(report.Results) != 1 || report.Results[0].File != "legacy.md" || report.Results[0].Status != "updated" {
			t.Fatalf("personal sync = %+v (err %v), want legacy.md updated in place", report, err)
		}
		s := readNote(t, path)
		if region, _ := extractNotesRegion(s); region != "legacy thoughts" || !strings.Contains(s, "zotero_library: users/42") {
			t.Fatalf("legacy note not bound in place:\n%s", s)
		}
	})

	t.Run("personal link is never claimed by the group", func(t *testing.T) {
		seedSharedVaultLibraries(t)
		vault := t.TempDir()
		path := filepath.Join(vault, "legacy.md")
		writeFile(t, path, legacyLinked)
		report, err := syncVaultAs(t, "77", vault)
		if err != nil || len(report.Results) != 1 || report.Results[0].File != sharedCitekey+".md" || report.Results[0].Status != "created" {
			t.Fatalf("group sync = %+v (err %v), want its own new note", report, err)
		}
		vltAssertUnchanged(t, path, []byte(legacyLinked))
	})

	t.Run("unscoped note in a single-library vault is adopted", func(t *testing.T) {
		seedSharedVaultLibraries(t)
		vault := t.TempDir()
		path := filepath.Join(vault, "legacy.md")
		writeFile(t, path, legacyBare)
		report, err := syncVaultAs(t, "77", vault)
		if err != nil || len(report.Results) != 1 || report.Results[0].File != "legacy.md" || report.Results[0].Status != "updated" {
			t.Fatalf("group sync = %+v (err %v), want legacy.md adopted", report, err)
		}
		if !strings.Contains(report.Results[0].Note, "bound to groups/77") {
			t.Fatalf("adoption not reported: %+v", report.Results[0])
		}
		s := readNote(t, path)
		if region, _ := extractNotesRegion(s); region != "legacy thoughts" || !strings.Contains(s, "zotero_library: groups/77") {
			t.Fatalf("legacy note not adopted in place:\n%s", s)
		}
	})

	t.Run("unscoped note in a shared vault is reported, not rebound", func(t *testing.T) {
		seedSharedVaultLibraries(t)
		vault := t.TempDir()
		path := filepath.Join(vault, "legacy.md")
		writeFile(t, path, legacyBare)
		writeFile(t, filepath.Join(vault, "other-personal.md"), "---\nzotero_key: QRST2345\nzotero_library: users/42\n---\n")
		writeFile(t, filepath.Join(vault, "other-group.md"), "---\nzotero_key: QRST2345\nzotero_library: groups/77\n---\n")
		for _, lib := range []string{"", "77"} {
			report, err := syncVaultAs(t, lib, vault)
			if err == nil {
				t.Fatalf("sync %q succeeded with an unbindable note: %+v", lib, report)
			}
			if len(report.Results) != 1 || report.Results[0].Status != "skipped" || report.Results[0].File != "legacy.md" ||
				!strings.Contains(report.Results[0].Note, "zotero_library") {
				t.Fatalf("sync %q results = %+v, want the item skipped with a binding hint", lib, report.Results)
			}
			vltAssertUnchanged(t, path, []byte(legacyBare))
			if entries, _ := os.ReadDir(vault); len(entries) != 3 {
				t.Fatalf("sync %q wrote a second note beside the unscoped one: %v", lib, entries)
			}
		}
	})
}

// Another library can hold the same citekey and key, so the "<citekey>--<KEY>"
// fallback name can be taken too; neither foreign note is reused.
func TestVaultResolveNoteFilenameSkipsEveryForeignNote(t *testing.T) {
	vault := t.TempDir()
	writeFile(t, filepath.Join(vault, "smith2024.md"), "---\nzotero_key: "+sharedKey+"\nzotero_library: groups/77\n---\n")
	writeFile(t, filepath.Join(vault, "smith2024--"+sharedKey+".md"), "---\nzotero_key: "+sharedKey+"\nzotero_library: groups/88\n---\n")
	idx, err := scanVaultIndex(vault, "users/42")
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	fn, why := resolveNoteFilename(vaultMeta{Key: sharedKey, CiteKey: sharedCitekey, Library: "users/42"}, vault, idx, map[string]bool{})
	if want := "smith2024--" + sharedKey + "-2.md"; fn != want || why != "" {
		t.Fatalf("resolveNoteFilename = (%q, %q), want (%q, \"\")", fn, why, want)
	}
}

// Audit judges only the active library's notes: a personal note is neither an
// orphan of the group nor matched against a same-key group row.
func TestVaultAuditFiltersNotesOfOtherLibraries(t *testing.T) {
	seedSharedVaultLibraries(t)
	vault := t.TempDir()
	region := "\n## Notes\n" + vaultNotesBegin + "\nx\n" + vaultNotesEnd + "\n"
	writeFile(t, filepath.Join(vault, "a-personal-only.md"), "---\nzotero_key: PQRS2345\nzotero_library: users/42\n---\n"+region)
	writeFile(t, filepath.Join(vault, "b-personal.md"), "---\nzotero_key: "+sharedKey+"\nzotero: \"zotero://select/library/items/"+sharedKey+"\"\n---\n"+region)
	writeFile(t, filepath.Join(vault, "c-group.md"), "---\nzotero_key: "+sharedKey+"\nzotero_library: groups/77\n---\n"+region)
	writeFile(t, filepath.Join(vault, "d-legacy.md"), "---\nzotero_key: LMNP2345\n---\n"+region)

	setActiveGroupID("77") // as the root command does for --group
	out, err := vltRun(t, newVaultCmd, rootFlags{asJSON: true, maxChanges: -1, group: "77"}, "audit", "--vault", vault)
	setActiveGroupID("")
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	var report vaultAuditReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode audit %q: %v", out, err)
	}
	// managed keeps its meaning (every managed note); foreign is the part of
	// it that belongs to another library.
	if report.Foreign != 2 || report.Managed != 4 || report.Counts[vaultAuditIssueOrphaned] != 0 || report.Counts[vaultAuditIssueUnscoped] != 1 {
		t.Fatalf("audit = %+v, want 4 managed of which 2 foreign, no orphan, 1 unscoped", report)
	}
	for _, f := range report.Findings {
		if f.ItemKey != "LMNP2345" {
			t.Fatalf("finding for a note outside the group: %+v", f)
		}
	}
}

// Resolve picks the active library's note even when another library's note
// with the same citekey sorts first.
func TestVaultResolvePicksOnlyTheActiveLibrarysNote(t *testing.T) {
	z := &vltZotero{version: 6, html: markdownToNoteHTML(vltCitekey, "remote edit"), parent: vltItemKey, library: map[string]any{"type": "user", "id": 42}}
	vltServe(t, z, "42")
	outDir := t.TempDir()
	foreign := filepath.Join(outDir, "a-group.md")
	st := pushState{Schema: noteStateSchema, NoteKey: "GRPN2345", NoteVersion: 3, Renderer: vaultRenderer}
	writeFile(t, foreign, "---\nzotero_key: "+vltItemKey+"\ncitekey: "+vltCitekey+"\nzotero_library: groups/77\n---\n\n## Notes\n"+
		vaultNotesBegin+"\ngroup notes\n"+vaultNotesEnd+"\n"+stateComment(st)+"\n")
	foreignBefore := mustReadFile(t, foreign)
	vltWriteNote(t, outDir, "users/42", "edited notes")

	out, err := vltRun(t, newVaultResolveCmd, rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}, vltCitekey, "--keep-vault", "--vault", outDir)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	var report vaultWriteReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if len(report.Results) != 1 || report.Results[0].File != vltCitekey+".md" || report.Results[0].Status != "would_resolve" {
		t.Fatalf("resolve = %+v, want the personal note", report.Results)
	}
	vltAssertUnchanged(t, foreign, foreignBefore)
}

// Push and pull skip a note whose select link names another library, even
// without zotero_library, and a note naming no library in a shared vault. The
// same bare note proceeds when it is the only library in the vault.
func TestVaultPushPullSkipNotesOfOtherLibraries(t *testing.T) {
	groupLinked := func(st string) string {
		return "---\nzotero_key: " + vltItemKey + "\ncitekey: " + vltCitekey + "\nzotero: \"zotero://select/groups/77/items/" + vltItemKey + "\"\n---\n\n## Notes\n" +
			vaultNotesBegin + "\ngroup thoughts\n" + vaultNotesEnd + "\n" + st
	}
	bare := "---\nzotero_key: " + vltItemKey + "\ncitekey: " + vltCitekey + "\n---\n\n## Notes\n" + vaultNotesBegin + "\nbare thoughts\n" + vaultNotesEnd + "\n"
	preview := rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}
	decode := func(t *testing.T, out string) vaultWriteReport {
		t.Helper()
		var report vaultWriteReport
		if err := json.Unmarshal([]byte(out), &report); err != nil {
			t.Fatalf("decode %q: %v", out, err)
		}
		return report
	}

	t.Run("push", func(t *testing.T) {
		z := &vltZotero{version: 5, html: markdownToNoteHTML(vltCitekey, "local notes"), parent: vltItemKey, library: map[string]any{"type": "user", "id": 42}}
		vltServe(t, z, "42")
		outDir := t.TempDir()
		vltWriteNote(t, outDir, "users/42", "local notes")
		writeFile(t, filepath.Join(outDir, "group.md"), groupLinked(""))
		writeFile(t, filepath.Join(outDir, "legacy.md"), bare)
		out, err := vltRun(t, newVaultPushCmd, preview, "--vault", outDir)
		if err != nil {
			t.Fatalf("push: %v", err)
		}
		report := decode(t, out)
		if report.Counts["skipped"] != 2 || report.Counts["unchanged"] != 1 || report.Counts["would_create"] != 0 {
			t.Fatalf("push = %+v, want group.md and legacy.md skipped", report)
		}
		if _, _, _, writes, _ := z.snapshot(); writes != 0 {
			t.Fatalf("push wrote %d times", writes)
		}
	})

	t.Run("push single-library bare note proceeds", func(t *testing.T) {
		vltServe(t, &vltZotero{version: 5, parent: vltItemKey}, "42")
		outDir := t.TempDir()
		writeFile(t, filepath.Join(outDir, "legacy.md"), bare)
		out, err := vltRun(t, newVaultPushCmd, preview, "--vault", outDir)
		if err != nil {
			t.Fatalf("push: %v", err)
		}
		if report := decode(t, out); report.Counts["would_create"] != 1 {
			t.Fatalf("push = %+v, want the adopted note planned", report)
		}
	})

	t.Run("pull", func(t *testing.T) {
		z := &vltZotero{version: 5, html: markdownToNoteHTML(vltCitekey, "local notes"), parent: vltItemKey, library: map[string]any{"type": "user", "id": 42}}
		vltServe(t, z, "42")
		outDir := t.TempDir()
		vltWriteNote(t, outDir, "users/42", "local notes")
		st := pushState{Schema: noteStateSchema, NoteKey: "GRPN2345", NoteVersion: 3, Renderer: vaultRenderer}
		group := filepath.Join(outDir, "group.md")
		writeFile(t, group, groupLinked(stateComment(st)+"\n"))
		before := mustReadFile(t, group)
		out, err := vltRun(t, newVaultPullCmd, preview, "--vault", outDir)
		if err != nil {
			t.Fatalf("pull: %v", err)
		}
		report := decode(t, out)
		if report.Counts["skipped"] != 1 || report.Counts["unchanged"] != 1 {
			t.Fatalf("pull = %+v, want group.md skipped", report)
		}
		vltAssertUnchanged(t, group, before)
	})
}

// A relation to an item of another library is never read as a local key, even
// when this library has an item with the same key: the note links the
// verbatim URI, and the same-key local item gets no back-link.
func TestVaultSyncKeepsForeignRelationTargets(t *testing.T) {
	foreignURI := "http://zotero.org/users/7/items/EFGH2345"
	seedVaultLibraries(t, "42", nil, []json.RawMessage{
		vaultLibraryItem(groupLibraryJSON, "ABCD2345", "alpha", "Alpha", `{"dc:relation":"`+foreignURI+`"}`),
		vaultLibraryItem(groupLibraryJSON, "EFGH2345", "beta", "Beta", ""),
	})
	vault := t.TempDir()
	if _, err := syncVaultAs(t, "77", vault); err != nil {
		t.Fatalf("group sync: %v", err)
	}
	alpha := readNote(t, filepath.Join(vault, "alpha.md"))
	if !strings.Contains(alpha, "related:\n  - \""+foreignURI+"\"\n") {
		t.Fatalf("alpha note does not link the foreign URI verbatim:\n%s", alpha)
	}
	if strings.Contains(alpha, "[[beta]]") || strings.Contains(alpha, "zotero://select/groups/77/items/EFGH2345") {
		t.Fatalf("foreign relation was rebound to the local same-key item:\n%s", alpha)
	}
	if beta := readNote(t, filepath.Join(vault, "beta.md")); !strings.Contains(beta, "related: []\n") {
		t.Fatalf("beta note got a back-link from a foreign relation:\n%s", beta)
	}
}

// The library is the one whose data the mirror holds, never the API key's
// owner: desktop signed in to users/9 while the key belongs to users/42. The
// users/42 note is not this library's and is not rewritten.
func TestVaultSyncBindsNotesToTheMirrorsLibrary(t *testing.T) {
	seedVaultLibraries(t, "42",
		[]json.RawMessage{vaultLibraryItem(`{"type":"user","id":9}`, sharedKey, sharedCitekey, "Desktop title", "")}, nil)
	vault := t.TempDir()
	keyOwnerNote := filepath.Join(vault, sharedCitekey+".md")
	body := "---\nzotero_key: " + sharedKey + "\nzotero_library: users/42\n---\n\n## Notes\n" + vaultNotesBegin + "\nkey owner's notes\n" + vaultNotesEnd + "\n"
	writeFile(t, keyOwnerNote, body)
	report, err := syncVaultAs(t, "", vault)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if len(report.Results) != 1 || report.Results[0].File != sharedCitekey+"--"+sharedKey+".md" || report.Results[0].Status != "created" {
		t.Fatalf("sync = %+v, want a new note for users/9", report.Results)
	}
	vltAssertUnchanged(t, keyOwnerNote, []byte(body))
	if s := readNote(t, filepath.Join(vault, report.Results[0].File)); !strings.Contains(s, "zotero_library: users/9") {
		t.Fatalf("note not bound to the mirror's library:\n%s", s)
	}
}

// With the mirror's library unknown, every personal URI matches the wildcard;
// a cached key-owner ID can only rule a users/<id> target out, never in, and
// never against a known library.
func TestVaultRelationLocalKeyOwnerOnlyExcludes(t *testing.T) {
	ref := func(lib string) zoteroItemRef { return zoteroItemRef{Library: lib, Key: "EFGH2345"} }
	for _, tc := range []struct {
		target, library, keyOwner string
		want                      bool
	}{
		{"users/7", "users/0", "", true},
		{"users/7", "users/0", "users/42", false},
		{"users/42", "users/0", "users/42", true},
		{"users/0", "users/0", "users/42", true},
		{"users/42", "groups/77", "users/42", false},
		{"users/42", "users/9", "users/42", false},
		{"groups/77", "groups/77", "users/42", true},
	} {
		if got := vaultRelationLocal(ref(tc.target), tc.library, tc.keyOwner); got != tc.want {
			t.Errorf("vaultRelationLocal(%s in %s, key owner %q) = %v, want %v", tc.target, tc.library, tc.keyOwner, got, tc.want)
		}
	}
}

// End to end: an unknown-library mirror relates alpha to users/7's EFGH2345,
// and the key belongs to users/42, so the same-key local item is not linked.
func TestVaultSyncUnknownLibraryKeepsOtherPersonalTargetsForeign(t *testing.T) {
	foreignURI := "http://zotero.org/users/7/items/EFGH2345"
	seedVaultLibraries(t, "42", []json.RawMessage{
		vaultLibraryItem("", "ABCD2345", "alpha", "Alpha", `{"dc:relation":"`+foreignURI+`"}`),
		vaultLibraryItem("", "EFGH2345", "beta", "Beta", ""),
	}, nil)
	vault := t.TempDir()
	if _, err := syncVaultAs(t, "", vault); err != nil {
		t.Fatalf("sync: %v", err)
	}
	alpha := readNote(t, filepath.Join(vault, "alpha.md"))
	if !strings.Contains(alpha, "related:\n  - \""+foreignURI+"\"\n") || strings.Contains(alpha, "[[beta]]") {
		t.Fatalf("alpha note rebound a users/7 target:\n%s", alpha)
	}
	if strings.Contains(alpha, "zotero_library:") {
		t.Fatalf("the key owner bound a note of an unknown library:\n%s", alpha)
	}
}

// A Web base naming group 77, without --group, owns that group's legacy notes
// in pull and resolve, as it does in push.
func TestVaultPullResolveUseTheClientsLibrary(t *testing.T) {
	legacyGroupNote := func(t *testing.T, outDir string) string {
		t.Helper()
		path, _ := vltWriteNote(t, outDir, "", "edited notes")
		writeFile(t, path, strings.Replace(readNote(t, path), "---\n", "---\nzotero: \"zotero://select/groups/77/items/"+vltItemKey+"\"\n", 1))
		return path
	}
	preview := rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}
	t.Run("pull", func(t *testing.T) {
		z := &vltZotero{version: 6, html: markdownToNoteHTML(vltCitekey, "remote edit"), parent: vltItemKey, library: map[string]any{"type": "group", "id": 77}}
		vltServeAt(t, z, "/groups/77", "42")
		outDir := t.TempDir()
		legacyGroupNote(t, outDir)
		out, err := vltRun(t, newVaultPullCmd, preview, "--vault", outDir)
		var report vaultWriteReport
		if jerr := json.Unmarshal([]byte(out), &report); jerr != nil {
			t.Fatalf("decode %q: %v (err %v)", out, jerr, err)
		}
		if report.Counts["skipped"] != 0 || len(report.Results) != 1 {
			t.Fatalf("pull = %+v (err %v), want the group note pulled", report, err)
		}
		if _, _, _, _, reads := z.snapshot(); reads != 1 {
			t.Fatalf("pull read the group note %d times, want 1", reads)
		}
	})
	t.Run("resolve", func(t *testing.T) {
		z := &vltZotero{version: 6, html: markdownToNoteHTML(vltCitekey, "remote edit"), parent: vltItemKey, library: map[string]any{"type": "group", "id": 77}}
		vltServeAt(t, z, "/groups/77", "42")
		outDir := t.TempDir()
		legacyGroupNote(t, outDir)
		out, err := vltRun(t, newVaultResolveCmd, preview, vltCitekey, "--keep-vault", "--vault", outDir)
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if !strings.Contains(out, `"would_resolve"`) {
			t.Fatalf("resolve = %s, want the group note resolved", out)
		}
	})
}

// Conflict records are named for their library; cleanup removes only the
// run's library's records.
func TestVaultConflictRecordsAreScopedToTheirLibrary(t *testing.T) {
	outDir := t.TempDir()
	n := &pushNote{path: filepath.Join(outDir, "cite1.md"), citekey: "cite1", region: "mine", state: pushState{NoteKey: "NTKEYAB2", NoteVersion: 3}}
	n.runLibrary = "groups/77"
	groupRecord, err := writeConflictArtifact(outDir, n, 5, "<p>remote</p>")
	if err != nil {
		t.Fatalf("write group record: %v", err)
	}
	n.runLibrary = "users/42"
	personalRecord, err := writeConflictArtifact(outDir, n, 5, "<p>remote</p>")
	if err != nil {
		t.Fatalf("write personal record: %v", err)
	}
	if groupRecord == personalRecord || !strings.Contains(filepath.Base(groupRecord), "groups-77") {
		t.Fatalf("records not named for their library: %s, %s", groupRecord, personalRecord)
	}
	exists := func(path string) bool { _, err := os.Stat(path); return err == nil }

	n.runLibrary = "groups/77"
	removeConflictArtifacts(outDir, n)
	if exists(groupRecord) || !exists(personalRecord) {
		t.Fatalf("group cleanup: group=%v personal=%v, want only the group record gone", exists(groupRecord), exists(personalRecord))
	}
	n.runLibrary = "users/42"
	removeConflictArtifacts(outDir, n)
	if exists(personalRecord) {
		t.Fatal("personal cleanup kept the personal record")
	}
}

// A conflict record for a group carries that group in the resolve commands it
// shows, so running them reaches the group, not the personal library.
func TestVaultConflictRecordResolveCommandsCarryTheGroup(t *testing.T) {
	outDir := t.TempDir()
	n := &pushNote{path: filepath.Join(outDir, "cite1.md"), citekey: "cite1", itemKey: "ITEMKEY1", region: "mine", state: pushState{NoteKey: "NTKEYAB2"}, runLibrary: "groups/77"}
	path, err := writeConflictArtifact(outDir, n, 5, "<p>remote</p>")
	if err != nil {
		t.Fatalf("write record: %v", err)
	}
	body := readNote(t, path)
	for _, want := range []string{
		"zotio vault resolve 'ITEMKEY1' --keep-vault --allow-destructive --group 77\n",
		"zotio vault resolve 'ITEMKEY1' --keep-remote --allow-destructive --group 77\n",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("record lacks %q:\n%s", want, body)
		}
	}
	n.runLibrary = "users/42"
	if cmd := vaultResolveCommand(n, "--recreate"); cmd != "zotio vault resolve 'ITEMKEY1' --recreate" {
		t.Fatalf("personal resolve command = %q", cmd)
	}
}

// Shortening a long citekey never cuts the note key or library from a record
// name, so cleanup still finds the record.
func TestVaultConflictRecordNameKeepsItsLibrary(t *testing.T) {
	outDir := t.TempDir()
	n := &pushNote{path: filepath.Join(outDir, "long.md"), citekey: strings.Repeat("citekey", 40), region: "mine", state: pushState{NoteKey: "NTKEYAB2"}, runLibrary: "groups/77"}
	path, err := writeConflictArtifact(outDir, n, 1234567, "<p>remote</p>")
	if err != nil {
		t.Fatalf("write record: %v", err)
	}
	name := filepath.Base(path)
	if !strings.HasSuffix(name, "--NTKEYAB2--groups-77--remote-v1234567.md") || len(name) > vaultConflictNameMax+len(".md") {
		t.Fatalf("record name %q (%d bytes) lost its library or overran the limit", name, len(name))
	}
	removeConflictArtifacts(outDir, n)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("cleanup did not find the long record (err %v)", err)
	}
}

// A record written before records were named for a library is judged by its
// own content: its Zotero link, its vault note, and whether a note the run does
// not own binds the same child note key. An unclear one is kept and the
// cleanup says how to remove it.
func TestVaultLegacyConflictRecordOwnership(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		runLibrary string
		others     []string // libraries of other vault notes binding NTKEYAB2
		wantGone   bool
		wantNotice bool
	}{
		{name: "personal link, group run", body: "- Zotero note: zotero://select/library/items/NTKEYAB2\n", runLibrary: "groups/77"},
		{name: "personal link, personal run", body: "- Zotero note: zotero://select/library/items/NTKEYAB2\n", runLibrary: "users/42", wantGone: true},
		{name: "personal link, group binds same key", body: "- Zotero note: zotero://select/library/items/NTKEYAB2\n", runLibrary: "users/42", others: []string{"groups/77"}, wantGone: true},
		{name: "personal link, other account binds same key", body: "- Zotero note: zotero://select/library/items/NTKEYAB2\n", runLibrary: "users/42", others: []string{"users/9"}, wantNotice: true},
		{name: "no link, only this note binds the key", body: "- Vault note: [[cite1]]\n", runLibrary: "groups/77", wantGone: true},
		{name: "no link, another library binds the key", body: "- Vault note: [[cite1]]\n", runLibrary: "users/42", others: []string{"groups/77"}, wantNotice: true},
		{name: "another vault note", body: "- Vault note: [[cite1--ABCD2345]]\n", runLibrary: "users/42"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outDir := t.TempDir()
			dir := filepath.Join(outDir, vaultConflictsDir)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			record := filepath.Join(dir, "cite1--NTKEYAB2--remote-v4.md")
			writeFile(t, record, "# Conflict: cite1\n\n"+tc.body)
			n := &pushNote{path: filepath.Join(outDir, "cite1.md"), citekey: "cite1", state: pushState{NoteKey: "NTKEYAB2"}, runLibrary: tc.runLibrary}
			if tc.others != nil {
				n.otherNoteKeys = map[string][]string{"NTKEYAB2": tc.others}
			}
			kept := removeConflictArtifacts(outDir, n)
			_, statErr := os.Stat(record)
			if gone := os.IsNotExist(statErr); gone != tc.wantGone {
				t.Fatalf("record gone = %v, want %v", gone, tc.wantGone)
			}
			if notice := len(kept) == 1 && strings.Contains(kept[0], "rm '"+record+"'"); notice != tc.wantNotice {
				t.Fatalf("notice = %q, want one naming the rm command: %v", kept, tc.wantNotice)
			}
		})
	}
}

// Group IDs compare without leading zeros on both sides: notes, the scope's
// library, and the client's base path.
func TestVaultLibrariesCompareCanonicalGroupIDs(t *testing.T) {
	id := parseVaultNoteIdentity("---\nzotero_key: ABCD2345\nzotero_library: groups/077\n---\n")
	if id.library != "groups/77" {
		t.Fatalf("parsed library = %q, want groups/77", id.library)
	}
	linked := parseVaultNoteIdentity("---\nzotero_key: ABCD2345\nzotero: \"zotero://select/groups/0077/items/ABCD2345\"\n---\n")
	for _, active := range []string{"groups/77", "groups/077"} {
		scope := newVaultNoteScope(active, []vaultNoteIdentity{id, linked}, false)
		if scope.owner(id) != vaultNoteOwn || scope.owner(linked) != vaultNoteOwn || scope.shared {
			t.Fatalf("active %s: owners %v %v shared %v, want both own", active, scope.owner(id), scope.owner(linked), scope.shared)
		}
	}
	if got := vaultPushTargetLibrary(&client.Client{BaseURL: "https://api.zotero.org/groups/077"}); got != "groups/77" {
		t.Fatalf("client library = %q, want groups/77", got)
	}
	if why := vaultLibraryMismatch(&pushNote{library: "groups/077"}, "groups/77"); why != "" {
		t.Fatalf("mismatch = %q, want none", why)
	}
}

// Whether the vault holds one library is decided over the whole vault, nested
// folders included, as audit reads it: a note in a subfolder that names
// another library makes a bare root note unprovable for sync and push.
func TestVaultNestedNotesProveASharedVault(t *testing.T) {
	bare := "---\nzotero_key: " + vltItemKey + "\ncitekey: " + vltCitekey + "\n---\n\n## Notes\n" + vaultNotesBegin + "\nbare thoughts\n" + vaultNotesEnd + "\n"
	nested := "---\nzotero_key: QRST2345\nzotero_library: users/42\n---\n"

	t.Run("sync", func(t *testing.T) {
		seedVaultLibraries(t, "42", nil, []json.RawMessage{vaultLibraryItem(groupLibraryJSON, vltItemKey, vltCitekey, "Group title", "")})
		vault := t.TempDir()
		path := filepath.Join(vault, "legacy.md")
		writeFile(t, path, bare)
		writeNestedVaultNote(t, filepath.Join(vault, "archive", "other.md"), nested)
		report, err := syncVaultAs(t, "77", vault)
		if err == nil || len(report.Results) != 1 || report.Results[0].Status != "skipped" {
			t.Fatalf("sync = %+v (err %v), want the bare note reported", report, err)
		}
		vltAssertUnchanged(t, path, []byte(bare))
	})
	t.Run("push", func(t *testing.T) {
		z := &vltZotero{version: 5, parent: vltItemKey}
		vltServeAt(t, z, "/groups/77", "42")
		outDir := t.TempDir()
		writeFile(t, filepath.Join(outDir, "legacy.md"), bare)
		writeNestedVaultNote(t, filepath.Join(outDir, "archive", "other.md"), nested)
		out, err := vltRun(t, newVaultPushCmd, rootFlags{asJSON: true, maxChanges: -1}, "--vault", outDir)
		if err != nil {
			t.Fatalf("push: %v", err)
		}
		var report vaultWriteReport
		if err := json.Unmarshal([]byte(out), &report); err != nil {
			t.Fatalf("decode %q: %v", out, err)
		}
		if report.Counts["skipped"] != 1 || report.Counts["would_create"] != 0 {
			t.Fatalf("push = %+v, want the bare note skipped", report)
		}
	})
}

// Two known personal IDs prove a shared vault even when the active personal
// ID is unknown: neither account's note, nor a bare note, is claimed.
func TestVaultTwoPersonalIDsProveASharedVault(t *testing.T) {
	seedVaultLibraries(t, "", []json.RawMessage{vaultLibraryItem("", sharedKey, sharedCitekey, "Title", "")}, nil)
	vault := t.TempDir()
	first := "---\nzotero_key: " + sharedKey + "\nzotero_library: users/1\n---\n\n## Notes\n" + vaultNotesBegin + "\none\n" + vaultNotesEnd + "\n"
	writeFile(t, filepath.Join(vault, "a.md"), first)
	writeFile(t, filepath.Join(vault, "b.md"), "---\nzotero_key: QRST2345\nzotero_library: users/2\n---\n")
	report, err := syncVaultAs(t, "", vault)
	if err == nil || len(report.Results) != 1 || report.Results[0].Status != "skipped" || report.Results[0].File != "a.md" {
		t.Fatalf("sync = %+v (err %v), want a.md reported, not rewritten", report, err)
	}
	vltAssertUnchanged(t, filepath.Join(vault, "a.md"), []byte(first))

	scope := newVaultNoteScope("", []vaultNoteIdentity{{key: "A", library: "users/1"}, {key: "B", library: "users/2"}}, false)
	if !scope.shared || scope.owner(vaultNoteIdentity{key: "C"}) != vaultNoteUnscoped {
		t.Fatalf("scope = %+v, want shared with a bare note unscoped", scope)
	}
}

func writeNestedVaultNote(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeFile(t, path, content)
}
