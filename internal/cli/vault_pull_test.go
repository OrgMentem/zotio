// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/config"
)

// TestRenderPullRoundTripPreservesTextSafely pins the renderer's contract:
// source text remains readable after a pull, while text that looks like HTML
// remains inert in the resulting Markdown.
func TestRenderPullRoundTripPreservesTextSafely(t *testing.T) {
	cases := []struct {
		md   string
		want string
	}{
		{
			md:   "First line one\nline two\n\nSecond **bold** [[wiki]] <x> & y",
			want: "First line one\nline two\n\nSecond **bold** [[wiki]] &lt;x> & y",
		},
		{md: "single paragraph", want: "single paragraph"},
		{md: "a & b < c > d \"quoted\" 'apos'", want: "a & b < c > d \"quoted\" 'apos'"},
		{md: "- not a list, just text\n- still text\n\n| table | row |", want: "- not a list, just text\n- still text\n\n| table | row |"},
	}
	for _, tc := range cases {
		got := pulledMarkdown(t, markdownToNoteHTML("smith2024", tc.md))
		if got != tc.want {
			t.Errorf("round-trip mismatch:\n in   %q\n got  %q\n want %q", tc.md, got, tc.want)
		}
	}
}

func TestVaultPullPushEntityRoundTripIsIdempotent(t *testing.T) {
	original := "<h1>Obsidian notes — paper</h1><p><em>Managed from the vault by zotio. Edit in Obsidian.</em></p>" +
		"<p>A &amp; B</p><p>x &lt; y &gt; z</p><p>literal &amp;amp;</p>"
	pulled := pulledMarkdown(t, original)
	wantPulled := "A & B\n\nx < y > z\n\nliteral &amp;amp;"
	if pulled != wantPulled {
		t.Fatalf("pulled Markdown = %q, want %q", pulled, wantPulled)
	}

	pushed := markdownToNoteHTML("paper", pulled)
	if pushed != original {
		t.Fatalf("pushed HTML = %q, want original %q", pushed, original)
	}
	if pulledAgain := pulledMarkdown(t, pushed); pulledAgain != pulled {
		t.Fatalf("second pull = %q, want %q", pulledAgain, pulled)
	}
}

func TestHTMLNoteToMarkdownEscapesDecodedRemoteMarkup(t *testing.T) {
	noteHTML := "<h1>Obsidian notes — paper</h1>" +
		"<p>&lt;script&gt;alert(1)&lt;/script&gt;</p>" +
		"<p>&lt;img src=x onerror=alert(1)&gt;</p>" +
		"<p>&amp;lt;iframe src=evil&amp;gt;</p>"

	got := pulledMarkdown(t, noteHTML)
	want := "&lt;script>alert(1)&lt;/script>\n\n" +
		"&lt;img src=x onerror=alert(1)>\n\n" +
		"&amp;lt;iframe src=evil&amp;gt;"
	if got != want {
		t.Fatalf("htmlNoteToMarkdown() = %q, want %q", got, want)
	}
	if strings.Contains(got, "<") {
		t.Fatalf("htmlNoteToMarkdown emitted raw markup: %q", got)
	}
}

// Markdown does not decode entities in code, so code must survive push and pull
// as typed, and Zotero must show it as typed.
func TestPushPullKeepsCodeAsTyped(t *testing.T) {
	for _, md := range []string{
		"use `vector<int>` and ``a ` <b>`` here",
		"```cpp\nif (a <b && c) x = \"&copy;\";\n\ny <z\n```\n\nprose &lt;i>",
		"~~~\n<p>\n~~~",
		"- **a** (b): `<c>`, then `d <e`\n\n```\n  ``x``\n<f\n```",
		"typed `&lt;` and\n\n```\n&amp;lt;\n```",
	} {
		got, err := htmlNoteToMarkdown(markdownToNoteHTML("k", md))
		if err != nil || got != md {
			t.Errorf("round trip:\n in  %q\n got %q (%v)", md, got, err)
		}
	}
	if pushed := markdownToNoteHTML("k", "`&lt;`"); !strings.Contains(pushed, "`&amp;lt;`") {
		t.Errorf("a typed entity in code must reach Zotero as typed: %q", pushed)
	}
	// Code the Zotero editor formatted.
	got, err := htmlNoteToMarkdown("<h1>Obsidian notes — k</h1><p><code>vector&lt;int&gt;</code></p><pre>x &lt;y\n</pre>")
	if want := "`vector<int>`\n\n```\nx <y\n```"; err != nil || got != want {
		t.Errorf("editor code = %q (%v), want %q", got, err, want)
	}
}

// No arrangement of backticks or fences may leave remote markup outside code.
func TestHTMLNoteToMarkdownNeverExposesMarkupOutsideCode(t *testing.T) {
	for _, md := range []string{
		"a ` <img>",
		"a ` b\nc `<img>` d",
		"\\`<img>`",
		"```\n<img>",
		"````\n```\n<img>",
		"- a\n\n  ```\n  x\n\n```\n<img>\n```",
		"  ```\nx\n```\n<img>\n```",
		"- ```\n```\n<img>\n```",
		"- a\n\n    ```\n  ```\n<img>\n```",
		"- a\n\n  ```\n    ```\n<img>\n```",
		"$$\n```\n$$\n<img>\n```",
		"x\r```\r<img>",
		"$`$ <img> `",
		"%%`%% <img> `",
		"[a](`) <img> `",
		"[a](\n`) <img> `",
		"[[a`]] <img> `",
		"| a ` | ` <img> ` |",
		"a `\n\u2003\nb ` <img> `",
		"a `\n\u3000\nb ` <img> `",
		"```\n```\u2003\n```\n<img>\n```",
		"```\n  ```\n<img>\n```",
		"[`]: /u\n\n[foo][`] `b` <img> `",
		"[^`]: d\n\n[^`] `b` <img> `",
		"https://a.b/` `b` <img> `",
		"www.a.b` `b` <img> `",
		"WWW.a`b` <img> `",
		"$$ $ $$ $\n` $ ` $ `\n` <img> `",
		"a@b.c` `b` <img> `",
		"[a]:\n```\n<img>\n```",
		"[^1]: \n~~~\n<img>\n~~~",
	} {
		escaped := html.EscapeString(md)
		got, err := htmlNoteToMarkdown("<h1>Obsidian notes — k</h1><p>" + escaped + "</p>")
		if err != nil || strings.Contains(got, "<img") {
			t.Errorf("live markup from %q: %q (%v)", md, got, err)
		}
	}
}

func TestIsManagedNoteHTML(t *testing.T) {
	if !isManagedNoteHTML(markdownToNoteHTML("k", "hi")) {
		t.Errorf("our own rendered note should be recognized as managed")
	}
	if isManagedNoteHTML("<p>some unrelated Zotero note</p>") {
		t.Errorf("foreign note must not be treated as managed")
	}
}

func TestReplaceNotesRegion(t *testing.T) {
	body := "head\n## Notes\n" + vaultNotesBegin + "\nold\n" + vaultNotesEnd + "\ntail\n"
	got, ok := replaceNotesRegion(body, "new\nlines")
	if !ok {
		t.Fatalf("markers not found")
	}
	region, _ := extractNotesRegion(got)
	if region != "new\nlines" {
		t.Errorf("region = %q, want 'new\\nlines'", region)
	}
	if !strings.Contains(got, "head") || !strings.Contains(got, "tail") || strings.Contains(got, "old") {
		t.Errorf("surrounding content not preserved / old not replaced:\n%s", got)
	}
	if _, ok := replaceNotesRegion("no markers", "x"); ok {
		t.Errorf("missing markers should report not-found")
	}
}

func TestApplyPulledRegion(t *testing.T) {
	p := filepath.Join(t.TempDir(), "n.md")
	writeFile(t, p, "---\nzotero_key: K1\n---\n\n## Notes\n"+vaultNotesBegin+"\nold local\n"+vaultNotesEnd+"\n")
	st := pushState{Schema: 1, NoteKey: "N1", NoteVersion: 7, SourceHash: "s", RemoteHash: "r", Renderer: vaultRenderer}

	if err := applyPulledRegion(p, "new pulled\ncontent", sha256hex("old local"), st); err != nil {
		t.Fatalf("applyPulledRegion: %v", err)
	}
	s := readNote(t, p)
	region, ok := extractNotesRegion(s)
	if !ok || region != "new pulled\ncontent" {
		t.Errorf("region = (%q,%v)", region, ok)
	}
	if got, err := parseStateComment(s); err != nil || got != st {
		t.Errorf("state not written in same pass: %+v (err=%v)", got, err)
	}
	if strings.Contains(s, "old local") {
		t.Errorf("old region not replaced:\n%s", s)
	}
}

func TestVaultPullDryRunConflictDoesNotWriteArtifact(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"version":2,"data":{"itemType":"note","parentItem":"ITEMKEY2","note":"<p>remote changed</p>"}}`))
	}))
	t.Cleanup(srv.Close)
	c := client.New(&config.Config{BaseURL: srv.URL}, time.Second, 0)
	c.NoCache = true

	outDir := t.TempDir()
	note := &pushNote{
		path:      filepath.Join(outDir, "cite.md"),
		citekey:   "cite",
		itemKey:   "ITEMKEY2",
		hasRegion: true,
		region:    "local changed",
		state: pushState{
			NoteKey:    "ABCD2345",
			SourceHash: sha256hex("baseline"),
		},
	}
	result := pullOne(c, outDir, "", note, &rootFlags{dryRun: true, maxChanges: -1, allowDestructive: true}, true)
	if result.Status != "would_conflict" {
		t.Fatalf("dry-run conflict status = %q (%s), want would_conflict", result.Status, result.Note)
	}
	if _, err := os.Stat(filepath.Join(outDir, vaultConflictsDir)); !os.IsNotExist(err) {
		t.Fatalf("dry-run created conflict artifact directory: %v", err)
	}
}

// TestVaultPullPreviewsWithoutWriting proves pull's default gate: neither a
// bare invocation nor --agent applies a write. The fixture note is a clean
// fast-forward candidate (local region unchanged, remote note moved), so
// pullOne's non-preview branch would call applyPulledRegion and rewrite the
// vault file. The preview path must never reach that write: no Zotero write
// request, and the note file is left byte-for-byte unchanged.
func TestVaultPullPreviewsWithoutWriting(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags rootFlags
	}{
		{name: "bare", flags: rootFlags{asJSON: true, maxChanges: -1, allowDestructive: true}},
		{name: "agent", flags: rootFlags{asJSON: true, agent: true, maxChanges: -1, allowDestructive: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			region := "original local notes"
			remoteHTML := markdownToNoteHTML("cite1", "remote updated notes")
			respBody, err := json.Marshal(map[string]any{
				"version": 6,
				"data":    map[string]string{"itemType": "note", "parentItem": "K1", "note": remoteHTML},
			})
			if err != nil {
				t.Fatalf("marshal fixture response: %v", err)
			}
			writeFixture := func(t *testing.T, outDir string) (string, []byte) {
				t.Helper()
				state := pushState{
					Schema:      noteStateSchema,
					NoteKey:     "NTKEYAB2",
					NoteVersion: 5,
					SourceHash:  sha256hex(region),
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
			runVaultPreviewWithoutWriting(t, "pull", tc.name, tc.flags, newVaultPullCmd,
				map[string][]byte{"/users/0/items/NTKEYAB2": respBody}, writeFixture, "would_pull")
		})
	}
}

// pulledMarkdown converts note HTML that the converter must accept.
func pulledMarkdown(t *testing.T, noteHTML string) string {
	t.Helper()
	md, err := htmlNoteToMarkdown(zoteroCleaned(noteHTML))
	if err != nil {
		t.Fatalf("htmlNoteToMarkdown(%q): %v", noteHTML, err)
	}
	return md
}

func TestVaultPullKeepsQuotesCalloutsAndAmpersands(t *testing.T) {
	const md = "> [!note] R & D\n> a > b && c < d\n\nR&D"
	if got := pulledMarkdown(t, markdownToNoteHTML("k", md)); got != md {
		t.Fatalf("round trip = %q, want %q", got, md)
	}
}

func TestVaultPullKeepsParagraphsThatLookLikeTheHeader(t *testing.T) {
	const md = "Managed from the vault team meeting\n\nObsidian notes — are great\n\nrest"
	if got := pulledMarkdown(t, markdownToNoteHTML("k", md)); got != md {
		t.Fatalf("round trip = %q, want %q", got, md)
	}
}

// editorSavedNote has the shape zotero/note-editor serializes
// (src/core/schema/transformer.js, buildToHTML): a schema-version wrapper,
// newlines around blocks, and single-paragraph list items unwrapped.
func editorSavedNote(body string) string {
	return "<div data-schema-version=\"9\"><h1>Obsidian notes — " + vaultRecoveryCite + "</h1>\n" +
		"<p><em>Managed from the vault by zotio. Edit in Obsidian.</em></p>\n" + body + "\n</div>"
}

func pullRecovery(t *testing.T, remoteHTML string) (pushResult, *pushNote) {
	t.Helper()
	n := vaultRecoveryFixture(t, "original", vaultRecoveryBaseline("original"))
	c := vaultRecoveryClient(t, &vaultRecoveryRemote{version: 8, html: remoteHTML})
	res := pullOne(c, filepath.Dir(n.path), "", n, &rootFlags{maxChanges: -1}, false)
	return res, vaultRecoveryParse(t, n.path)
}

func TestVaultPullReadsEditorSavedNote(t *testing.T) {
	res, after := pullRecovery(t, editorSavedNote(
		"<p>Intro <strong>bold</strong> and <em>it </em><a href=\"https://example.org/a\" rel=\"noopener noreferrer nofollow\">link</a></p>\n"+
			"<ul>\n<li>\none\n</li>\n<li>\ntwo\n<ol>\n<li>\nsub\n</li>\n</ol>\n</li>\n</ul>\n"+
			"<p></p>\n<blockquote>\n<p>quoted</p>\n</blockquote>\n<pre>x := 1\ny := 2</pre>\n"+
			"<p>two \u00a0 spaces <code>a*b</code> <span style=\"text-decoration: line-through\">gone</span></p>"))
	want := "Intro **bold** and *it* [link](https://example.org/a)\n\n- one\n- two\n  1. sub\n\n\n> quoted\n\n```\nx := 1\ny := 2\n```\n\ntwo   spaces `a*b` ~~gone~~"
	if res.Status != "pulled" || after.region != want {
		t.Fatalf("pull = %+v\nregion %q\nwant   %q", res, after.region, want)
	}
}

func TestVaultPullRefusesContentMarkdownCannotCarry(t *testing.T) {
	for name, body := range map[string]string{
		"align":    "<p style=\"text-align: center\">c</p>",
		"indent":   "<ul>\n<li data-indent=\"1\">\ni\n</li>\n</ul>",
		"dir":      "<h2 dir=\"rtl\">h</h2>",
		"table":    "<table>\n<tbody>\n<tr>\n<td>\n<p>cell</p>\n</td>\n</tr>\n</tbody>\n</table>",
		"image":    "<p><img data-attachment-key=\"ABCD2345\"></p>",
		"citation": "<p><span class=\"citation\" data-citation=\"x\">(<span class=\"citation-item\">A, 2020</span>)</span></p>",
		"color":    "<p><span style=\"color: #ff0000\">red</span></p>",
		"depth":    strings.Repeat("<blockquote>", 200) + "x" + strings.Repeat("</blockquote>", 200),
		"script":   "<p><a href=\"javascript:alert(1)\">x</a></p>",
	} {
		t.Run(name, func(t *testing.T) {
			res, after := pullRecovery(t, editorSavedNote(body))
			if res.Status != "skipped" || !strings.Contains(res.Note, "cannot carry") || after.region != "original" {
				t.Fatalf("pull = %+v, region %q; want a refusal that keeps the region", res, after.region)
			}
		})
	}
}

func TestVaultPullIgnoresMetadataOnlyVersionChange(t *testing.T) {
	n := vaultRecoveryFixture(t, "local edit", vaultRecoveryBaseline("original"))
	z := &vaultRecoveryRemote{version: 8, html: markdownToNoteHTML(vaultRecoveryCite, "original")}
	c := vaultRecoveryClient(t, z)
	res := pullOne(c, filepath.Dir(n.path), "", n, &rootFlags{maxChanges: -1}, false)
	after := vaultRecoveryParse(t, n.path)
	if res.Status != "converged" || after.region != "local edit" || after.state.NoteVersion != 8 || after.state.SourceHash != sha256hex("original") {
		t.Fatalf("pull = %+v, note = %+v; want only the version advanced", res, after)
	}
}
