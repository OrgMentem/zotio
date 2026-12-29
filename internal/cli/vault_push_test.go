// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/config"

	"github.com/spf13/cobra"
)

func TestMarkdownToNoteHTMLVerbatim(t *testing.T) {
	md := "First para line1\nline2\n\n**bold** [[wiki]] <x> & y"
	got := markdownToNoteHTML("smith2024", md)

	for _, want := range []string{
		"<h1>Obsidian notes — smith2024</h1>",
		"Managed from the vault",
		"First para line1<br>line2",
		"**bold** [[wiki]] &lt;x&gt; &amp; y", // escaped, not interpreted
	} {
		if !strings.Contains(got, want) {
			t.Errorf("rendered HTML missing %q\n%s", want, got)
		}
	}
	if strings.Contains(got, "<strong>") || strings.Contains(got, "<script>") {
		t.Errorf("renderer interpreted Markdown/HTML (should be verbatim):\n%s", got)
	}
	// Two prose paragraphs -> two <p> blocks after the managed prefix paragraph.
	if n := strings.Count(got, "<p>"); n != 3 {
		t.Errorf("expected 3 <p> (1 managed + 2 prose), got %d:\n%s", n, got)
	}
}

func TestSplitParagraphs(t *testing.T) {
	got := splitParagraphs("a\nb\n\n\nc\n\n   \n d ")
	want := []string{"a\nb", "c", " d "}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("splitParagraphs = %q, want %q", got, want)
	}
	if splitParagraphs("   \n\n  ") != nil {
		t.Errorf("all-blank input should yield nil")
	}
}

func TestStateCommentRoundTrip(t *testing.T) {
	st := pushState{Schema: 1, NoteKey: "N8K2QX7M", NoteVersion: 481, SourceHash: "aaa", RemoteHash: "bbb", Renderer: vaultRenderer}
	body := "intro\n" + stateComment(st) + "\ntail"
	got, err := parseStateComment(body)
	if err != nil {
		t.Fatalf("round-trip parse error: %v", err)
	}
	if got != st {
		t.Errorf("round-trip mismatch:\n got %+v\nwant %+v", got, st)
	}
	if absent, err := parseStateComment("no state here"); err != nil || absent != (pushState{}) {
		t.Errorf("absent state should be the zero value with no error, got %+v err=%v", absent, err)
	}
}

func TestStateCommentMalformedSurfacesError(t *testing.T) {
	body := "intro\n" + vaultStatePrefix + "{not valid json" + " -->" + "\ntail"
	got, err := parseStateComment(body)
	if err == nil {
		t.Fatalf("malformed state comment should surface a parse error, got silent %+v", got)
	}
	if got != (pushState{}) {
		t.Errorf("malformed state should yield zero value alongside error, got %+v", got)
	}
}

func TestExtractNotesRegion(t *testing.T) {
	body := "## Notes\n" + vaultNotesBegin + "\nhello\nworld\n" + vaultNotesEnd + "\n"
	region, ok := extractNotesRegion(body)
	if !ok || region != "hello\nworld" {
		t.Errorf("extractNotesRegion = (%q,%v)", region, ok)
	}
	if _, ok := extractNotesRegion("no markers"); ok {
		t.Errorf("missing markers should report not-found")
	}
}

func TestWriteToken(t *testing.T) {
	a := writeToken("P", "html")
	if len(a) != 32 {
		t.Errorf("write token len = %d, want 32", len(a))
	}
	if a != writeToken("P", "html") {
		t.Errorf("write token not deterministic")
	}
	if a == writeToken("P", "other") {
		t.Errorf("write token should differ for different payloads")
	}
}
func TestVaultPushReconcilesLostCreateResponse(t *testing.T) {
	const parentKey = "PARENTK2"
	const noteKey = "NTKEYAB2"
	const citekey = "smith2024"
	const region = "recovered notes"
	desiredHTML := markdownToNoteHTML(citekey, region)

	var posts, childReads int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/items":
			posts++
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Error("test server cannot drop the committed response")
				return
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				t.Errorf("hijack committed response: %v", err)
				return
			}
			_ = conn.Close()
		case r.Method == http.MethodGet && r.URL.Path == "/items/"+parentKey+"/children":
			childReads++
			if posts == 0 {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"key": noteKey,
				"data": map[string]any{
					"itemType": "note", "parentItem": parentKey, "note": desiredHTML,
				},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/items/"+noteKey:
			w.Header().Set("Last-Modified-Version", "7")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key": noteKey, "version": 7, "data": map[string]any{"itemType": "note", "parentItem": parentKey, "note": desiredHTML},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c := client.New(&config.Config{BaseURL: srv.URL}, time.Second, 0)
	c.NoCache = true

	dir := t.TempDir()
	notePath := filepath.Join(dir, "note.md")
	writeFile(t, notePath, "## Notes\n"+vaultNotesBegin+"\n"+region+"\n"+vaultNotesEnd+"\n")
	n := &pushNote{
		path: notePath, citekey: citekey, itemKey: parentKey,
		region: region, hasRegion: true,
	}
	result := applyTestVaultPush(c, dir, n, nil, &rootFlags{maxChanges: -1, allowDestructive: true})
	if result.Status != "converged" || result.NoteKey != noteKey {
		t.Fatalf("push result = %+v, want the committed child adopted", result)
	}
	if posts != 1 || childReads != 2 {
		t.Fatalf("writes=%d child reads=%d, want one lost POST, a preflight read, and a reconciliation read", posts, childReads)
	}
	if n.state.NoteKey != noteKey || n.state.NoteVersion != 7 {
		t.Fatalf("persisted state = %+v, want recovered note key and version", n.state)
	}
	if state, err := parseStateComment(readNote(t, notePath)); err != nil || state.NoteKey != noteKey {
		t.Fatalf("vault state = %+v, %v; want recovered key", state, err)
	}

	second := applyTestVaultPush(c, dir, n, map[string]int{noteKey: 7}, &rootFlags{maxChanges: -1, allowDestructive: true})
	if second.Status != "unchanged" || posts != 1 {
		t.Fatalf("second push = %+v, posts=%d; want no duplicate create", second, posts)
	}
}

func applyTestVaultPush(c *client.Client, dir string, n *pushNote, versions map[string]int, flags *rootFlags) pushResult {
	p := planVaultPush(c, "", n, versions, flags)
	if p.changesNote() {
		return p.apply(c, dir, flags)
	}
	return p.result
}

func TestCreateChildNoteRefusesUnresolvedOrAmbiguousReplay(t *testing.T) {
	const parentKey = "PARENTK2"
	const noteHTML = "<h1>Obsidian notes — cite</h1><p><em>Managed from the vault by zotio. Edit in Obsidian.</em></p><p>body</p>"
	for _, tc := range []struct {
		name string
		keys []string
	}{
		{name: "zero matches"},
		{name: "multiple matches", keys: []string{"NTKEYAB2", "NTKEYAB3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, childReads int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPost:
					posts++
					http.Error(w, "write token already used", http.StatusPreconditionFailed)
				case http.MethodGet:
					childReads++
					rows := make([]map[string]any, 0, len(tc.keys))
					for _, key := range tc.keys {
						rows = append(rows, map[string]any{
							"key": key,
							"data": map[string]any{
								"itemType": "note", "parentItem": parentKey, "note": noteHTML,
							},
						})
					}
					_ = json.NewEncoder(w).Encode(rows)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			c := client.New(&config.Config{BaseURL: srv.URL}, time.Second, 0)
			c.NoCache = true

			_, err := reconcileChildNoteCreate(c, parentKey, noteHTML, &client.APIError{StatusCode: http.StatusPreconditionFailed})
			var conflict *childNoteCreateConflict
			if !errors.As(err, &conflict) {
				t.Fatalf("error = %v, want structured committed-create conflict", err)
			}
			if posts != 0 || childReads != 1 {
				t.Fatalf("posts=%d child reads=%d, want one reconciliation read without another create", posts, childReads)
			}
			if got := conflict.Evidence.CandidateKeys; strings.Join(got, ",") != strings.Join(tc.keys, ",") {
				t.Fatalf("candidate keys = %v, want %v", got, tc.keys)
			}
		})
	}
}

// A trashed copy of the note is not the note that a lost create made, however
// the server spells the flag.
func TestReconcileChildNoteCreateReadsEveryTrashFlagSpelling(t *testing.T) {
	const parentKey = "PARENTK2"
	const noteHTML = "<h1>Obsidian notes — cite</h1><p>body</p>"
	rows := make([]map[string]any, 0, 4)
	for key, deleted := range map[string]any{"NTKEYAB2": false, "NTKEYAB3": true, "NTKEYAB4": "1", "NTKEYAB5": 1} {
		rows = append(rows, map[string]any{"key": key, "data": map[string]any{
			"itemType": "note", "parentItem": parentKey, "note": noteHTML, "deleted": deleted,
		}})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(rows)
	}))
	t.Cleanup(srv.Close)
	c := client.New(&config.Config{BaseURL: srv.URL}, time.Second, 0)
	c.NoCache = true
	got, err := reconcileChildNoteCreate(c, parentKey, noteHTML, errors.New("connection lost"))
	if err != nil || got.Key != "NTKEYAB2" || !got.Reconciled {
		t.Fatalf("reconcile = %+v, %v; want the only live note", got, err)
	}
}

func TestWriteNoteStateAppendThenReplace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n.md")
	writeFile(t, path, "## Notes\n"+vaultNotesBegin+"\nmine\n"+vaultNotesEnd+"\n")

	st := pushState{Schema: 1, NoteKey: "K1", NoteVersion: 3, SourceHash: "s", RemoteHash: "r", Renderer: vaultRenderer}
	if err := writeNoteState(path, st); err != nil {
		t.Fatalf("append state: %v", err)
	}
	s := readNote(t, path)
	if got, err := parseStateComment(s); !strings.Contains(s, vaultStatePrefix) || err != nil || got != st {
		t.Fatalf("state not appended/parseable (err=%v):\n%s", err, s)
	}
	if !strings.Contains(s, "mine") {
		t.Errorf("user region lost on state append")
	}

	st.NoteVersion = 4
	st.SourceHash = "s2"
	if err := writeNoteState(path, st); err != nil {
		t.Fatalf("replace state: %v", err)
	}
	s = readNote(t, path)
	if c := strings.Count(s, vaultStatePrefix); c != 1 {
		t.Errorf("state comment duplicated (%d):\n%s", c, s)
	}
	if got, err := parseStateComment(s); err != nil || got != st {
		t.Errorf("state not updated in place (err=%v)", err)
	}
}

func TestResolveVaultOutDir(t *testing.T) {
	// Explicit --vault wins.
	if got, err := resolveVaultOutDir(&rootFlags{maxChanges: -1, allowDestructive: true}, "/x/y"); err != nil || got != "/x/y" {
		t.Errorf("flag out = (%q,%v), want /x/y", got, err)
	}
	// Config fallback.
	root := t.TempDir()
	cfg := filepath.Join(t.TempDir(), "config.toml")
	writeFile(t, cfg, fmt.Sprintf("[vault]\nroot = %q\nnotes_dir = \"refs\"\n", root))
	if got, err := resolveVaultOutDir(&rootFlags{configPath: cfg, maxChanges: -1, allowDestructive: true}, ""); err != nil || got != filepath.Join(root, "refs") {
		t.Errorf("config out = (%q,%v), want %s/refs", got, err, root)
	}
	// Neither -> error.
	if _, err := resolveVaultOutDir(&rootFlags{configPath: filepath.Join(t.TempDir(), "missing.toml"), maxChanges: -1, allowDestructive: true}, ""); err == nil {
		t.Errorf("expected error with no --vault and no config")
	}
}

func TestLoadPushNotesParsesStateAndRegion(t *testing.T) {
	dir := t.TempDir()
	st := pushState{Schema: 1, NoteKey: "N1", NoteVersion: 2, SourceHash: "h", RemoteHash: "r", Renderer: vaultRenderer}
	writeFile(t, filepath.Join(dir, "a.md"),
		"---\nzotero_key: K1\ncitekey: smith2024\nzotero_library: users/42\n---\n\n## Notes\n"+
			vaultNotesBegin+"\nbody text\n"+vaultNotesEnd+"\n"+stateComment(st)+"\n")
	writeFile(t, filepath.Join(dir, "no-region.md"), "---\nzotero_key: K2\n---\n\nplain\n")

	set, err := loadVaultNoteSet(dir)
	if err != nil {
		t.Fatalf("loadVaultNoteSet: %v", err)
	}
	notes := set.notes
	if len(notes) != 2 {
		t.Fatalf("loaded %d notes, want 2", len(notes))
	}
	var a *pushNote
	for _, n := range notes {
		if n.itemKey == "K1" {
			a = n
		}
	}
	if a == nil {
		t.Fatalf("note K1 not loaded")
	}
	if a.citekey != "smith2024" || a.library != "users/42" || !a.hasRegion || strings.TrimSpace(a.region) != "body text" {
		t.Errorf("parsed note wrong: %+v", a)
	}
	if a.state != st {
		t.Errorf("state mismatch: got %+v want %+v", a.state, st)
	}
}

func TestParsePushNoteLogseqProperties(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logseq.md")
	writeFile(t, path, strings.Join([]string{
		"citekey:: smith2024",
		"zotero-key:: K1",
		"zotero-library:: users/42",
		"zotero:: zotero://select/library/items/K1",
		"",
		"## Notes",
		vaultNotesBegin,
		"body text",
		vaultNotesEnd,
	}, "\n"))

	note := vaultRecoveryParse(t, path)
	if note.itemKey != "K1" || note.citekey != "smith2024" || note.library != "users/42" || !note.hasRegion {
		t.Errorf("parsed Logseq note wrong: %+v", note)
	}
}

func TestVaultPushReportFailsForNoteFailures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		results  []pushResult
		wantExit int
		wantWord string
	}{
		{"failed alone", []pushResult{{File: "note.md", Status: "failed"}}, 1, "failed"},
		{"conflict", []pushResult{{File: "note.md", Status: "conflict"}}, 1, "conflict"},
		{"would_conflict", []pushResult{{File: "note.md", Status: "would_conflict"}}, 1, "would_conflict"},
		{"remote_deleted alone", []pushResult{{File: "note.md", Status: "remote_deleted"}}, 1, "remote_deleted"},
		{"failed with applied", []pushResult{{File: "a.md", Status: "updated"}, {File: "b.md", Status: "failed"}}, 13, "failed"},
		{"remote_deleted with applied", []pushResult{{File: "a.md", Status: "created"}, {File: "b.md", Status: "remote_deleted"}}, 13, "remote_deleted"},
		{"conflict with applied", []pushResult{{File: "a.md", Status: "updated"}, {File: "b.md", Status: "conflict"}}, 1, "conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newVaultPushCmd(&rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true})
			var out bytes.Buffer
			cmd.SetOut(&out)

			err := printVaultWriteReport(cmd, tc.results, "vault", &rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}, false, "Pushed", "Would push")
			if code := ExitCode(err); code != tc.wantExit {
				t.Fatalf("exit code = %d, want %d (err=%v)", code, tc.wantExit, err)
			}
			if !strings.Contains(out.String(), tc.wantWord) {
				t.Fatalf("report did not render %q: %s", tc.wantWord, out.String())
			}
		})
	}
}

func TestVaultPushReportsUnreadableNotes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod(0000) is not enforced for root; unreadable-note path cannot be exercised")
	}
	// No note is pushable (one is unreadable, the other unmanaged), so any
	// outbound request is a bug.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request while all notes are unreadable/unmanaged")
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	dir := t.TempDir()
	// A real managed note made unreadable (permission denied) — distinct from a
	// MISSING file, which readVaultFile legitimately treats as absent. This is
	// the swallowed-read-failure the fix must surface.
	unreadable := filepath.Join(dir, "unreadable.md")
	writeFile(t, unreadable, "---\nzotero_key: ABCD2345\n---\nbody")
	if err := os.Chmod(unreadable, 0o000); err != nil {
		t.Fatalf("chmod unreadable note: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o644) })
	writeFile(t, filepath.Join(dir, "plain.md"), "not a managed note")

	set, err := loadVaultNoteSet(dir)
	if err != nil {
		t.Fatalf("loadVaultNoteSet: %v", err)
	}
	notes, warnings := set.notes, set.warnings
	if len(notes) != 1 || len(warnings) != 1 {
		t.Fatalf("got %d notes and %d warnings, want 1 note and 1 warning", len(notes), len(warnings))
	}
	if !strings.Contains(warnings[0], "unreadable.md") {
		t.Fatalf("warning does not name unreadable note: %q", warnings[0])
	}

	cmd := newVaultPushCmd(&rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--vault", dir})
	err = cmd.Execute()
	if code := ExitCode(err); code != 13 {
		t.Fatalf("vault push exit code = %d, want 13 (err=%v)", code, err)
	}
	var report vaultWriteReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v\n%s", err, stdout.String())
	}
	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "unreadable.md") {
		t.Fatalf("report warnings = %#v", report.Warnings)
	}
	if stderr.Len() != 0 {
		t.Fatalf("JSON mode should not print warnings to stderr: %s", stderr.String())
	}
}
func TestVaultPushAllReadableNotesExitZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request for an unbound note")
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "plain.md"), "not a managed note")
	cmd := newVaultPushCmd(&rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--vault", dir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("vault push with readable note: %v", err)
	}
}

// runVaultPreviewWithoutWriting is the shared harness behind the vault
// push/pull preview gates: it serves each fixture response at its URL path
// while recording any non-GET request as a write violation, runs one vault
// direction's command in preview, and asserts the shared safety invariant —
// no Zotero write request, a preview report counting one countsKey note, the
// vault file left byte-for-byte unchanged, and no conflict artifact written.
func runVaultPreviewWithoutWriting(t *testing.T, direction, tcName string, flags rootFlags, newCmd func(*rootFlags) *cobra.Command, responses map[string][]byte, writeFixture func(t *testing.T, outDir string) (notePath string, before []byte), countsKey string) {
	t.Helper()
	var violation string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			violation = r.Method + " " + r.URL.Path
			http.Error(w, "unexpected write under preview", http.StatusInternalServerError)
			return
		}
		body, ok := responses[r.URL.Path]
		if !ok {
			t.Errorf("unexpected GET %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	outDir := t.TempDir()
	notePath, before := writeFixture(t, outDir)

	cmd := newCmd(&flags)
	cmd.SetArgs([]string{"--vault", outDir})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("vault %s (%s): %v", direction, tcName, err)
	}
	if violation != "" {
		t.Fatalf("%s: preview issued a Zotero write request: %s", tcName, violation)
	}

	var report vaultWriteReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode report %q: %v", out.String(), err)
	}
	if !report.Preview || report.DryRun != flags.dryRun || report.Counts[countsKey] != 1 {
		t.Errorf("%s report = %+v, want preview + dry_run=%v + 1 %q note", tcName, report, flags.dryRun, countsKey)
	}

	after, err := os.ReadFile(notePath)
	if err != nil {
		t.Fatalf("read note after preview: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("%s: preview modified the vault note", tcName)
	}
	if _, err := os.Stat(filepath.Join(outDir, vaultConflictsDir)); !os.IsNotExist(err) {
		t.Fatalf("%s: preview wrote a conflict artifact", tcName)
	}
}

// TestVaultPushPreviewsWithoutWriting proves the default gate. Neither a bare
// invocation nor --agent sends a PATCH or changes local note state.
func TestVaultPushPreviewsWithoutWriting(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags rootFlags
	}{
		{name: "bare", flags: rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}},
		{name: "agent", flags: rootFlags{asJSON: true, agent: true, maxChanges: -1, allowDestructive: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFixture := func(t *testing.T, outDir string) (string, []byte) {
				t.Helper()
				region := "updated local notes"
				state := pushState{
					Schema:      noteStateSchema,
					NoteKey:     "NTKEYAB2",
					NoteVersion: 5,
					SourceHash:  sha256hex("original notes"),
					RemoteHash:  sha256hex(markdownToNoteHTML("cite1", "original notes")),
					Renderer:    vaultRenderer,
				}
				notePath := filepath.Join(outDir, "note.md")
				writeFile(t, notePath, "---\nzotero_key: K1\ncitekey: cite1\n---\n\n## Notes\n"+
					vaultNotesBegin+"\n"+region+"\n"+vaultNotesEnd+"\n"+stateComment(state)+"\n")
				before, err := os.ReadFile(notePath)
				if err != nil {
					t.Fatalf("read fixture: %v", err)
				}
				return notePath, before
			}
			runVaultPreviewWithoutWriting(t, "push", tc.name, tc.flags, newVaultPushCmd, map[string][]byte{
				"/users/0/items":          []byte(`{"NTKEYAB2":5}`),
				"/users/0/items/NTKEYAB2": []byte(`{"version":5,"data":{"itemType":"note","parentItem":"K1","note":"<p>remote</p>"}}`),
			}, writeFixture, "would_update")
		})
	}
}

func TestVaultPushUsesResolvedWebLibrary(t *testing.T) {
	home := isolateAuthHome(t)
	t.Setenv("ZOTERO_USER_ID", "")
	const legacyConfig = "user_id = '111'\n"
	const webItems = "/users/222/items"
	const edited = "edited notes"
	var patches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/keys/current":
			_, _ = fmt.Fprint(w, `{"userID":222}`)
		case r.Method == http.MethodGet && (r.URL.Path == webItems || r.URL.Path == "/api/users/0/items"):
			_, _ = fmt.Fprintf(w, `{"%s":5}`, vltNoteKey)
		case r.Method == http.MethodGet && r.URL.Path == webItems+"/"+vltNoteKey:
			version, region := 5, "local notes"
			if patches.Load() > 0 {
				version, region = 6, edited
			}
			_, _ = fmt.Fprintf(w, `{"version":%d,"library":{"type":"user","id":222},"data":{"itemType":"note","parentItem":%q,"note":%q}}`,
				version, vltItemKey, markdownToNoteHTML(vltCitekey, region))
		case r.Method == http.MethodPatch && r.URL.Path == webItems+"/"+vltNoteKey:
			if got := r.Header.Get("If-Unmodified-Since-Version"); got != "5" {
				t.Errorf("PATCH version = %q, want 5", got)
			}
			patches.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	interceptZoteroAPIs(t, srv)

	cfgPath := filepath.Join(home, "config.toml")
	writeFile(t, cfgPath, legacyConfig)
	t.Setenv("ZOTERO_CONFIG", cfgPath)
	t.Setenv("ZOTERO_API_KEY", "new-vault-key")
	dir := t.TempDir()
	notePath, before := vltWriteNote(t, dir, "users/222", edited)
	run := func(yes bool, wantStatus string) {
		t.Helper()
		flags := rootFlags{yes: yes, asJSON: true, maxChanges: -1, timeout: time.Second}
		out, err := vltRun(t, newVaultPushCmd, flags, "--vault", dir)
		if err != nil {
			t.Fatalf("vault push (yes=%v): %v", yes, err)
		}
		var report vaultWriteReport
		if err := json.Unmarshal([]byte(out), &report); err != nil || report.Counts[wantStatus] != 1 {
			t.Fatalf("vault push report = %s (%v), want one %s note", out, err, wantStatus)
		}
	}

	run(false, "would_update")
	if got := patches.Load(); got != 0 {
		t.Fatalf("preview sent %d PATCHes, want none", got)
	}
	vltAssertUnchanged(t, notePath, before)
	if data, err := os.ReadFile(cfgPath); err != nil || string(data) != legacyConfig {
		t.Fatalf("preview changed the config: %q (%v)", data, err)
	}
	run(true, "updated")
	if got := patches.Load(); got != 1 {
		t.Fatalf("apply sent %d PATCHes, want one", got)
	}

	t.Setenv("ZOTERO_API_KEY", "")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(home, "missing.toml"))
	run(true, "skipped")
	if got := patches.Load(); got != 1 {
		t.Fatalf("desktop with unknown library changed the write count to %d", got)
	}
}

func TestVaultPushFailedPlanDoesNotWriteWithZeroCap(t *testing.T) {
	const noteKey = "NTKEYAB2"
	const parentKey = "PARENTK2"
	var noteReads, patches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/0/items":
			_, _ = fmt.Fprintf(w, `{"%s":5}`, noteKey)
		case r.Method == http.MethodGet && r.URL.Path == "/users/0/items/"+noteKey:
			if noteReads.Add(1) == 1 {
				http.NotFound(w, r)
				return
			}
			_, _ = fmt.Fprintf(w, `{"version":5,"data":{"itemType":"note","parentItem":%q,"note":"<p>original</p>"}}`, parentKey)
		case r.Method == http.MethodPatch && r.URL.Path == "/users/0/items/"+noteKey:
			patches.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	dir := t.TempDir()
	notePath := filepath.Join(dir, "note.md")
	state := pushState{Schema: noteStateSchema, NoteKey: noteKey, NoteVersion: 5,
		SourceHash: sha256hex("original"), RemoteHash: sha256hex("<p>original</p>"), Renderer: vaultRenderer}
	before := "---\nzotero_key: " + parentKey + "\ncitekey: cite1\n---\n\n## Notes\n" +
		vaultNotesBegin + "\nupdated local notes\n" + vaultNotesEnd + "\n" + stateComment(state) + "\n"
	writeFile(t, notePath, before)

	cmd := newVaultPushCmd(&rootFlags{yes: true, asJSON: true, maxChanges: 0})
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.SetArgs([]string{"--vault", dir})
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.Execute(); ExitCode(err) != 1 {
		t.Fatalf("vault push error = %v, want a failed planning result", err)
	}
	var report vaultWriteReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.Preview || report.Counts["failed"] != 1 {
		t.Fatalf("vault push report = %s (%v), want one failed note in apply mode", &out, err)
	}
	if noteReads.Load() != 1 || patches.Load() != 0 || readNote(t, notePath) != before {
		t.Fatalf("failed plan changed state or was retried: note reads = %d, PATCHes = %d", noteReads.Load(), patches.Load())
	}
}

// TestVaultResolvePreviewsWithoutWriting proves resolve's default gate: neither
// a bare invocation nor --agent applies a write, even though --keep-vault
// targets a note whose vault region differs from the last-pushed baseline (so
// the apply branch would PATCH). The fixture note key must be exactly 8
// uppercase-alphanumeric characters — validateKeyArg rejects anything
// shorter before the gate is ever reached. --yes must still apply.
// resolveFixture writes two conflicting notes, a.md and b.md, that share
// citekey, and serves each child note as remoteText. It returns the vault
// directory and the note bytes by file name.
func resolveFixture(t *testing.T, citekey string) (string, map[string]string) {
	t.Helper()
	items := map[string]string{"NTKEYAAA": "ITEMAAAA", "NTKEYBBB": "ITEMBBBB"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if r.Method == http.MethodGet && r.URL.Query().Get("format") == "versions" {
			w.Header().Set("Last-Modified-Version", "7")
			_, _ = w.Write([]byte(`{"NTKEYAAA":7,"NTKEYBBB":7}`))
			return
		}
		if r.Method != http.MethodGet || items[key] == "" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Last-Modified-Version", "7")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": 7,
			"data":    map[string]string{"itemType": "note", "parentItem": items[key], "note": markdownToNoteHTML(citekey, "remote text")},
		})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	outDir := t.TempDir()
	files := map[string]string{}
	for name, noteKey := range map[string]string{"a.md": "NTKEYAAA", "b.md": "NTKEYBBB"} {
		body := "---\nzotero_key: " + items[noteKey] + "\ncitekey: \"" + citekey + "\"\n---\n\n## Notes\n" +
			vaultNotesBegin + "\nlocal text\n" + vaultNotesEnd + "\n" +
			stateComment(pushState{Schema: noteStateSchema, NoteKey: noteKey, NoteVersion: 5, SourceHash: sha256hex("base"), Renderer: vaultRenderer}) + "\n"
		writeFile(t, filepath.Join(outDir, name), body)
		files[name] = body
	}
	return outDir, files
}

func runKeepRemote(t *testing.T, outDir, target string) error {
	t.Helper()
	cmd := newVaultResolveCmd(&rootFlags{yes: true, allowDestructive: true, maxChanges: -1})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{target, "--keep-remote", "--vault", outDir})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	return cmd.Execute()
}

// The command printed in a conflict record must act on the note the record is
// about, also when the citation key is absent or shared.
func TestVaultResolveCommandSelectsReportedNote(t *testing.T) {
	for _, citekey := range []string{"", "smith2024"} {
		t.Run("citekey="+citekey, func(t *testing.T) {
			outDir, files := resolveFixture(t, citekey)
			set, err := loadVaultNoteSet(outDir)
			notes := set.notes
			if err != nil || len(notes) != 2 {
				t.Fatalf("load notes = %d, %v", len(notes), err)
			}
			record, err := writeConflictArtifact(outDir, notes[1], 7, "<p>remote</p>")
			if err != nil {
				t.Fatalf("write conflict record: %v", err)
			}
			data, err := os.ReadFile(record)
			if err != nil {
				t.Fatalf("read conflict record: %v", err)
			}
			m := regexp.MustCompile(`vault resolve '([^']*)' --keep-remote`).FindStringSubmatch(string(data))
			if m == nil {
				t.Fatalf("no resolve command in record:\n%s", data)
			}
			if err := runKeepRemote(t, outDir, m[1]); err != nil {
				t.Fatalf("printed command: %v", err)
			}
			a, _ := os.ReadFile(filepath.Join(outDir, "a.md"))
			b, _ := os.ReadFile(filepath.Join(outDir, "b.md"))
			if string(a) != files["a.md"] {
				t.Fatalf("the command for b.md rewrote a.md:\n%s", a)
			}
			if !strings.Contains(string(b), "remote text") {
				t.Fatalf("b.md was not resolved:\n%s", b)
			}
		})
	}
}

// A copied note file shares every key with its original, so the printed command
// must name the file.
func TestVaultResolveCommandSelectsOneOfCopiedNotes(t *testing.T) {
	outDir, files := resolveFixture(t, "smith2024")
	writeFile(t, filepath.Join(outDir, "b copy.md"), files["b.md"])
	set, err := loadVaultNoteSet(outDir)
	if err != nil || len(set.notes) != 3 {
		t.Fatalf("load notes = %d, %v", len(set.notes), err)
	}
	command := vaultResolveCommand(set.notes[2], "--keep-remote")
	m := regexp.MustCompile(`vault resolve '([^']*)'`).FindStringSubmatch(command)
	if m == nil {
		t.Fatalf("no target in %q", command)
	}
	if err := runKeepRemote(t, outDir, m[1]); err != nil {
		t.Fatalf("printed command: %v", err)
	}
	if got := readNote(t, filepath.Join(outDir, "b copy.md")); got != files["b.md"] {
		t.Fatalf("the command for b.md rewrote its copy:\n%s", got)
	}
	if got := readNote(t, filepath.Join(outDir, "b.md")); !strings.Contains(got, "remote text") {
		t.Fatalf("b.md was not resolved:\n%s", got)
	}
}

func TestVaultResolveRefusesEmptyOrSharedTarget(t *testing.T) {
	for _, tc := range []struct{ name, citekey, target, want string }{
		{"empty", "", "", "empty target"},
		{"shared citekey", "smith2024", "smith2024", "ITEMBBBB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outDir, files := resolveFixture(t, tc.citekey)
			err := runKeepRemote(t, outDir, tc.target)
			if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("resolve %q = %v, want a usage error naming %q", tc.target, err, tc.want)
			}
			for name, want := range files {
				if got, _ := os.ReadFile(filepath.Join(outDir, name)); string(got) != want {
					t.Fatalf("refused resolve rewrote %s:\n%s", name, got)
				}
			}
		})
	}
}

func TestVaultResolvePreviewsWithoutWriting(t *testing.T) {
	const citekey = "cite1"
	const noteKey = "NTKEYAB2" // validateKeyArg: exactly 8 uppercase-alnum chars
	const region = "vault copy wins"

	newFixture := func(t *testing.T) (outDir, notePath string, before []byte, artifact string) {
		t.Helper()
		outDir = t.TempDir()
		state := pushState{
			Schema:      noteStateSchema,
			NoteKey:     noteKey,
			NoteVersion: 5,
			SourceHash:  sha256hex("original notes"),
			RemoteHash:  sha256hex(markdownToNoteHTML(citekey, "original notes")),
			Renderer:    vaultRenderer,
		}
		notePath = filepath.Join(outDir, "note.md")
		writeFile(t, notePath, "---\nzotero_key: K1\ncitekey: "+citekey+"\n---\n\n## Notes\n"+
			vaultNotesBegin+"\n"+region+"\n"+vaultNotesEnd+"\n"+stateComment(state)+"\n")
		var err error
		before, err = os.ReadFile(notePath)
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}

		// A conflict artifact resolve must leave untouched in preview mode
		// (removeConflictArtifacts matches on this exact citekey--noteKey
		// prefix and the run's library: the personal library with an
		// unknown ID here).
		confDir := filepath.Join(outDir, vaultConflictsDir)
		if err := os.MkdirAll(confDir, 0o755); err != nil {
			t.Fatalf("mkdir conflicts dir: %v", err)
		}
		artifact = filepath.Join(confDir, sanitizeVaultFilename(citekey+"--"+noteKey+"--"+vaultConflictLibraryTag("")+"--remote-v7")+".md")
		writeFile(t, artifact, "conflict body")
		return outDir, notePath, before, artifact
	}

	for _, tc := range []struct {
		name  string
		flags rootFlags
	}{
		{name: "bare", flags: rootFlags{maxChanges: -1, allowDestructive: true}},
		{name: "agent", flags: rootFlags{agent: true, maxChanges: -1, allowDestructive: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var violation string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					violation = r.Method + " " + r.URL.Path
					http.Error(w, "unexpected write under preview", http.StatusInternalServerError)
					return
				}
				w.Header().Set("Last-Modified-Version", "7")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"version":7,"data":{"itemType":"note","parentItem":"K1","note":"<p>live</p>"}}`))
			}))
			t.Cleanup(srv.Close)
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

			outDir, notePath, before, artifact := newFixture(t)

			flags := tc.flags
			cmd := newVaultResolveCmd(&flags)
			cmd.SetArgs([]string{citekey, "--keep-vault", "--vault", outDir})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("vault resolve (%s): %v", tc.name, err)
			}
			if violation != "" {
				t.Fatalf("%s: preview issued a non-GET request: %s", tc.name, violation)
			}

			after, err := os.ReadFile(notePath)
			if err != nil {
				t.Fatalf("read note after preview: %v", err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("%s: preview modified the vault note", tc.name)
			}
			if _, err := os.Stat(artifact); err != nil {
				t.Fatalf("%s: preview removed the conflict artifact: %v", tc.name, err)
			}
		})
	}

	// --yes applies: the PATCH reaches the server, the vault note's baseline
	// advances, and the conflict artifact is cleared — the mirror image of the
	// preview assertions above, proving the gate (not something else) is what
	// blocked the write.
	t.Run("yes applies", func(t *testing.T) {
		var patched bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				w.Header().Set("Last-Modified-Version", "7")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"version":7,"data":{"itemType":"note","parentItem":"K1","note":"<p>live</p>"}}`))
			case http.MethodPatch:
				patched = true
			default:
				t.Errorf("unexpected method %s %s", r.Method, r.URL.Path)
				http.Error(w, "unexpected method", http.StatusBadRequest)
				return
			}
		}))
		t.Cleanup(srv.Close)
		t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
		t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

		outDir, notePath, before, artifact := newFixture(t)

		flags := rootFlags{yes: true, maxChanges: -1, allowDestructive: true}
		cmd := newVaultResolveCmd(&flags)
		cmd.SetArgs([]string{citekey, "--keep-vault", "--vault", outDir})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("vault resolve --yes: %v", err)
		}
		if !patched {
			t.Fatalf("--yes did not PATCH the Zotero note")
		}

		after, err := os.ReadFile(notePath)
		if err != nil {
			t.Fatalf("read note after apply: %v", err)
		}
		if bytes.Equal(before, after) {
			t.Fatalf("--yes should have advanced the vault note's baseline state")
		}
		if _, err := os.Stat(artifact); !os.IsNotExist(err) {
			t.Fatalf("--yes should have removed the conflict artifact (err=%v)", err)
		}
	})
}

// TestVaultResolvePreviewDetectsRemotelyDeletedNote is the regression guard for
// d047d69: gating vault resolve dropped the unconditional c.DryRun = false,
// which had a second purpose beyond forcing writes off -- it forced reads
// live. client.DryRun suppresses every HTTP verb, GET included, and returns a
// stubbed, error-free response, so under --dry-run (including inside a
// `workflow run` preview, which injects --dry-run into every step) getNote
// silently returned a fabricated zero-version note instead of the server's
// 404, and preview printed a confident but false "would resolve" message.
// Both --dry-run and a bare invocation must surface the read error instead.
func TestVaultResolvePreviewDetectsRemotelyDeletedNote(t *testing.T) {
	const citekey = "cite1"
	const noteKey = "NTKEYAB2" // validateKeyArg: exactly 8 uppercase-alnum chars
	const region = "vault copy wins"

	for _, tc := range []struct {
		name  string
		flags rootFlags
	}{
		{name: "dry-run", flags: rootFlags{dryRun: true, maxChanges: -1, allowDestructive: true}},
		{name: "bare", flags: rootFlags{maxChanges: -1, allowDestructive: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var nonGET string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					nonGET = r.Method + " " + r.URL.Path
					http.Error(w, "unexpected write under preview", http.StatusInternalServerError)
					return
				}
				// The remote child note is gone: Zotero answers 404.
				http.Error(w, `{"message":"Not found"}`, http.StatusNotFound)
			}))
			t.Cleanup(srv.Close)
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

			outDir := t.TempDir()
			state := pushState{
				Schema:      noteStateSchema,
				NoteKey:     noteKey,
				NoteVersion: 5,
				SourceHash:  sha256hex("original notes"),
				RemoteHash:  sha256hex(markdownToNoteHTML(citekey, "original notes")),
				Renderer:    vaultRenderer,
			}
			writeFile(t, filepath.Join(outDir, "note.md"), "---\nzotero_key: K1\ncitekey: "+citekey+"\n---\n\n## Notes\n"+
				vaultNotesBegin+"\n"+region+"\n"+vaultNotesEnd+"\n"+stateComment(state)+"\n")

			flags := tc.flags
			cmd := newVaultResolveCmd(&flags)
			cmd.SetArgs([]string{citekey, "--keep-vault", "--vault", outDir})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			err := cmd.Execute()
			if nonGET != "" {
				t.Fatalf("%s: preview issued a non-GET request: %s", tc.name, nonGET)
			}
			if err == nil {
				t.Fatalf("%s: remotely-deleted note was not surfaced as an error during preview; output: %q", tc.name, out.String())
			}
			if strings.Contains(out.String(), "Would resolve") {
				t.Fatalf("%s: preview printed a false success message despite the remote 404: %q", tc.name, out.String())
			}
		})
	}
}

// TestVaultResolvePreviewPerformsLiveRead is the read half of the same
// regression guard: it proves the preview's getNote call reaches the server
// as a real GET rather than degrading to a client.DryRun stub, while still
// issuing zero non-GET requests. An accurate preview requires real remote
// state; the write-safety property is that it performs no writes, not that it
// performs no requests.
func TestVaultResolvePreviewPerformsLiveRead(t *testing.T) {
	const citekey = "cite1"
	const noteKey = "NTKEYAB2"
	const region = "vault copy wins"

	for _, tc := range []struct {
		name  string
		flags rootFlags
	}{
		{name: "dry-run", flags: rootFlags{dryRun: true, maxChanges: -1, allowDestructive: true}},
		{name: "bare", flags: rootFlags{maxChanges: -1, allowDestructive: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotLiveGET bool
			var nonGET string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					nonGET = r.Method + " " + r.URL.Path
					http.Error(w, "unexpected write under preview", http.StatusInternalServerError)
					return
				}
				if r.URL.Path == "/users/0/items/"+noteKey {
					gotLiveGET = true
				}
				w.Header().Set("Last-Modified-Version", "7")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"version":7,"data":{"itemType":"note","parentItem":"K1","note":"<p>live</p>"}}`))
			}))
			t.Cleanup(srv.Close)
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

			outDir := t.TempDir()
			state := pushState{
				Schema:      noteStateSchema,
				NoteKey:     noteKey,
				NoteVersion: 5,
				SourceHash:  sha256hex("original notes"),
				RemoteHash:  sha256hex(markdownToNoteHTML(citekey, "original notes")),
				Renderer:    vaultRenderer,
			}
			writeFile(t, filepath.Join(outDir, "note.md"), "---\nzotero_key: K1\ncitekey: "+citekey+"\n---\n\n## Notes\n"+
				vaultNotesBegin+"\n"+region+"\n"+vaultNotesEnd+"\n"+stateComment(state)+"\n")

			flags := tc.flags
			cmd := newVaultResolveCmd(&flags)
			cmd.SetArgs([]string{citekey, "--keep-vault", "--vault", outDir})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("vault resolve preview (%s): %v", tc.name, err)
			}
			if nonGET != "" {
				t.Fatalf("%s: preview issued a non-GET request: %s", tc.name, nonGET)
			}
			if !gotLiveGET {
				t.Fatalf("%s: preview never reached the server with a live GET on the note endpoint (read was stubbed)", tc.name)
			}
			if !strings.Contains(out.String(), "Would resolve") {
				t.Fatalf("%s: expected a would-resolve preview message, got %q", tc.name, out.String())
			}
		})
	}
}

// TestPatchWithConflictStateMachine exercises patchWithConflict, the sole
// 412 guard that must never overwrite a diverged remote note.
func TestPatchWithConflictStateMachine(t *testing.T) {
	// The PATCH 500 case walks the client's 5xx retry ladder; keep it in
	// milliseconds so this table does not sleep out seven real seconds.
	fastRetryBackoff(t)
	const noteKey = "ABCD2345"
	const citekey = "smith2024"
	const itemKey = "ITEMKEY2"

	baselineRegion := "baseline notes"
	baselineHTML := markdownToNoteHTML(citekey, baselineRegion)
	baselineState := pushState{
		Schema:      noteStateSchema,
		NoteKey:     noteKey,
		NoteVersion: 5,
		SourceHash:  sha256hex(baselineRegion),
		RemoteHash:  sha256hex(baselineHTML),
		Renderer:    vaultRenderer,
	}

	// The local edit that triggers pushOne's PATCH path.
	localRegion := "updated local notes"
	srcHash := sha256hex(localRegion)
	desiredHTML := markdownToNoteHTML(citekey, localRegion)

	// Helper: build a managed vault file with the given baseline.
	newVaultNote := func(t *testing.T, outDir string) *pushNote {
		t.Helper()
		notePath := filepath.Join(outDir, citekey+".md")
		body := "---\nzotero_key: " + itemKey + "\ncitekey: " + citekey + "\n---\n\n## Notes\n" +
			vaultNotesBegin + "\n" + localRegion + "\n" + vaultNotesEnd + "\n" + stateComment(baselineState) + "\n"
		writeFile(t, notePath, body)
		return vaultRecoveryParse(t, notePath)
	}

	// Helper: httptest client that never hits localhost:23119.
	newClient := func(srv *httptest.Server) *client.Client {
		c := client.New(&config.Config{BaseURL: srv.URL}, time.Second, 0)
		c.NoCache = true
		return c
	}

	noteBody := func(ver int, html string) string {
		b, _ := json.Marshal(map[string]any{"version": ver, "data": map[string]string{"itemType": "note", "parentItem": itemKey, "note": html}})
		return string(b)
	}

	t.Run("patch 200 -> updated and state rewritten", func(t *testing.T) {
		outDir := t.TempDir()
		n := newVaultNote(t, outDir)

		// Server: PATCH succeeds, then finalizeState GETs the written note.
		liveVer := 6
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodPatch:
				w.WriteHeader(http.StatusNoContent)
			case http.MethodGet:
				w.Header().Set("Last-Modified-Version", fmt.Sprintf("%d", liveVer))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(noteBody(liveVer, desiredHTML)))
			default:
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				http.Error(w, "unexpected", http.StatusInternalServerError)
			}
		}))
		t.Cleanup(srv.Close)

		res := patchWithConflict(newClient(srv), outDir, n, srcHash, desiredHTML, n.state.NoteVersion, &rootFlags{maxChanges: -1, allowDestructive: true})
		if res.Status != "updated" {
			t.Fatalf("status = %q (%s), want updated", res.Status, res.Note)
		}
		if _, err := os.Stat(filepath.Join(outDir, vaultConflictsDir)); !os.IsNotExist(err) {
			t.Fatalf("updated must not create conflict dir: %v", err)
		}
		// Baseline should be advanced to the live version + desired content.
		after, _ := parseStateComment(readNote(t, n.path))
		if after.NoteVersion != liveVer {
			t.Errorf("state NoteVersion = %d, want %d", after.NoteVersion, liveVer)
		}
		if after.SourceHash != srcHash {
			t.Errorf("state SourceHash = %q, want %q", after.SourceHash, srcHash)
		}
		if after.RemoteHash != sha256hex(desiredHTML) {
			t.Errorf("state RemoteHash mismatch")
		}
	})

	t.Run("patch 500 -> error and no conflict directory", func(t *testing.T) {
		outDir := t.TempDir()
		n := newVaultNote(t, outDir)
		before, _ := os.ReadFile(n.path)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		res := patchWithConflict(newClient(srv), outDir, n, srcHash, desiredHTML, n.state.NoteVersion, &rootFlags{maxChanges: -1, allowDestructive: true})
		if res.Status != "failed" {
			t.Fatalf("status = %q (%s), want failed", res.Status, res.Note)
		}
		if _, err := os.Stat(filepath.Join(outDir, vaultConflictsDir)); !os.IsNotExist(err) {
			t.Fatalf("error must not create conflict dir: %v", err)
		}
		after, _ := os.ReadFile(n.path)
		pending := baselineState
		pending.PendingSourceHash, pending.PendingRemoteHash = srcHash, sha256hex(desiredHTML)
		if string(after) != replaceOrInsertStateComment(string(before), pending) {
			t.Fatalf("error must preserve the baseline and region, with only the pending intent added")
		}
	})

	t.Run("412 then GET baseline then PATCH 200 -> updated (fast-forward)", func(t *testing.T) {
		outDir := t.TempDir()
		n := newVaultNote(t, outDir)

		liveVer := 7
		var patchCount int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch {
				patchCount++
				if patchCount == 1 {
					http.Error(w, "precondition failed", http.StatusPreconditionFailed)
					return
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if r.Method == http.MethodGet {
				// First GET: classifier fetch returns baseline HTML (remote body
				// unchanged, only version moved). Second GET: finalizeState.
				w.Header().Set("Last-Modified-Version", fmt.Sprintf("%d", liveVer))
				w.Header().Set("Content-Type", "application/json")
				// Return baseline HTML on the classifier GET; desiredHTML on
				// finalize GET. We distinguish by counting PATCH attempts.
				html := baselineHTML
				if patchCount >= 2 {
					html = desiredHTML
				}
				_, _ = w.Write([]byte(noteBody(liveVer, html)))
				return
			}
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		res := patchWithConflict(newClient(srv), outDir, n, srcHash, desiredHTML, n.state.NoteVersion, &rootFlags{maxChanges: -1, allowDestructive: true})
		if res.Status != "updated" {
			t.Fatalf("status = %q (%s), want updated", res.Status, res.Note)
		}
		if _, err := os.Stat(filepath.Join(outDir, vaultConflictsDir)); !os.IsNotExist(err) {
			t.Fatalf("fast-forward must not create conflict dir: %v", err)
		}
		after, _ := parseStateComment(readNote(t, n.path))
		if after.NoteVersion != liveVer {
			t.Errorf("state NoteVersion = %d, want %d", after.NoteVersion, liveVer)
		}
		if after.SourceHash != srcHash {
			t.Errorf("SourceHash = %q, want %q", after.SourceHash, srcHash)
		}
	})

	// The retry after a 412 can fail for reasons that have nothing to do with
	// convergence (network, 5xx, rate limit, a second concurrent edit). That is
	// a FAILED WRITE. It used to `fallthrough` into the converged arm, which
	// recorded RemoteHash = the old remote body and SourceHash = the new local
	// body: a baseline claiming the remote holds content it does not hold, so
	// no later push ever retried and the divergence became permanent.
	t.Run("412 then GET baseline then retry PATCH fails -> error, baseline untouched", func(t *testing.T) {
		fastRetryBackoff(t)
		outDir := t.TempDir()
		n := newVaultNote(t, outDir)
		before, _ := os.ReadFile(n.path)

		liveVer := 9
		var patchCount int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch {
				patchCount++
				if patchCount == 1 {
					http.Error(w, "precondition failed", http.StatusPreconditionFailed)
					return
				}
				// The retry fails: the write never lands.
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			if r.Method == http.MethodGet {
				// Remote body still equals the recorded baseline, so the
				// classifier takes the retry arm — and the live body is NOT the
				// desired body, so nothing has converged.
				w.Header().Set("Last-Modified-Version", fmt.Sprintf("%d", liveVer))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(noteBody(liveVer, baselineHTML)))
				return
			}
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		res := patchWithConflict(newClient(srv), outDir, n, srcHash, desiredHTML, n.state.NoteVersion, &rootFlags{maxChanges: -1, allowDestructive: true})
		if res.Status != "failed" {
			t.Fatalf("status = %q (%s), want failed: a failed retry is a failed write", res.Status, res.Note)
		}
		after, _ := os.ReadFile(n.path)
		pending := baselineState
		pending.PendingSourceHash, pending.PendingRemoteHash = srcHash, sha256hex(desiredHTML)
		if string(after) != replaceOrInsertStateComment(string(before), pending) {
			t.Fatal("a failed retry must preserve the baseline and region, with only the pending intent added")
		}
	})

	// The one retry failure that IS success: the live body already equals what
	// we wanted to write, so there is nothing left to land.
	//
	// This case is only reachable when the desired body EQUALS the recorded
	// baseline, because the retry arm requires sha(liveHTML) == RemoteHash and
	// this arm requires sha(liveHTML) == sha(desiredHTML). Serving a desired
	// body that differs from the baseline would take the second switch case
	// directly and never run a retry at all, which is what the neighbouring
	// "412 then GET desired" subtest already covers.
	t.Run("412 then retry fails but remote already holds desired -> converged", func(t *testing.T) {
		fastRetryBackoff(t)
		outDir := t.TempDir()
		n := newVaultNote(t, outDir)

		liveVer := 11
		var patchCount int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch {
				patchCount++
				if patchCount == 1 {
					http.Error(w, "precondition failed", http.StatusPreconditionFailed)
					return
				}
				// The retry fails, but the remote already holds our content.
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			if r.Method == http.MethodGet {
				w.Header().Set("Last-Modified-Version", fmt.Sprintf("%d", liveVer))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(noteBody(liveVer, baselineHTML)))
				return
			}
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		// desired == baseline, so the retry arm is entered AND its hashes match.
		res := patchWithConflict(newClient(srv), outDir, n, srcHash, baselineHTML, n.state.NoteVersion, &rootFlags{maxChanges: -1, allowDestructive: true})
		if patchCount < 2 {
			t.Fatalf("PATCH attempts = %d, want a retry: this subtest must exercise the post-retry arm", patchCount)
		}
		if res.Status != "converged" {
			t.Fatalf("status = %q (%s), want converged", res.Status, res.Note)
		}
		after, _ := parseStateComment(readNote(t, n.path))
		if after.RemoteHash != sha256hex(baselineHTML) {
			t.Errorf("RemoteHash = %q, want the live body's hash", after.RemoteHash)
		}
		if after.SourceHash != srcHash {
			t.Errorf("SourceHash = %q, want %q", after.SourceHash, srcHash)
		}
	})

	t.Run("412 then GET diverged -> conflict, artifact, private dir, naming", func(t *testing.T) {
		outDir := t.TempDir()
		n := newVaultNote(t, outDir)
		before, _ := os.ReadFile(n.path)

		liveVer := 8
		liveHTML := "<div>completely unrelated remote edit</div>"
		var sawPatch bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch {
				sawPatch = true
				http.Error(w, "precondition failed", http.StatusPreconditionFailed)
				return
			}
			if r.Method == http.MethodGet {
				w.Header().Set("Last-Modified-Version", fmt.Sprintf("%d", liveVer))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(noteBody(liveVer, liveHTML)))
				return
			}
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		res := patchWithConflict(newClient(srv), outDir, n, srcHash, desiredHTML, n.state.NoteVersion, &rootFlags{maxChanges: -1, allowDestructive: true})
		if !sawPatch {
			t.Fatal("expected initial PATCH")
		}
		if res.Status != "conflict" {
			t.Fatalf("status = %q (%s), want conflict", res.Status, res.Note)
		}
		if !strings.Contains(res.Note, "vault resolve") {
			t.Errorf("conflict Note %q should name vault resolve", res.Note)
		}

		// The confirmed rejection clears intent without changing the baseline or text.
		after, _ := os.ReadFile(n.path)
		if !bytes.Equal(before, after) {
			t.Fatalf("conflict must not rewrite vault state")
		}

		// Artifact under vaultConflictsDir, containing live HTML, mode 0700/0600.
		confDir := filepath.Join(outDir, vaultConflictsDir)
		fi, err := os.Stat(confDir)
		if err != nil {
			t.Fatalf("conflict dir missing: %v", err)
		}
		if got := fi.Mode().Perm(); got != 0o700 {
			t.Errorf("conflict dir mode = %04o, want 0700", got)
		}
		entries, err := os.ReadDir(confDir)
		if err != nil || len(entries) != 1 {
			t.Fatalf("conflict dir entries = %v (err %v), want 1", entries, err)
		}
		artifactPath := filepath.Join(confDir, entries[0].Name())
		art, _ := os.ReadFile(artifactPath)
		if !strings.Contains(string(art), liveHTML) {
			t.Errorf("artifact missing live HTML %q:\n%s", liveHTML, string(art))
		}
		if afi, _ := os.Stat(artifactPath); afi != nil && afi.Mode().Perm() != 0o600 {
			t.Errorf("artifact mode = %04o, want 0600", afi.Mode().Perm())
		}
	})

	t.Run("412 then GET desired -> converged", func(t *testing.T) {
		outDir := t.TempDir()
		n := newVaultNote(t, outDir)

		liveVer := 9
		// Another device already wrote desiredHTML; server returns it verbatim.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPatch {
				http.Error(w, "precondition failed", http.StatusPreconditionFailed)
				return
			}
			if r.Method == http.MethodGet {
				w.Header().Set("Last-Modified-Version", fmt.Sprintf("%d", liveVer))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(noteBody(liveVer, desiredHTML)))
				return
			}
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		res := patchWithConflict(newClient(srv), outDir, n, srcHash, desiredHTML, n.state.NoteVersion, &rootFlags{maxChanges: -1, allowDestructive: true})
		// Read the production code and assert what it actually does: the
		// second switch arm hashes desiredHTML vs liveHTML, so an already-
		// applied remote converges by fast-forwarding the baseline without a
		// second PATCH. It must never report updated or conflict.
		if res.Status != "converged" {
			t.Fatalf("already-applied status = %q (%s), want converged", res.Status, res.Note)
		}
		if _, err := os.Stat(filepath.Join(outDir, vaultConflictsDir)); !os.IsNotExist(err) {
			t.Fatalf("converged must not create conflict dir: %v", err)
		}
		after, _ := parseStateComment(readNote(t, n.path))
		if after.NoteVersion != liveVer {
			t.Errorf("state NoteVersion = %d, want %d", after.NoteVersion, liveVer)
		}
		if after.SourceHash != srcHash {
			t.Errorf("SourceHash = %q, want %q", after.SourceHash, srcHash)
		}
		if after.RemoteHash != sha256hex(desiredHTML) {
			t.Errorf("RemoteHash mismatch after converged")
		}
	})
}

// Zotero answers any reuse of a write token with 412, whether or not the object
// it created still exists. Re-creating a deleted note must therefore mint a new
// token (bound to the deleted note's key), while a retry of the same re-create
// still replays the token it used before.
func TestCreateChildNoteRecreateAfterDeleteUsesANewToken(t *testing.T) {
	const parentKey = "PARENTK3"
	const noteHTML = "<h1>Obsidian notes — cite</h1><p><em>Managed from the vault by zotio. Edit in Obsidian.</em></p><p>body</p>"
	used := map[string]bool{}
	var tokens []string
	nextKey := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/items":
			token := r.Header.Get("Zotero-Write-Token")
			tokens = append(tokens, token)
			if used[token] {
				http.Error(w, "write token already submitted", http.StatusPreconditionFailed)
				return
			}
			used[token] = true
			nextKey++
			_, _ = fmt.Fprintf(w, `{"success":{"0":"NOTEKEY%d"}}`, nextKey)
		case r.Method == http.MethodGet:
			// Every earlier note has been deleted: nothing live matches.
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c := client.New(&config.Config{BaseURL: srv.URL}, time.Second, 0)
	c.NoCache = true

	first, err := createChildNote(c, parentKey, noteHTML, "", nil)
	if err != nil || first.Key != "NOTEKEY1" {
		t.Fatalf("first create = %+v, %v", first, err)
	}
	// The note is deleted in Zotero; vault resolve --recreate names its key.
	recreated, err := createChildNote(c, parentKey, noteHTML, "NOTEKEY1", nil)
	if err != nil || recreated.Key != "NOTEKEY2" {
		t.Fatalf("re-create after delete = %+v, %v; want a fresh create under a new token", recreated, err)
	}
	if tokens[0] == tokens[1] {
		t.Fatalf("re-create reused the original write token %q", tokens[0])
	}
	// A retry of that same re-create replays its token and is refused, not
	// duplicated, with an accurate account of why.
	_, err = createChildNote(c, parentKey, noteHTML, "NOTEKEY1", nil)
	var conflict *childNoteCreateConflict
	if !errors.As(err, &conflict) {
		t.Fatalf("replayed re-create error = %v, want a committed-create conflict", err)
	}
	if strings.Contains(err.Error(), "may have committed") || !strings.Contains(err.Error(), "accepted earlier") {
		t.Fatalf("conflict message %q must say an identical create was accepted earlier, not that it may have committed", err)
	}
	if nextKey != 2 {
		t.Fatalf("created %d notes, want exactly 2", nextKey)
	}
}

// A conflict solved by hand, or by a pull, leaves no record behind. The records
// of the other note and of the same note key in another library stay.
func TestVaultPushAndPullRemoveSolvedConflictRecords(t *testing.T) {
	for name, tc := range map[string]struct {
		newCmd func(*rootFlags) *cobra.Command
		region string
		base   string
	}{
		"push converges": {newVaultPushCmd, "remote text", "base"},
		"pull converges": {newVaultPullCmd, "remote text", "base"},
		"pull writes":    {newVaultPullCmd, "local text", "local text"},
	} {
		t.Run(name, func(t *testing.T) {
			outDir, files := resolveFixture(t, "smith2024")
			body := strings.Replace(files["a.md"], "\nlocal text\n", "\n"+tc.region+"\n", 1)
			body = strings.Replace(body, sha256hex("base"), sha256hex(tc.base), 1)
			writeFile(t, filepath.Join(outDir, "a.md"), body)
			set, err := loadVaultNoteSet(outDir)
			if err != nil || len(set.notes) != 2 {
				t.Fatalf("load notes = %d, %v", len(set.notes), err)
			}
			// The run itself writes a version 7 record for b.md.
			record := func(n *pushNote) string {
				path, err := writeConflictArtifact(outDir, n, 6, "<p>remote</p>")
				if err != nil {
					t.Fatalf("write conflict record: %v", err)
				}
				return path
			}
			solved, other := record(set.notes[0]), record(set.notes[1])
			group := *set.notes[0]
			group.runLibrary = "groups/5"
			groupRecord := record(&group)

			cmd := tc.newCmd(&rootFlags{yes: true, maxChanges: -1})
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetArgs([]string{"--vault", outDir})
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&bytes.Buffer{})
			// b.md stays in conflict, so the run itself may report failure.
			runErr := cmd.Execute()

			if _, err := os.Stat(solved); !os.IsNotExist(err) {
				t.Errorf("solved record still listed (run: %v)\n%s", runErr, out.String())
			}
			for _, path := range []string{other, groupRecord} {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("record of another note or library removed: %v", err)
				}
			}
		})
	}
}

// A copied note file binds the same child note, so its records share a name
// prefix. Cleaning up after one file keeps the open record of the other.
func TestConflictCleanupKeepsTheRecordOfACopiedNote(t *testing.T) {
	outDir, files := resolveFixture(t, "smith2024")
	writeFile(t, filepath.Join(outDir, "a copy.md"), files["a.md"])
	set, err := loadVaultNoteSet(outDir)
	if err != nil {
		t.Fatal(err)
	}
	byFile := map[string]*pushNote{}
	for _, n := range set.notes {
		byFile[filepath.Base(n.path)] = n
	}
	byFile["a.md"].region = "- Vault note: [[a copy]]"
	open, err := writeConflictArtifact(outDir, byFile["a.md"], 7, "<p>remote</p>")
	if err != nil {
		t.Fatal(err)
	}
	copyRecord, err := writeConflictArtifact(outDir, byFile["a copy.md"], 7, "<p>remote</p>")
	if err != nil {
		t.Fatal(err)
	}
	removeConflictArtifacts(outDir, byFile["a copy.md"])
	if _, err := os.Stat(copyRecord); !os.IsNotExist(err) {
		t.Fatalf("cleanup left the copy's conflict record: %v", err)
	}
	if _, err := os.Stat(open); err != nil {
		t.Fatalf("cleanup of the copy removed the record of a.md: %v", err)
	}
	removeConflictArtifacts(outDir, byFile["a.md"])
	if _, err := os.Stat(open); !os.IsNotExist(err) {
		t.Fatalf("a.md's own cleanup left its record: %v", err)
	}
}

// A record stays findable after the note got a new citation key or, through
// --recreate, a new child note.
func TestConflictCleanupFollowsRenamedAndRecreatedNotes(t *testing.T) {
	outDir := t.TempDir()
	n := &pushNote{path: filepath.Join(outDir, "a.md"), citekey: "old2024", itemKey: "ITEMAAAA", runLibrary: "users/42"}
	n.state.NoteKey = "NTKEYAAA"
	other := *n
	other.state.NoteKey = "NTKEYBBB"
	other.citekey = "work--NTKEYAAA--users-42--remote-v7"
	var paths []string
	for _, note := range []*pushNote{n, &other} {
		path, err := writeConflictArtifact(outDir, note, 7, "<p>remote</p>")
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	n.citekey, n.state.NoteKey = "new2024", "NTKEYCCC"
	removeConflictArtifacts(outDir, n, "NTKEYAAA")
	if _, err := os.Stat(paths[0]); !os.IsNotExist(err) {
		t.Errorf("record of the replaced child note stayed: %v", err)
	}
	if _, err := os.Stat(paths[1]); err != nil {
		t.Errorf("record of another child note removed: %v", err)
	}
}

// The report counts notes, so a stop must be named beside the counts.
func TestVaultReportKeepsTheInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	failed := pushResult{File: "b.md", Status: "failed"}
	for want, results := range map[int][]pushResult{
		exitInterrupted: {failed},
		13:              {{File: "a.md", Status: "updated"}, failed},
	} {
		flags := &rootFlags{asJSON: true, maxChanges: -1}
		cmd := newVaultPushCmd(flags)
		cmd.SetContext(ctx)
		cmd.SetOut(io.Discard)
		err := printVaultWriteReport(cmd, results, "vault", flags, false, "Pushed", "Would push")
		if got := ExitCode(interruptedErr(ctx, err)); got != want {
			t.Errorf("%v: exit = %d (%v), want %d", results, got, err, want)
		}
	}
}
