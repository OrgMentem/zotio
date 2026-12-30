// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/config"
)

const formattedHeader = "<h1>Obsidian notes — k</h1><p><em>" + vaultNoteOwnerLine + "</em></p>"

func formattedBody(md string) string {
	n := pushNote{citekey: "k", region: md, renderer: vaultMarkdownRenderer}
	return strings.TrimPrefix(n.render(), formattedHeader)
}

func formattedPull(t *testing.T, body string) string {
	t.Helper()
	md, err := formattedNoteToMarkdown(zoteroCleaned(formattedHeader + body))
	if err != nil {
		t.Fatalf("formattedNoteToMarkdown(%q): %v", body, err)
	}
	return md
}

// Every construct of the subset survives in both directions, and text that only
// Obsidian knows comes back byte for byte.
func TestVaultMarkdownRendererRoundTrip(t *testing.T) {
	for name, tc := range map[string]struct{ md, html string }{
		"bold and emphasis": {"**a** b *c* ***d***", "<p><strong>a</strong> b <em>c</em> <strong><em>d</em></strong></p>"},
		"line break":        {"a\nb\n\nc", "<p>a<br>b</p><p>c</p>"},
		"bullets":           {"- a\n- b\n  1. c\n  2. d", "<ul><li>a</li><li>b<ol><li>c</li><li>d</li></ol></li></ul>"},
		"numbers":           {"3. a\n4. b", `<ol start="3"><li>a</li><li>b</li></ol>`},
		"two lists":         {"- a\n\n* b", "<ul><li>a</li></ul><ul><li>b</li></ul>"},
		"item blocks":       {"- a\n\n  b\n- c", "<ul><li><p>a</p><p>b</p></li><li>c</li></ul>"},
		"quote":             {"> a\n>\n> - b", "<blockquote><p>a</p><ul><li>b</li></ul></blockquote>"},
		"code span":         {"`a*b* <i>`", "<p><code>a*b* &lt;i&gt;</code></p>"},
		"code block":        {"```\nx  <y\n\n\t*z*\n```", "<pre>x  &lt;y\n\n\t*z*</pre>"},
		"link":              {`[a *b*](https://e.org/x_y "t")`, `<p><a href="https://e.org/x_y" title="t">a <em>b</em></a></p>`},
		"zotero link":       {"[p](zotero://select/library/items/ABCD2345)", `<p><a href="zotero://select/library/items/ABCD2345">p</a></p>`},
		"bare address":      {"see https://e.org/_a_/b.", `<p>see <a href="https://e.org/_a_/b">https://e.org/_a_/b</a>.</p>`},
		"spaces":            {"a >  b", "<p>a &gt; \u00a0b</p>"},
		"price":             {"$5 or $6", "<p>$5 or $6</p>"},

		"address parens":    {"[x](https://e.org/f(a)) [y](https://e.org/\\(b%28)", `<p><a href="https://e.org/f(a)">x</a> <a href="https://e.org/(b%28">y</a></p>`},
		"nested code":       {"> - **a** `<b> &lt;`\n>\n>   ```\n>   <i> &amp;\n>   ```", "<blockquote><ul><li><strong>a</strong> <code>&lt;b&gt; &amp;lt;</code><pre>&lt;i&gt; &amp;amp;</pre></li></ul></blockquote>"},
		"code spaces":       {"`  x\u00a0` and `  y  `", "<p><code>\u00a0\u00a0x\u00a0\u2063</code> and <code>\u00a0y\u00a0</code></p>"},
		"code blank end":    {"```\n\nx  \n\n```", "<pre>\nx  \n</pre>"},
		"quoted code":       {"> ```\n> x > \n>\n>   \n> ```", "<blockquote><pre>x &gt; \n\n  </pre></blockquote>"},
		"item code spaces":  {"- a\n\n  ```\n     \n  x  \n  ```", "<ul><li>a<pre>   \nx  </pre></li></ul>"},
		"nested code tabs":  {"- a\n\n  ```\n  \tx\n  ```", "<ul><li>a<pre>\tx</pre></li></ul>"},
		"indented marker":   {"```text\n    ```\n*literal*\n```", "<p>```text<br>\u00a0\u00a0\u00a0\u00a0```<br>*literal*<br>```</p>"},
		"HTML then marker":  {"```text\n<b>  \n    ```\n\ny \n```", "<p>```text<br>&lt;b&gt;\u00a0\u00a0<br>\u00a0\u00a0\u00a0\u00a0```<br><br>y\u00a0<br>```</p>"},
		"math lines":        {"$$\na&lt;b  \n- *c*\n$$", "<p>$$<br>a&lt;b\u00a0\u00a0<br>- *c*<br>$$</p>"},
		"indented end":      {"```text\na\n   ```\n*b*", "<p>```text<br>a<br>\u00a0\u00a0\u00a0```<br><em>b</em></p>"},
		"item fence marker": {"- a\n\n  ~~~text\n      ~~~\n  *b*\n  ~~~", "<ul><li><p>a</p><p>~~~text<br>\u00a0\u00a0\u00a0\u00a0~~~<br>*b*<br>~~~</p></li></ul>"},
		"fence spaces":      {"**a**\n```text\nkeep  \n <b>&lt; \n```", "<p><strong>a</strong><br>```text<br>keep\u00a0\u00a0<br>\u00a0&lt;b&gt;&amp;lt;\u00a0<br>```</p>"},
		"nine digits":       {"100000000. a\n100000001. b", `<ol start="100000000"><li>a</li><li>b</li></ol>`},
		"last number":       {"999999999. a\n999999999. b", `<ol start="999999999"><li>a</li><li>b</li></ol>`},
		"entities":          {"&lt;b> &amp;lt; &copy a & b", "<p>&lt;b&gt; &amp;lt; &amp;copy a &amp; b</p>"},
		"entity after &":    {"&&lt;b>", "<p>&amp;&lt;b&gt;</p>"},

		"wikilink":         {"[[a _b_ c|*d*]] and ![[e_f_]]", "<p>[[a _b_ c|*d*]] and ![[e_f_]]</p>"},
		"vault link":       {"[a](notes/b_c_.md)", "<p>[a](notes/b_c_.md)</p>"},
		"image":            {"![a](https://e.org/_x_.png)", "<p>![a](https://e.org/_x_.png)</p>"},
		"reference link":   {"[a][b]\n\n[b]: https://e.org", `<p>[a][b]</p><p>[b]: <a href="https://e.org">https://e.org</a></p>`},
		"heading":          {"- a\n\n## b", "<ul><li>a</li></ul><p>## b</p>"},
		"text and heading": {"a\n## b\nc", "<p>a<br>## b<br>c</p>"},
		"rule":             {"a\n---\nb\n\n* * *", "<p>a<br>---<br>b</p><p>* * *</p>"},
		"table":            {"| a | b |\n| --- | --- |\n| c | d |", "<p>| a | b |<br>| --- | --- |<br>| c | d |</p>"},
		"callout":          {"> [!note] a\n> b", "<blockquote><p>[!note] a<br>b</p></blockquote>"},
		"tasks":            {"- [ ] a\n- [x] b", "<ul><li>[ ] a</li><li>[x] b</li></ul>"},
		"math":             {"$a*b*c$\n\n$$\na\n- b\n$$", "<p>$a*b*c$</p><p>$$<br>a<br>- b<br>$$</p>"},
		"query block":      {"```dataview\nLIST\n\n- *a*\n```", "<p>```dataview<br>LIST<br><br>- *a*<br>```</p>"},
		"strikethrough":    {"~~a~~ ==b==", "<p>~~a~~ ==b==</p>"},
		"snake case":       {"a_b_c 2 * 3", "<p>a_b_c 2 * 3</p>"},

		"escaped emphasis": {`\*a\* \_b\_`, "<p>*a* _b_</p>"},
		"escaped code":     {"\\`a\\`", "<p>`a`</p>"},
		"escaped list":     {"\\- a\n\n1\\. b", "<p>- a</p><p>1. b</p>"},
		"escaped quote":    {`\> a`, "<p>&gt; a</p>"},
		"escaped link":     {`[a\](https://e.org/)`, `<p>[a](<a href="https://e.org/">https://e.org/</a>)</p>`},
		"escaped slash":    {`\\*a*`, `<p>\<em>a</em></p>`},
	} {
		t.Run(name, func(t *testing.T) {
			if got := formattedBody(tc.md); got != tc.html {
				t.Errorf("push %q\n got  %s\n want %s", tc.md, got, tc.html)
			}
			if got := formattedPull(t, tc.html); got != tc.md {
				t.Errorf("pull %s\n got  %q\n want %q", tc.html, got, tc.md)
			}
		})
	}
}

// Text typed in Zotero that looks like Markdown must not become formatting, and
// formatting must not be lost, when the pulled note is pushed again.
func TestVaultMarkdownPullIsFaithfulToZotero(t *testing.T) {
	for _, body := range []string{
		"<p>**a** and <strong>b</strong></p>",
		"<p>- a<br>- b</p><p>```</p><p>x</p>",
		"<p>$$ a</p><p>b $$ <em>c</em></p>",
		"<p>[a](mailto:b@e.org)</p>",
		`<p>!<a href="https://e.org">a</a></p>`,
		`<p><a href="https://e.org/a">https://e.org/a</a>b</p>`,
		`<p><a href="https://e.org/a">https://e.org/b</a></p>`,
		"<p><strong>a</strong> <strong>b</strong>c<strong>d</strong></p>",
		"<p><em>a</em><strong>b</strong> <strong>a<em>b</em></strong><em>c</em></p>",
		"<p>&lt;span title=&#34;*x*&#34;&gt;*t*&lt;/span&gt;</p>",
		"<p>[ $5 a@b.c www.e.org<code>&lt;img&gt;</code></p>",
		"<p>*a*<br>```go<br>x\u00a0\u00a0<br><br>y<br>```</p>",
		"<p><code>`</code> <code>&lt;b&gt;</code></p>",
		"<p>a\\</p><p>\\*</p><p>a\\<br>b</p>",
		"<p>$5 <em>a</em>$</p>",
		"<ul><li>$$ a<ul><li>$$ b</li></ul></li><li>$$ <em>c</em></li></ul>",
		"<ul><li>---</li><li>--</li><li><ul><li><ul><li></li></ul></li></ul></li></ul>",
		"<ul><li>a<ol start=\"3\"><li>b</li></ol></li></ul><ul><li><pre>c\n\n d</pre></li></ul>",
		"<blockquote><p>- a</p></blockquote><blockquote><p>b</p></blockquote>",
	} {
		md := formattedPull(t, body)
		if got := formattedBody(md); got != body {
			t.Errorf("Zotero %s\n pull %q\n push %s", body, md, got)
		}
	}
	for body, want := range map[string]string{
		// A block keeps its spaces and blank lines whatever its paragraph needs.
		"<p><strong>Note:</strong>x *y*<br><br>```text<br>keep\u00a0\u00a0<br><br>z<br>```</p>": "**Note**:x \\*y\\*\n\n```text\nkeep  \n\nz\n```",
		"<p>a<br><br><br>b<br><br><br><br>*c*</p>":                                              "a\n\nb\n\n\\*c\\*",
		// CommonMark cannot end bold between ":" and a letter. The text stays exact.
		"<p><strong>Note:</strong>text</p>":                                "**Note**:text",
		"<p><strong>a</strong><strong>b</strong> <strong> c </strong></p>": "**ab** **c**",
		"<h2>a <em>b</em></h2><hr><p><s>c</s></p>":                         "## a *b*\n\n---\n\n~~c~~",
	} {
		if got := formattedPull(t, body); got != want {
			t.Errorf("pull %s = %q, want %q", body, got, want)
		}
	}
}

// Tags are text as a whole, so characters in an attribute do not format.
func TestVaultMarkdownKeepsHTMLLiteral(t *testing.T) {
	const md = `<span title="*x* &lt;">*t*</span> <!-- **c** -->`
	const want = `<p>&lt;span title=&#34;*x* &amp;lt;&#34;&gt;<em>t</em>&lt;/span&gt; &lt;!-- **c** --&gt;</p>`
	if got := formattedBody(md); got != want {
		t.Errorf("push = %s, want %s", got, want)
	}
	if got := formattedBody(formattedPull(t, want)); got != want {
		t.Errorf("push after pull = %s, want %s", got, want)
	}
}

// Code comes back as it is, but never where Obsidian could pair its backticks
// in another way and run the HTML in it.
func TestVaultMarkdownPullNeverExposesHTML(t *testing.T) {
	for _, body := range []string{
		"<p>a ` &lt;img&gt;</p>",
		"<p>[`]: /u</p><p>[foo][`] `b` &lt;img&gt; `</p>",
		"<p>https://a.b/` `b` &lt;img&gt; `</p>",
		"<p>$$<br>```<br>$$<br>&lt;img&gt;<br>```</p>",
		"<p>| a | b |<br>|---|---|<br>| <code>x | &lt;img&gt;</code> |</p>",
	} {
		if md := formattedPull(t, body); strings.Contains(md, "<img") {
			t.Errorf("pull %s = %q", body, md)
		}
	}
	for body, want := range map[string]string{
		"<p>https://a.b/<code>&lt;img&gt;</code></p>": "https\\://a.b/`<img>`",
		"<p>$ [ <code>&lt;img&gt;</code> $</p>":       "\\$ \\[ `<img>` \\$",
		"<p>$$ a</p><pre>&lt;img&gt;</pre>":           "\\$\\$ a\n\n```\n<img>\n```",
		"<p>[a]:<br>```go<br>&lt;img&gt;<br>```</p>":  "\\[a]:\n```go\n<img>\n```",
	} {
		if md := formattedPull(t, body); md != want {
			t.Errorf("pull %s = %q, want %q", body, md, want)
		}
	}
	// HTML after a line that some readers take for the end: no form of the block
	// is both safe and exact.
	const unclear = "<p>```text<br>keep\u00a0\u00a0<br>\u00a0\u00a0\u00a0\u00a0```<br>&lt;img&gt;<br>```</p>"
	if md, err := formattedNoteToMarkdown(formattedHeader + unclear); !errors.Is(err, errNoteNotMarkdown) {
		t.Errorf("pull %s = %q, %v; want a refusal", unclear, md, err)
	}
	// The same for a fence without an end, when its spaces would change.
	for _, md := range []string{"```text\nkeep  \nend", "a\n~~~text\n  x\ny", "- a\n\n  ```text\n  b\n\n\n  c", "> ```text\n> keep \n> end"} {
		body := formattedBody(md)
		if got, err := formattedNoteToMarkdown(zoteroCleaned(formattedHeader + body)); !errors.Is(err, errOpenFence) {
			t.Errorf("pull %s = %q, %v; want a refusal", body, got, err)
		}
	}
	if got := formattedPull(t, "<p>```text<br>a<br>b</p><p>c</p>"); got != "\\`\\`\\`text\na\nb\n\nc" {
		t.Errorf("open fence without such spaces = %q", got)
	}
	// Its advice works.
	closed := strings.TrimSuffix(formattedBody("```text\nkeep  \nend"), "</p>") + "<br>```</p>"
	if got := formattedPull(t, closed); got != "```text\nkeep  \nend\n```" {
		t.Errorf("fence closed in Zotero = %q", got)
	}
	if _, err := formattedNoteToMarkdown(formattedHeader + "<p>%%</p><pre>%% &lt;img&gt;</pre>"); err == nil {
		t.Error("code that ends a comment was pulled")
	}
	if got := formattedPull(t, "<p>%%a%%</p><pre>&lt;b&gt;</pre>"); got != "%%a%%\n\n```\n<b>\n```" {
		t.Errorf("code after a closed comment = %q", got)
	}
}

var rendererTag = regexp.MustCompile(`</?(?:p|br|strong|em|ul|ol|li|blockquote|pre|code|a)(?: start="\d+")?(?: href="(?:https?|mailto|zotero|obsidian):[^"<>]*")?(?: title="[^"<>]*")?>`)

// Nothing but the subset is ever sent as HTML, whatever the note holds, and a
// pulled note renders to the note it came from.
func FuzzVaultMarkdownRenderer(f *testing.F) {
	for _, md := range []string{
		"<script>alert(1)</script> <b>x</b> <!-- c -->",
		"[x](javascript:alert(1)) [y](data:text/html,x) <javascript:alert(1)>",
		`[x](https://e.org/"onclick="x) [y](https://e.org "\"><img>")`,
		"[x]: javascript:alert(1)\n\n[x]",
		"&lt;img src=x&gt; &amp;lt; &copy; &#60;",
		"***a** b*c_d_ `` ` `` [[a]](b) ![x](y)",
		"- a\n\n      code\n- - b\n> c\nd\n1) e",
		"```\n<img>\n~~~\n```\n~~~x\n",
	} {
		f.Add(md)
	}
	f.Fuzz(func(t *testing.T, md string) {
		body := formattedBody(md)
		if rest := rendererTag.ReplaceAllString(body, ""); strings.ContainsAny(rest, "<>") {
			t.Fatalf("push %q sent other markup: %s", md, body)
		}
		pulled, err := formattedNoteToMarkdown(formattedHeader + body)
		if err != nil {
			t.Skip() // nested too deep, or a comment around HTML
		}
		if again := formattedBody(pulled); shownText(t, again) != shownText(t, body) {
			t.Fatalf("push %q sent %s\npulled as %q\nwhich sends %s", md, body, pulled, again)
		}
	})
}

var (
	inlineTag = regexp.MustCompile(`</?(?:strong|em|code|a)(?: [^>]*)?>`)
	blockTag  = regexp.MustCompile(`<[^>]*>`)
)

// shownText is the text of a note body, with every run of spaces as one.
func shownText(t *testing.T, body string) string {
	t.Helper()
	root, err := parseNoteHTML(blockTag.ReplaceAllString(inlineTag.ReplaceAllString(body, ""), " "))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(strings.Fields(strings.ReplaceAll(root.textContent(), "\u2063", "")), " ")
}

func vaultMarkdownNote(t *testing.T, path string) *pushNote {
	t.Helper()
	n := vaultRecoveryParse(t, path)
	n.renderer = vaultMarkdownRenderer
	return n
}

// Turning the renderer on changes no note by itself: push leaves it, and pull
// still reads the literal text as literal. The next edit switches it, and says so.
func TestVaultMarkdownRendererSwitchesOnlyAtAnEdit(t *testing.T) {
	const region = "**a**\n\n- b"
	flags := &rootFlags{maxChanges: -1}
	n := vaultRecoveryFixture(t, region, vaultRecoveryBaseline(region))
	z := &vaultRecoveryRemote{version: 7, html: markdownToNoteHTML(vaultRecoveryCite, region)}
	c := vaultRecoveryClient(t, z)
	push := func() pushResult {
		return applyTestVaultPush(c, filepath.Dir(n.path), vaultMarkdownNote(t, n.path), map[string]int{vaultRecoveryKey: z.version}, flags)
	}
	pull := func(renderer string) pushResult {
		note := vaultRecoveryParse(t, n.path)
		note.renderer = renderer
		return pullOne(c, filepath.Dir(n.path), "", note, flags, false)
	}

	if res := push(); res.Status != "unchanged" || z.patches != 0 {
		t.Fatalf("push after the config change = %+v, %d patches", res, z.patches)
	}
	z.version, z.html = 8, z.html+"<p>**c**</p>"
	if res := pull(vaultMarkdownRenderer); res.Status != "pulled" {
		t.Fatalf("pull = %+v", res)
	}
	after := vaultRecoveryParse(t, n.path)
	if after.region != region+"\n\n**c**" || after.state.Renderer != vaultRenderer {
		t.Fatalf("pulled region %q under %q; want the literal text unescaped", after.region, after.state.Renderer)
	}

	vaultRecoveryEdit(t, n.path, region+"\n\nd")
	plan := planVaultPush(c, "", vaultMarkdownNote(t, n.path), map[string]int{vaultRecoveryKey: 8}, flags)
	if plan.result.Status != "would_update" || !strings.Contains(plan.result.Note, vaultMarkdownRenderer) {
		t.Fatalf("preview = %+v; want the renderer change named", plan.result)
	}
	if res := push(); res.Status != "updated" || !strings.Contains(res.Note, vaultMarkdownRenderer) ||
		!strings.HasSuffix(z.html, "<p><strong>a</strong></p><ul><li>b</li></ul><p>d</p>") {
		t.Fatalf("push = %+v, sent %s", res, z.html)
	}

	// Turning it off again keeps reading this note as Markdown until an edit.
	z.version, z.html = z.version+1, strings.Replace(z.html, "<p>d</p>", "<p>*d*</p>", 1)
	if res := pull(""); res.Status != "pulled" {
		t.Fatalf("pull = %+v", res)
	}
	after = vaultRecoveryParse(t, n.path)
	if after.region != region+"\n\n\\*d\\*" || after.state.Renderer != vaultMarkdownRenderer {
		t.Fatalf("pulled region %q under %q; want an escaped literal", after.region, after.state.Renderer)
	}
}

// A write whose answer was lost is recovered with the renderer that made it,
// even when the config changed in between.
func TestVaultMarkdownRecoveryKeepsTheRendererOfTheWrite(t *testing.T) {
	const region = "**new** text"
	flags := &rootFlags{maxChanges: -1}
	for name, configured := range map[string]string{"same config": vaultMarkdownRenderer, "turned off": ""} {
		t.Run(name, func(t *testing.T) {
			n := vaultRecoveryFixture(t, region, vaultRecoveryBaseline("old"))
			n.renderer = vaultMarkdownRenderer
			if err := recordPendingPush(n, sha256hex(region), n.render()); err != nil {
				t.Fatal(err)
			}
			z := &vaultRecoveryRemote{version: 8, html: n.render()}
			c := vaultRecoveryClient(t, z)
			again := vaultRecoveryParse(t, n.path)
			again.renderer = configured
			res := applyTestVaultPush(c, filepath.Dir(n.path), again, map[string]int{vaultRecoveryKey: 8}, flags)
			st := vaultRecoveryParse(t, n.path).state
			if res.Status != "converged" || z.patches != 0 || st.Renderer != vaultMarkdownRenderer ||
				st.PendingRenderer != "" || st.PendingRemoteHash != "" || st.SourceHash != sha256hex(region) {
				t.Fatalf("recovery = %+v, %d patches, state %+v", res, z.patches, st)
			}
		})
	}
}

// Text that only the note's earlier renderer turns into the live body proves no
// write: the same characters are bold in the vault and literal in Zotero.
func TestVaultMarkdownNeverConvergesOnTheOldRendering(t *testing.T) {
	n := vaultRecoveryFixture(t, "**new**", vaultRecoveryBaseline("old"))
	z := &vaultRecoveryRemote{version: 8, html: markdownToNoteHTML(vaultRecoveryCite, "**new**")}
	res := applyTestVaultPush(vaultRecoveryClient(t, z), filepath.Dir(n.path), vaultMarkdownNote(t, n.path), map[string]int{vaultRecoveryKey: 8}, &rootFlags{maxChanges: -1})
	if after := vaultRecoveryParse(t, n.path); res.Status != "conflict" || z.patches != 0 || after.state.SourceHash != sha256hex("old") {
		t.Fatalf("push = %+v, %d patches, state %+v; want a conflict", res, z.patches, after.state)
	}
}

// Plain text looks the same from both renderers, so only the record says how to
// read the note. Neither a tag edit nor a recovery may change it.
func TestVaultMarkdownRecordSurvivesPlainText(t *testing.T) {
	flags := &rootFlags{maxChanges: -1}
	for name, pending := range map[string]bool{"metadata edit": false, "lost baseline": true} {
		t.Run(name, func(t *testing.T) {
			st := vaultRecoveryBaseline("plain")
			st.Renderer = vaultMarkdownRenderer
			n := vaultRecoveryFixture(t, "plain", st)
			if pending {
				vaultRecoveryEdit(t, n.path, "plain two")
				n = vaultMarkdownNote(t, n.path)
				if err := recordPendingPush(n, sha256hex("plain two"), n.render()); err != nil {
					t.Fatal(err)
				}
			}
			z := &vaultRecoveryRemote{version: 8, html: n.render()}
			c := vaultRecoveryClient(t, z)
			if res := pullOne(c, filepath.Dir(n.path), "", vaultRecoveryParse(t, n.path), flags, false); res.Status != "converged" {
				t.Fatalf("first pull = %+v", res)
			}
			z.version, z.html = 9, z.html+"<p>*literal*</p>"
			res := pullOne(c, filepath.Dir(n.path), "", vaultRecoveryParse(t, n.path), flags, false)
			if after := vaultRecoveryParse(t, n.path); res.Status != "pulled" || !strings.HasSuffix(after.region, "\n\n\\*literal\\*") || after.state.Renderer != vaultMarkdownRenderer {
				t.Fatalf("second pull = %+v, region %q under %q", res, after.region, after.state.Renderer)
			}
		})
	}
}

// Keeping the remote copy reads it with the renderer that wrote it: the one of a
// landed write intent, or verbatim for a child that nothing proves to be Markdown.
func TestVaultMarkdownKeepRemoteUsesTheProvenRenderer(t *testing.T) {
	flags := &rootFlags{maxChanges: -1}
	t.Run("landed intent", func(t *testing.T) {
		const region = `\*a\* **b**`
		n := vaultRecoveryFixture(t, region, vaultRecoveryBaseline("old"))
		n.renderer = vaultMarkdownRenderer
		if err := recordPendingPush(n, sha256hex(region), n.render()); err != nil {
			t.Fatal(err)
		}
		if _, err := keepRemoteResolve(filepath.Dir(n.path), vaultRecoveryParse(t, n.path), 8, zoteroCleaned(n.render())); err != nil {
			t.Fatal(err)
		}
		if after := vaultRecoveryParse(t, n.path); after.region != region || after.state.Renderer != vaultMarkdownRenderer {
			t.Fatalf("kept %q under %q", after.region, after.state.Renderer)
		}
	})
	t.Run("adopted verbatim child", func(t *testing.T) {
		z := &vaultRecoveryRemote{version: 8, html: markdownToNoteHTML(vaultRecoveryCite, "- a **b**")}
		c := vaultRecoveryClient(t, z)
		n := vaultRecoveryFixture(t, "other", pushState{})
		if res := applyTestVaultPush(c, filepath.Dir(n.path), vaultMarkdownNote(t, n.path), nil, flags); res.Status != "conflict" {
			t.Fatalf("push = %+v, want a conflict", res)
		}
		if _, err := keepRemoteResolve(filepath.Dir(n.path), vaultMarkdownNote(t, n.path), 8, z.html); err != nil {
			t.Fatal(err)
		}
		if after := vaultRecoveryParse(t, n.path); after.region != "- a **b**" || after.state.Renderer != vaultRenderer {
			t.Fatalf("kept %q under %q", after.region, after.state.Renderer)
		}
	})
}

// intentNote is a note bound with the verbatim renderer whose next write, in
// Markdown, was sent but never confirmed.
func intentNote(t *testing.T, region string) *pushNote {
	t.Helper()
	n := vaultRecoveryFixture(t, region, vaultRecoveryBaseline("old"))
	n.renderer = vaultMarkdownRenderer
	if err := recordPendingPush(n, sha256hex(region), n.render()); err != nil {
		t.Fatal(err)
	}
	return n
}

// The configured renderer proves nothing to pull: here the user replaced bold
// text in Zotero with the literal characters of the vault text.
func TestVaultMarkdownPullIgnoresTheConfiguredRenderer(t *testing.T) {
	st := vaultRecoveryBaseline("**a**")
	bold := pushNote{citekey: vaultRecoveryCite, region: "**a**", renderer: vaultMarkdownRenderer}
	st.Renderer, st.RemoteHash = vaultMarkdownRenderer, sha256hex(zoteroCleaned(bold.render()))
	n := vaultRecoveryFixture(t, "**a**", st)
	c := vaultRecoveryClient(t, &vaultRecoveryRemote{version: 8, html: markdownToNoteHTML(vaultRecoveryCite, "**a**")})
	res := pullOne(c, filepath.Dir(n.path), "", n, &rootFlags{maxChanges: -1}, false)
	if after := vaultRecoveryParse(t, n.path); res.Status != "pulled" || after.region != `\*\*a\*\*` {
		t.Fatalf("pull = %+v, region %q", res, after.region)
	}
}

// A landed intent decides the renderer even when its body looks the same in both.
func TestVaultMarkdownIntentDecidesForPlainText(t *testing.T) {
	flags := &rootFlags{maxChanges: -1}
	t.Run("adopted create", func(t *testing.T) {
		n := vaultRecoveryFixture(t, "plain", pushState{})
		n.renderer = vaultMarkdownRenderer
		if err := recordPendingPush(n, sha256hex("plain"), n.render()); err != nil {
			t.Fatal(err)
		}
		z := &vaultRecoveryRemote{version: 8, html: n.render()}
		res := applyTestVaultPush(vaultRecoveryClient(t, z), filepath.Dir(n.path), vaultRecoveryParse(t, n.path), nil, flags)
		if st := vaultRecoveryParse(t, n.path).state; res.Status != "converged" || z.posts != 0 || st.Renderer != vaultMarkdownRenderer {
			t.Fatalf("push = %+v, state %+v", res, st)
		}
	})
	t.Run("switch and a tag edit", func(t *testing.T) {
		n := vaultRecoveryFixture(t, "plain", vaultRecoveryBaseline("plain"))
		n.renderer = vaultMarkdownRenderer
		if err := recordPendingPush(n, sha256hex("plain"), n.render()); err != nil {
			t.Fatal(err)
		}
		c := vaultRecoveryClient(t, &vaultRecoveryRemote{version: 9, html: n.render()})
		res := pullOne(c, filepath.Dir(n.path), "", vaultRecoveryParse(t, n.path), flags, false)
		if st := vaultRecoveryParse(t, n.path).state; res.Status != "converged" || st.Renderer != vaultMarkdownRenderer || st.NoteVersion != 9 {
			t.Fatalf("pull = %+v, state %+v", res, st)
		}
	})
}

// A rejected create leaves no intent, so an older child that comes back from the
// trash is read as what it is.
func TestVaultMarkdownRejectedCreateLeavesNoIntent(t *testing.T) {
	flags := &rootFlags{maxChanges: -1}
	z := &vaultRecoveryRemote{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			http.Error(w, "write access denied", http.StatusForbidden)
			return
		}
		z.serve(w, r)
	}))
	t.Cleanup(srv.Close)
	c := client.New(&config.Config{BaseURL: srv.URL}, time.Second, 0)
	c.NoCache = true
	n := vaultRecoveryFixture(t, "**new**", pushState{})
	if res := applyTestVaultPush(c, filepath.Dir(n.path), vaultMarkdownNote(t, n.path), nil, flags); res.Status != "failed" {
		t.Fatalf("create = %+v, want failed", res)
	}
	if st := vaultRecoveryParse(t, n.path).state; st.PendingRemoteHash != "" {
		t.Fatalf("state after the rejection = %+v", st)
	}
	z.version, z.html = 8, markdownToNoteHTML(vaultRecoveryCite, "*old*")
	if res := applyTestVaultPush(c, filepath.Dir(n.path), vaultMarkdownNote(t, n.path), nil, flags); res.Status != "conflict" {
		t.Fatalf("adoption = %+v, want a conflict", res)
	}
	if _, err := keepRemoteResolve(filepath.Dir(n.path), vaultMarkdownNote(t, n.path), 8, z.html); err != nil {
		t.Fatal(err)
	}
	if after := vaultRecoveryParse(t, n.path); after.region != "*old*" {
		t.Fatalf("kept %q", after.region)
	}
}

// An unconfirmed switch that was edited in Zotero could be literal or Markdown.
// Nothing may guess, and the way out that the refusal names must work.
func TestVaultMarkdownRefusesToGuessTheRenderer(t *testing.T) {
	const region = `\*a\*`
	flags := &rootFlags{maxChanges: -1}
	edited := func(n *pushNote) string { return n.render() + "<p>edit</p>" }
	refused := func(t *testing.T, n *pushNote, liveHTML string) {
		t.Helper()
		before := readNote(t, n.path)
		_, err := keepRemoteResolve(filepath.Dir(n.path), vaultRecoveryParse(t, n.path), 8, liveHTML)
		if ExitCode(err) != 9 || !strings.Contains(err.Error(), "--keep-vault --allow-destructive --yes") {
			t.Fatalf("keep remote = %v; want a refusal that names the way out", err)
		}
		if readNote(t, n.path) != before {
			t.Fatal("the refusal changed the note")
		}
	}

	t.Run("unconfirmed update", func(t *testing.T) {
		n := intentNote(t, region)
		refused(t, n, edited(n))
	})
	t.Run("rejected retry", func(t *testing.T) {
		n := intentNote(t, region)
		live := edited(n)
		c := vaultRecoveryClient(t, &vaultRecoveryRemote{version: 8, html: live})
		if _, err := patchPendingNote(c, n, sha256hex(region), n.render(), 7); apiStatus(err) != http.StatusPreconditionFailed {
			t.Fatalf("stale write = %v, want 412", err)
		}
		refused(t, n, live)
	})
	t.Run("second unconfirmed write in the old renderer", func(t *testing.T) {
		n := intentNote(t, region)
		live := edited(n)
		n.renderer = vaultRenderer
		if err := recordPendingPush(n, sha256hex(region), n.render()); err != nil {
			t.Fatal(err)
		}
		refused(t, n, live)
	})
	t.Run("adopted child", func(t *testing.T) {
		n := vaultRecoveryFixture(t, region, pushState{})
		n.renderer = vaultMarkdownRenderer
		if err := recordPendingPush(n, sha256hex(region), n.render()); err != nil {
			t.Fatal(err)
		}
		live := edited(n)
		c := vaultRecoveryClient(t, &vaultRecoveryRemote{version: 8, html: live})
		if res := applyTestVaultPush(c, filepath.Dir(n.path), vaultMarkdownNote(t, n.path), nil, flags); res.Status != "conflict" {
			t.Fatalf("adoption = %+v, want a conflict", res)
		}
		refused(t, n, live)
	})
	t.Run("pull", func(t *testing.T) {
		n := vaultRecoveryFixture(t, region, vaultRecoveryBaseline(region))
		n.renderer = vaultMarkdownRenderer
		if err := recordPendingPush(n, sha256hex(region), n.render()); err != nil {
			t.Fatal(err)
		}
		c := vaultRecoveryClient(t, &vaultRecoveryRemote{version: 8, html: edited(n)})
		res := pullOne(c, filepath.Dir(n.path), "", vaultRecoveryParse(t, n.path), flags, false)
		if after := vaultRecoveryParse(t, n.path); res.Status != "conflict" || after.region != region {
			t.Fatalf("pull = %+v, region %q; want a conflict", res, after.region)
		}
	})
	t.Run("same text in both", func(t *testing.T) {
		n := intentNote(t, "**b** plain")
		live := edited(n)
		if _, err := keepRemoteResolve(filepath.Dir(n.path), vaultRecoveryParse(t, n.path), 8, live); err != nil {
			t.Fatal(err)
		}
		after := vaultRecoveryParse(t, n.path)
		if after.region != "**b** plain\n\nedit" || after.state.Renderer != vaultUnknownRenderer {
			t.Fatalf("kept %q under %q; the text proves no renderer", after.region, after.state.Renderer)
		}
		refused(t, after, live+"<p>*c*</p>")

		// The next push decides it.
		vaultRecoveryEdit(t, n.path, "**b** *c*")
		z := &vaultRecoveryRemote{version: 8, html: live}
		res := applyTestVaultPush(vaultRecoveryClient(t, z), filepath.Dir(n.path), vaultMarkdownNote(t, n.path), map[string]int{vaultRecoveryKey: 8}, flags)
		if st := vaultRecoveryParse(t, n.path).state; res.Status != "updated" || st.Renderer != vaultMarkdownRenderer {
			t.Fatalf("push = %+v, state %+v", res, st)
		}
	})
	t.Run("literal copy of an unconfirmed push", func(t *testing.T) {
		for name, run := range map[string]func(*client.Client, *pushNote) pushResult{
			"pull": func(c *client.Client, n *pushNote) pushResult {
				return pullOne(c, filepath.Dir(n.path), "", n, flags, false)
			},
			"push": func(c *client.Client, n *pushNote) pushResult {
				return applyTestVaultPush(c, filepath.Dir(n.path), n, map[string]int{vaultRecoveryKey: 9}, flags)
			},
		} {
			n := intentNote(t, "**new**")
			z := &vaultRecoveryRemote{version: 9, html: markdownToNoteHTML(vaultRecoveryCite, "**new**")}
			res := run(vaultRecoveryClient(t, z), vaultRecoveryParse(t, n.path)) // the config is verbatim again
			if st := vaultRecoveryParse(t, n.path).state; res.Status != "conflict" || z.patches != 0 || st.PendingRenderer != vaultMarkdownRenderer {
				t.Errorf("%s = %+v, state %+v; want a conflict that keeps the intent", name, res, st)
			}
		}
	})
	t.Run("adopted child with the same text", func(t *testing.T) {
		z := &vaultRecoveryRemote{version: 8, html: markdownToNoteHTML(vaultRecoveryCite, "plain")}
		c := vaultRecoveryClient(t, z)
		for renderer, want := range map[string]string{vaultMarkdownRenderer: vaultUnknownRenderer, "": vaultRenderer} {
			n := vaultRecoveryFixture(t, "plain", pushState{})
			n.renderer = renderer
			res := applyTestVaultPush(c, filepath.Dir(n.path), n, nil, flags)
			if st := vaultRecoveryParse(t, n.path).state; res.Status != "converged" || st.Renderer != want {
				t.Errorf("adoption with %q = %+v under %q, want %q", renderer, res, st.Renderer, want)
			}
		}
	})
	t.Run("commands", func(t *testing.T) {
		n := intentNote(t, region)
		z := &vaultRecoveryRemote{version: 8, html: edited(n)}
		srv := httptest.NewServer(http.HandlerFunc(z.serve))
		t.Cleanup(srv.Close)
		cfg := filepath.Join(t.TempDir(), "config.toml")
		writeFile(t, cfg, "[vault]\npush_renderer = \"markdown\"\n")
		t.Setenv("ZOTERO_CONFIG", cfg)
		t.Setenv("ZOTERO_BASE_URL", srv.URL)
		dir := filepath.Dir(n.path)
		for _, yes := range []bool{false, true} {
			if _, err := vltRun(t, newVaultResolveCmd, rootFlags{yes: yes, maxChanges: -1, allowDestructive: true}, vaultRecoveryCite, "--keep-remote", "--vault", dir); ExitCode(err) != 9 {
				t.Fatalf("--keep-remote with yes=%v = %v, want exit 9", yes, err)
			}
		}
		vaultRecoveryEdit(t, n.path, region+"\n\nedit")
		if out, err := vltRun(t, newVaultResolveCmd, rootFlags{yes: true, maxChanges: -1, allowDestructive: true}, vaultRecoveryCite, "--keep-vault", "--vault", dir); err != nil {
			t.Fatalf("--keep-vault: %v\n%s", err, out)
		}
		st := vaultRecoveryParse(t, n.path).state
		if !strings.HasSuffix(z.html, "<p>*a*</p><p>edit</p>") || st.Renderer != vaultMarkdownRenderer || st.PendingRemoteHash != "" {
			t.Fatalf("sent %s, state %+v", z.html, st)
		}
	})
}

// The config key reaches push and both resolve directions; an unknown value
// stops the command before it reads or writes a note.
func TestVaultPushRendererConfig(t *testing.T) {
	const region = "**local**"
	setup := func(t *testing.T, value string) (*vaultRecoveryRemote, *pushNote) {
		n := vaultRecoveryFixture(t, region, vaultRecoveryBaseline("original"))
		z := &vaultRecoveryRemote{version: 7, html: markdownToNoteHTML(vaultRecoveryCite, "original")}
		srv := httptest.NewServer(http.HandlerFunc(z.serve))
		t.Cleanup(srv.Close)
		cfg := filepath.Join(t.TempDir(), "config.toml")
		writeFile(t, cfg, "[vault]\n"+value+"\n")
		t.Setenv("ZOTERO_CONFIG", cfg)
		t.Setenv("ZOTERO_BASE_URL", srv.URL)
		return z, n
	}
	apply := rootFlags{yes: true, maxChanges: -1, allowDestructive: true}

	for value, want := range map[string]string{
		"":                             "<p>**local**</p>",
		`push_renderer = "verbatim"`:   "<p>**local**</p>",
		`push_renderer = " Markdown "`: "<p><strong>local</strong></p>",
	} {
		z, n := setup(t, value)
		if out, err := vltRun(t, newVaultPushCmd, apply, "--vault", filepath.Dir(n.path)); err != nil || !strings.HasSuffix(z.html, want) {
			t.Errorf("push with %q: %v\n%s\nsent %s, want %s", value, err, out, z.html, want)
		}
	}

	z, n := setup(t, `push_renderer = "html"`)
	if _, err := vltRun(t, newVaultPushCmd, apply, "--vault", filepath.Dir(n.path)); err == nil || ExitCode(err) != 10 || z.patches != 0 {
		t.Errorf("push with an unknown renderer: %v, %d patches", err, z.patches)
	}

	z, n = setup(t, `push_renderer = "markdown"`)
	if out, err := vltRun(t, newVaultResolveCmd, apply, vaultRecoveryCite, "--keep-vault", "--vault", filepath.Dir(n.path)); err != nil || !strings.HasSuffix(z.html, "<p><strong>local</strong></p>") {
		t.Fatalf("resolve --keep-vault: %v\n%s\nsent %s", err, out, z.html)
	}
	z.version, z.html = z.version+1, strings.Replace(z.html, "<strong>local</strong>", "<strong>x</strong> *y*", 1)
	if out, err := vltRun(t, newVaultResolveCmd, apply, vaultRecoveryCite, "--keep-remote", "--vault", filepath.Dir(n.path)); err != nil {
		t.Fatalf("resolve --keep-remote: %v\n%s", err, out)
	}
	if after := vaultRecoveryParse(t, n.path); after.region != `**x** \*y\*` || after.state.Renderer != vaultMarkdownRenderer {
		t.Fatalf("kept remote as %q under %q", after.region, after.state.Renderer)
	}
}
