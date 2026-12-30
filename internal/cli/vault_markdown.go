// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The opt-in Markdown renderer of `vault push` ([vault].push_renderer =
// "markdown") and its inverse for `vault pull`. Goldmark parses; the HTML is
// written here, so only the listed elements can ever be sent and every other
// construct stays the literal text that the vault holds.

package cli

import (
	"bytes"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// --- push: Markdown to note HTML ---

// formattedNoteBody renders bold, emphasis, lists, quotes, code and safe links.
func formattedNoteBody(md string) string { return writeFormattedNote(md).String() }

func writeFormattedNote(md string) *noteWriter {
	source := []byte(md)
	w := &noteWriter{source: source}
	w.blocks(noteParser().Parse(text.NewReader(source)), false)
	return w
}

// noteParser leaves out headings, HTML blocks, reference links and autolinks in
// angle brackets, whose source then stays text. The parsers added here keep apart
// what Obsidian shows as something else than CommonMark does.
var noteParser = sync.OnceValue(func() parser.Parser {
	return parser.NewParser(
		parser.WithBlockParsers(
			util.Prioritized(noteLineParser{}, 200),
			util.Prioritized(parser.NewListParser(), 300),
			util.Prioritized(noteListItemParser{parser.NewListItemParser()}, 400),
			util.Prioritized(parser.NewCodeBlockParser(), 500),
			util.Prioritized(noteFenceParser{}, 600),
			util.Prioritized(parser.NewFencedCodeBlockParser(), 700),
			util.Prioritized(parser.NewBlockquoteParser(), 800),
			util.Prioritized(parser.NewParagraphParser(), 1000),
		),
		parser.WithInlineParsers(
			util.Prioritized(noteTokenParser{}, 50),
			util.Prioritized(parser.NewCodeSpanParser(), 100),
			util.Prioritized(noteLinkParser{parser.NewLinkParser()}, 200),
			util.Prioritized(noteTagParser{parser.NewRawHTMLParser()}, 400),
			util.Prioritized(parser.NewEmphasisParser(), 500),
			util.Prioritized(noteURLParser{}, 900),
		),
	)
})

var (
	kindNoteLiteral = ast.NewNodeKind("NoteLiteral")
	kindNoteToken   = ast.NewNodeKind("NoteToken")
	kindNoteLink    = ast.NewNodeKind("NoteLiteralLink")
)

// noteLiteral is a block whose markers stay text. Inline formatting inside it
// applies unless it is raw.
type noteLiteral struct {
	ast.BaseBlock
	raw    bool
	marker string // closes a raw block of several lines
	closed bool
	// unclear is the line of a fence that a less strict reader takes for its end,
	// after which HTML would be live, or 0.
	unclear int
}

func (n *noteLiteral) Kind() ast.NodeKind            { return kindNoteLiteral }
func (n *noteLiteral) IsRaw() bool                   { return n.raw }
func (n *noteLiteral) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

// noteToken is inline source kept as it is. A bare address is also a link. In an
// HTML tag even entities are source; elsewhere they stand for their character.
type noteToken struct {
	ast.BaseInline
	text         []byte
	isURL, isTag bool
}

func (n *noteToken) Kind() ast.NodeKind            { return kindNoteToken }
func (n *noteToken) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

// noteLiteralLink is a link that push does not send as one, such as a link to a
// vault file. Its label is formatted; tail is the source from "]" on.
type noteLiteralLink struct {
	ast.BaseInline
	tail []byte
}

func (n *noteLiteralLink) Kind() ast.NodeKind            { return kindNoteLink }
func (n *noteLiteralLink) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

// noteLineParser takes headings and thematic breaks. They stay text, but as in
// CommonMark they end a list or quote and are never list items.
type noteLineParser struct{}

var (
	noteHeadingLine = regexp.MustCompile(`^#{1,6}(?:[ \t]|$)`)
	noteBreakLine   = regexp.MustCompile(`^(?:(?:-[ \t]*){3,}|(?:\*[ \t]*){3,}|(?:_[ \t]*){3,})$`)
)

func (noteLineParser) Trigger() []byte { return []byte("#-*_") }

func (noteLineParser) Open(_ ast.Node, reader text.Reader, _ parser.Context) (ast.Node, parser.State) {
	line, segment := reader.PeekLine()
	line = bytes.TrimSpace(line)
	isBreak := noteBreakLine.Match(line)
	if !isBreak && !noteHeadingLine.Match(line) {
		return nil, parser.NoChildren
	}
	n := &noteLiteral{raw: isBreak, closed: true}
	segment = segment.TrimLeftSpace(reader.Source())
	n.Lines().Append(segment.TrimRightSpace(reader.Source()))
	reader.AdvanceToEOL()
	return n, parser.NoChildren
}

func (noteLineParser) Continue(ast.Node, text.Reader, parser.Context) parser.State {
	return parser.Close
}
func (noteLineParser) Close(ast.Node, text.Reader, parser.Context) {}
func (noteLineParser) CanInterruptParagraph() bool                 { return true }
func (noteLineParser) CanAcceptIndentedLine() bool                 { return false }

// noteListItemParser keeps the spaces of a code line that has nothing else. The
// library drops them with the indent of the item.
type noteListItemParser struct{ parser.BlockParser }

func (p noteListItemParser) Continue(node ast.Node, reader text.Reader, pc parser.Context) parser.State {
	switch pc.LastOpenedBlock().Node.(type) {
	case *ast.FencedCodeBlock, *noteLiteral:
		line, _ := reader.PeekLine()
		if !util.IsBlank(line) {
			break
		}
		at, padding := util.IndentPosition(line, reader.LineOffset(), node.(*ast.ListItem).Offset)
		if at < 0 {
			break
		}
		reader.AdvanceAndSetPadding(at, padding)
		return parser.Continue | parser.HasChildren
	}
	return p.BlockParser.Continue(node, reader, pc)
}

// noteFenceParser takes fences with an info string and $$ math. A Zotero code
// block cannot hold the language, and a query or diagram block without it stops
// working in Obsidian, so these blocks stay text.
type noteFenceParser struct{}

var noteInfoFence = regexp.MustCompile("^(?:(```+)[ \t]*[^`\\s][^`]*|(~~~+)[ \t]*[^~\\s].*)$")

func (noteFenceParser) Trigger() []byte { return []byte("`~$") }

func (noteFenceParser) Open(_ ast.Node, reader text.Reader, _ parser.Context) (ast.Node, parser.State) {
	line, segment := reader.PeekLine()
	line = bytes.TrimSpace(line)
	n := &noteLiteral{raw: true}
	if m := noteInfoFence.FindSubmatch(line); m != nil {
		n.marker = string(m[1]) + string(m[2])
	} else if bytes.HasPrefix(line, []byte("$$")) && noteMathCloses(line, reader.Source()[segment.Stop:], reader.LineOffset()) {
		n.marker = "$$"
	} else {
		return nil, parser.NoChildren
	}
	n.Lines().Append(segment)
	reader.AdvanceToEOL()
	return n, parser.NoChildren
}

func (noteFenceParser) Continue(node ast.Node, reader text.Reader, _ parser.Context) parser.State {
	n := node.(*noteLiteral)
	if n.closed {
		return parser.Close
	}
	line, segment := reader.PeekLine()
	n.Lines().Append(segment)
	if n.marker == "$$" {
		n.closed = bytes.Contains(line, []byte("$$"))
	} else {
		n.closed = closesNoteFence(line, reader.LineOffset(), n.marker)
		if !n.closed && n.unclear == 0 && isFenceRun(line, n.marker) {
			n.unclear = n.Lines().Len() - 1
		}
	}
	reader.AdvanceToEOL()
	if n.closed {
		return parser.Close
	}
	return parser.Continue | parser.NoChildren
}

// isFenceRun reports whether line is only a fence that is long enough to close
// marker, with any space around it.
func isFenceRun(line []byte, marker string) bool {
	run := bytes.TrimSpace(line)
	return len(run) >= len(marker) && len(bytes.Trim(run, marker[:1])) == 0
}

// closesNoteFence applies the CommonMark rule: a closing fence is indented by at
// most three columns, counted from column, where the block starts.
func closesNoteFence(line []byte, column int, marker string) bool {
	indent, at := util.IndentWidth(line, column)
	return indent < 4 && util.IsBlank(bytes.TrimLeft(line[at:], marker[:1])) && isFenceRun(line, marker)
}

func (noteFenceParser) Close(ast.Node, text.Reader, parser.Context) {}
func (noteFenceParser) CanInterruptParagraph() bool                 { return true }
func (noteFenceParser) CanAcceptIndentedLine() bool                 { return false }

// noteMathCloses reports whether math that opens on line closes on a later line
// of its paragraph, in the list item or quote whose text starts at column.
// Without that, a stray $$ would take the text after the paragraph.
func noteMathCloses(line, rest []byte, column int) bool {
	if bytes.Contains(line[2:], []byte("$$")) {
		return false // one line: noteTokenParser takes it
	}
	for next := range bytes.Lines(rest) {
		text := bytes.TrimLeft(next, "> \t")
		if len(bytes.TrimSpace(text)) == 0 || len(next)-len(text) < column {
			return false
		}
		if bytes.Contains(next, []byte("$$")) {
			return true
		}
	}
	return false
}

// noteTokenParser keeps wikilinks and inline math.
type noteTokenParser struct{}

func (noteTokenParser) Trigger() []byte { return []byte("![$") }

func (noteTokenParser) Parse(_ ast.Node, block text.Reader, _ parser.Context) ast.Node {
	line, _ := block.PeekLine()
	n := noteTokenLen(string(line))
	if n == 0 {
		return nil
	}
	block.Advance(n)
	return &noteToken{text: line[:n]}
}

var (
	noteWikilink = regexp.MustCompile(`^!?\[\[[^\[\]\n]+\]\]`)
	// Obsidian's rule: no space inside the delimiters. The digit after the
	// closing one, which makes it a price, is checked apart.
	noteMath = regexp.MustCompile(`^(?:\$\$[^$\n]+\$\$|\$(?:[^\s$\\]|\\[^\n])(?:(?:[^$\\\n]|\\[^\n])*(?:[^\s$\\]|\\[^\s]))?\$)`)
)

func noteTokenLen(s string) int {
	if n := len(noteWikilink.FindString(s)); n > 0 {
		return n
	}
	n := len(noteMath.FindString(s))
	if n > 0 && n < len(s) && s[n] >= '0' && s[n] <= '9' {
		return 0
	}
	return n
}

// noteTagParser keeps HTML tags and comments whole, or the emphasis characters
// in an attribute would format it.
type noteTagParser struct{ parser.InlineParser }

func (p noteTagParser) Parse(parent ast.Node, block text.Reader, pc parser.Context) ast.Node {
	tag, ok := p.InlineParser.Parse(parent, block, pc).(*ast.RawHTML)
	if !ok {
		return nil
	}
	token := &noteToken{isTag: true}
	for i := range tag.Segments.Len() {
		segment := tag.Segments.At(i)
		token.text = append(token.text, segment.Value(block.Source())...)
	}
	return token
}

// noteLinkParser keeps images, and links with an address that push does not
// send, as text.
type noteLinkParser struct{ parser.InlineParser }

func (p noteLinkParser) CloseBlock(parent ast.Node, block text.Reader, pc parser.Context) {
	p.InlineParser.(parser.CloseBlocker).CloseBlock(parent, block, pc)
}

func (p noteLinkParser) Parse(parent ast.Node, block text.Reader, pc parser.Context) ast.Node {
	_, at := block.PeekLine()
	node := p.InlineParser.Parse(parent, block, pc)
	_, end := block.Position()
	switch n := node.(type) {
	case *ast.Image:
		return &noteToken{text: block.Value(text.NewSegment(n.Pos(), end.Start))}
	case *ast.Link:
		if n.HasChildren() && safeNoteLink(noteURLEscaper.Replace(noteProse(n.Destination))) {
			return n
		}
		link := &noteLiteralLink{tail: block.Value(text.NewSegment(at.Start, end.Start))}
		for c := n.FirstChild(); c != nil; c = n.FirstChild() {
			link.AppendChild(link, c)
		}
		return link
	}
	return node
}

// safeNoteLink reports whether href can be a link in either direction.
func safeNoteLink(href string) bool {
	u, err := url.Parse(href)
	if err != nil {
		return false
	}
	switch u.Scheme {
	case "http", "https", "mailto", "zotero", "obsidian":
		return true
	}
	return false
}

// noteURLParser links bare web addresses, as Obsidian does, and so keeps
// emphasis characters in them.
type noteURLParser struct{}

func (noteURLParser) Trigger() []byte { return []byte(" !\"#$%&'()+,-./:;<=>?@]^{|}~") }

func (noteURLParser) Parse(parent ast.Node, block text.Reader, _ parser.Context) ast.Node {
	line, segment := block.PeekLine()
	skip := 0
	if util.IsSpace(line[0]) || util.IsPunct(line[0]) {
		skip = 1
	}
	n := bareNoteURLLen(string(line[skip:]))
	if n == 0 {
		return nil
	}
	if skip > 0 {
		ast.MergeOrAppendTextSegment(parent, segment.WithStop(segment.Start+skip))
	}
	block.Advance(skip + n)
	return &noteToken{text: line[skip : skip+n], isURL: true}
}

// bareNoteURLLen is the length of the web address at the start of s, without
// the punctuation that ends a sentence, or 0.
func bareNoteURLLen(s string) int {
	if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		return 0
	}
	if end := strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '\u2063' || strings.ContainsRune("<>\"`|\\[]", r)
	}); end >= 0 {
		s = s[:end]
	}
	for _, entity := range []string{"&lt;", "&gt;"} { // "<" and ">" as pull writes them
		s, _, _ = strings.Cut(s, entity)
	}
	for {
		trimmed := strings.TrimRight(s, "?!.,:;*_~'$")
		if strings.HasSuffix(trimmed, ")") && strings.Count(trimmed, ")") > strings.Count(trimmed, "(") {
			trimmed = trimmed[:len(trimmed)-1]
		}
		if trimmed == s {
			break
		}
		s = trimmed
	}
	if u, err := url.Parse(s); err != nil || u.Host == "" {
		return 0
	}
	return len(s)
}

// noteWriter writes note HTML from the parsed Markdown. For pull, it also
// records whether Obsidian could pair the backticks of the source in another
// way, which would turn HTML shown as code into live HTML.
type noteWriter struct {
	strings.Builder
	source []byte

	prose    strings.Builder // source text of this paragraph since the last code
	brackets int             // brackets open in the paragraph before that
	table    bool            // this paragraph is a table, whose cells end at "|"
	misread  bool            // the prose so far can take a backtick away
	exposed  bool            // code with HTML follows such prose
	comment  bool            // code with HTML can be inside or end a %% comment
	openMath bool            // a $$ in prose can pair with one in a later block
}

var (
	noteTagStart  = regexp.MustCompile(`<[A-Za-z/!?]`)
	noteAutolink  = regexp.MustCompile(`(?i)(?:www\.|https?://|@)\S*$`)
	noteTableRule = regexp.MustCompile(`(?m)^[ \t]*\|?[ \t]*:?-+:?[ \t]*(?:\|[ \t:|-]*)?$`)
)

// startText begins a paragraph.
func (w *noteWriter) startText(n ast.Node) {
	w.prose.Reset()
	w.brackets = 0
	w.misread = false
	w.table = noteTableRule.Match(n.Lines().Value(w.source)) && bytes.Contains(n.Lines().Value(w.source), []byte("|"))
}

// code checks code at the source offset start.
func (w *noteWriter) code(start int, code []byte) {
	if !noteTagStart.Match(code) {
		return
	}
	w.exposed = w.exposed || w.misread
	w.comment = w.comment || bytes.Contains(code, []byte("%%")) || bytes.Count(w.source[:start], []byte("%%"))%2 == 1
}

// misreadsCode reports whether some Markdown reader can take a backtick after
// the prose for a part of math, a bracket, a link definition or an address.
func (w *noteWriter) misreadsCode() bool {
	prose := w.prose.String()
	w.prose.Reset()
	for i := 0; i < len(prose); i++ {
		switch prose[i] {
		case '\\':
			i++
		case '$':
			return true
		case '[':
			w.brackets++
		case ']':
			if w.brackets > 0 && strings.HasPrefix(prose[i+1:], ":") {
				return true
			}
			w.brackets = max(w.brackets-1, 0)
		}
	}
	return w.brackets > 0 || noteAutolink.MatchString(prose)
}

var noteEntity = regexp.MustCompile(`^&(?:amp|lt|gt);`)

// opensDefinition reports whether prose ends in a link definition without its
// address, which some readers then take from the next line.
func opensDefinition(prose string) bool {
	prose = strings.TrimSpace(prose)
	open := strings.LastIndexByte(prose, '[')
	return strings.HasSuffix(prose, "]:") && open >= 0 && (open == 0 || prose[open-1] != '\\')
}

// noteProse decodes backslash escapes and the entities that pull writes.
func noteProse(source []byte) string {
	var b strings.Builder
	for i := 0; i < len(source); i++ {
		if source[i] == '\\' && i+1 < len(source) && util.IsPunct(source[i+1]) {
			i++
		} else if source[i] == '&' {
			if entity := noteEntity.Find(source[i:]); entity != nil {
				b.WriteString(markdownHTMLEntityUnescaper.Replace(string(entity)))
				i += len(entity) - 1
				continue
			}
		}
		b.WriteByte(source[i])
	}
	return b.String()
}

func isNoteText(n ast.Node) bool {
	switch n.Kind() {
	case ast.KindParagraph, ast.KindTextBlock, kindNoteLiteral:
		return true
	}
	return false
}

// continuesText reports whether n is a further line of the text before it.
func (w *noteWriter) continuesText(n ast.Node) bool {
	prev := n.PreviousSibling()
	if !isNoteText(n) || prev == nil || !isNoteText(prev) {
		return false
	}
	if fence, ok := prev.(*noteLiteral); ok && fence.closed && fence.marker != "" {
		// The library takes the end of a closed block for a blank line.
		last := fence.Lines().At(fence.Lines().Len() - 1)
		return !bytes.Contains(w.source[last.Stop:n.Lines().At(0).Start], []byte("\n"))
	}
	return !n.HasBlankPreviousLines()
}

// blocks writes the children of parent. As in the Zotero editor, the only
// paragraph of a list item has no <p>.
func (w *noteWriter) blocks(parent ast.Node, item bool) {
	open, shut := "<p>", "</p>"
	if item {
		texts := 0
		for n := parent.FirstChild(); n != nil; n = n.NextSibling() {
			if isNoteText(n) && !w.continuesText(n) {
				texts++
			}
		}
		if texts == 1 {
			open, shut = "", ""
		}
	}
	for n := parent.FirstChild(); n != nil; n = n.NextSibling() {
		if isNoteText(n) {
			if w.continuesText(n) {
				w.WriteString("<br>")
			} else {
				w.WriteString(open)
				w.startText(n)
			}
			if n.IsRaw() {
				w.literalLines(n)
			} else {
				w.inlines(n, false)
			}
			if next := n.NextSibling(); next == nil || !w.continuesText(next) {
				w.WriteString(shut)
			}
			continue
		}
		switch b := n.(type) {
		case *ast.List:
			tag := "ul"
			if b.IsOrdered() {
				tag = "ol"
			}
			w.WriteString("<" + tag)
			if b.IsOrdered() && b.Start != 1 {
				w.WriteString(` start="` + strconv.Itoa(b.Start) + `"`)
			}
			w.WriteString(">")
			for li := b.FirstChild(); li != nil; li = li.NextSibling() {
				w.WriteString("<li>")
				w.blocks(li, true)
				w.WriteString("</li>")
			}
			w.WriteString("</" + tag + ">")
		case *ast.Blockquote:
			w.WriteString("<blockquote>")
			w.blocks(b, false)
			w.WriteString("</blockquote>")
		default: // fenced and indented code
			var code strings.Builder
			for i := range n.Lines().Len() {
				line := n.Lines().At(i)
				code.Write(line.Value(w.source))
			}
			if n.Lines().Len() > 0 {
				w.misread = false
				w.code(n.Lines().At(0).Start, []byte(code.String()))
			}
			w.WriteString("<pre>" + html.EscapeString(strings.TrimSuffix(code.String(), "\n")) + "</pre>")
		}
	}
}

func (w *noteWriter) literalLines(n ast.Node) {
	literal := n.(*noteLiteral)
	math := literal.marker == "$$"
	if literal.marker != "" && !math {
		start := n.Lines().At(0).Start
		w.misread = opensDefinition(w.prose.String())
		w.code(start, n.Lines().Value(w.source))
		if literal.unclear > 0 {
			w.misread = true
			for i := literal.unclear; i < n.Lines().Len(); i++ {
				line := n.Lines().At(i)
				w.code(start, line.Value(w.source))
			}
		}
	}
	for i := range n.Lines().Len() {
		if i > 0 {
			w.WriteString("<br>")
		}
		segment := n.Lines().At(i)
		line := strings.TrimRight(string(segment.Value(w.source)), "\r\n")
		if math {
			line = markdownHTMLEntityUnescaper.Replace(line)
		}
		line = encodeNoteSpaces(line)
		if trimmed, ok := strings.CutSuffix(line, " "); ok {
			line = trimmed + "\u00a0" // Zotero drops a plain space here
		}
		w.WriteString(html.EscapeString(line))
	}
}

// text writes a part of a line. The letters around it stop encodeNoteSpaces
// from taking the edges of the part for edges of the line.
func (w *noteWriter) text(s string) {
	carried := encodeNoteSpaces("x" + s + "x")
	w.WriteString(html.EscapeString(carried[1 : len(carried)-1]))
}

func (w *noteWriter) inlines(parent ast.Node, inLink bool) {
	for n := parent.FirstChild(); n != nil; n = n.NextSibling() {
		switch t := n.(type) {
		case *ast.Text:
			s := t.Value(w.source)
			// The parser cuts text at characters that could have had a meaning.
			for next, ok := n.NextSibling().(*ast.Text); ok && !t.SoftLineBreak() && !t.HardLineBreak(); next, ok = n.NextSibling().(*ast.Text) {
				n, t = next, next
				s = slices.Concat(s, t.Value(w.source))
			}
			w.addProse(string(s))
			w.text(noteProse(s))
			if t.SoftLineBreak() || t.HardLineBreak() {
				w.WriteString("<br>")
				w.addProse("\n")
			}
		case *noteToken:
			token := string(t.text)
			if t.isURL {
				w.addProse(token)
			} else {
				w.addProse(" ")
			}
			if !t.isTag {
				token = markdownHTMLEntityUnescaper.Replace(token)
			}
			if t.isURL && !inLink {
				u := html.EscapeString(token)
				w.WriteString(`<a href="` + u + `">` + u + "</a>")
			} else {
				for i, line := range strings.Split(token, "\n") {
					if i > 0 {
						w.WriteString("<br>")
					}
					w.text(line)
				}
			}
		case *ast.CodeSpan:
			var code []byte
			for c := t.FirstChild(); c != nil; c = c.NextSibling() {
				code = append(code, c.(*ast.Text).Value(w.source)...)
			}
			w.misread = w.misreadsCode() || w.misread || w.table && bytes.Contains(code, []byte("|"))
			w.code(t.Pos(), code)
			w.addProse("x")
			w.codeSpan(strings.ReplaceAll(string(code), "\n", " "))
		case *ast.Emphasis:
			w.emphasis(t, inLink)
		case *ast.Link:
			w.WriteString(`<a href="` + html.EscapeString(noteProse(t.Destination)) + `"`)
			if len(t.Title) > 0 {
				w.WriteString(` title="` + html.EscapeString(noteProse(t.Title)) + `"`)
			}
			w.WriteString(">")
			w.inlines(t, true)
			w.WriteString("</a>")
			w.addProse(" ")
		case *noteLiteralLink:
			w.WriteString("[")
			w.inlines(t, inLink)
			for i, line := range strings.Split(markdownHTMLEntityUnescaper.Replace(string(t.tail)), "\n") {
				if i > 0 {
					w.WriteString("<br>")
				}
				w.text(line)
			}
			w.addProse(" ")
		}
	}
}

func (w *noteWriter) addProse(s string) {
	w.prose.WriteString(s)
	for i := 0; i+1 < len(s) && !w.openMath; i++ {
		if s[i] == '\\' {
			i++
		} else {
			w.openMath = s[i] == '$' && s[i+1] == '$'
		}
	}
}

// codeSpan carries the outer spaces of code, which count, in a form that Zotero
// does not drop at the edge of a paragraph.
func (w *noteWriter) codeSpan(code string) {
	carried := encodeNoteSpaces("x" + code + "x")
	carried = carried[1 : len(carried)-1]
	if inner, ok := strings.CutPrefix(carried, " "); ok {
		carried = "\u00a0" + inner
	}
	if inner, ok := strings.CutSuffix(carried, " "); ok {
		carried = inner + "\u00a0"
	}
	w.WriteString("<code>" + html.EscapeString(carried) + "</code>")
}

func (w *noteWriter) emphasis(n *ast.Emphasis, inLink bool) {
	tag := "em"
	if n.Level == 2 {
		tag = "strong"
	}
	// The Zotero editor puts strong outside em; ***x*** parses the other way.
	if inner, ok := n.FirstChild().(*ast.Emphasis); ok && n.Level == 1 && inner.Level == 2 && n.ChildCount() == 1 {
		w.WriteString("<strong><em>")
		w.inlines(inner, inLink)
		w.WriteString("</em></strong>")
		return
	}
	w.WriteString("<" + tag + ">")
	w.inlines(n, inLink)
	w.WriteString("</" + tag + ">")
}

// --- pull: note HTML to the Markdown that push renders back to it ---

// noteMarks is the formatting of one character.
type noteMarks struct {
	strong, em, code bool
	href, title      string
}

// noteCell is one character of a paragraph; "\n" is a line break.
type noteCell struct {
	r rune
	noteMarks
}

func noteCells(s string, m noteMarks) []noteCell {
	cells := make([]noteCell, 0, len(s))
	for _, r := range s {
		cells = append(cells, noteCell{r, m})
	}
	return cells
}

func isSpaceCell(c noteCell) bool { return unicode.IsSpace(c.r) }

// isProseSpace leaves out spaces in code, which count as text.
func isProseSpace(c noteCell) bool { return isSpaceCell(c) && !c.code }

func trimSpaceCells(cells []noteCell) (lead, core, trail []noteCell) {
	start, end := 0, len(cells)
	for start < end && isSpaceCell(cells[start]) {
		start++
	}
	for end > start && isSpaceCell(cells[end-1]) {
		end--
	}
	return cells[:start], cells[start:end], cells[end:]
}

// collectNoteCells flattens inline nodes. It refuses what markdownInline does.
func collectNoteCells(cells []noteCell, nodes []*noteNode, m noteMarks) ([]noteCell, error) {
	for _, n := range nodes {
		inner := m
		strike := false
		switch noteInlineKind(n) {
		case "text":
			cells = append(cells, noteCells(noteCollapsible.ReplaceAllString(n.text, " "), m)...)
			continue
		case "br":
			cells = append(cells, noteCell{'\n', m})
			continue
		case "code":
			inner.code = true
			code := strings.ReplaceAll(n.textContent(), "\n", " ")
			cells = append(cells, noteCells(noteCollapsible.ReplaceAllString(code, " "), inner)...)
			continue
		case "strong":
			inner.strong = true
		case "em":
			inner.em = true
		case "strike":
			strike = true
		case "a":
			if !safeNoteLink(noteURLEscaper.Replace(n.attr("href"))) {
				return nil, notMarkdown(n)
			}
			inner.href = n.attr("href")
			inner.title = strings.Join(strings.Fields(n.attr("title")), " ")
		case "span":
		default:
			return nil, notMarkdown(n)
		}
		kids, err := collectNoteCells(nil, n.kids, inner)
		if err != nil {
			return nil, err
		}
		if lead, core, trail := trimSpaceCells(kids); strike && len(core) > 0 {
			kids = slices.Concat(lead, noteCells("~~", m), core, noteCells("~~", m), trail)
		}
		cells = append(cells, kids...)
	}
	return cells, nil
}

// cleanNoteCells drops the whitespace that HTML does not show and decodes the
// forms of encodeNoteSpaces.
func cleanNoteCells(cells []noteCell) []noteCell {
	var out []noteCell
	for i, c := range cells {
		if c.r == ' ' && (len(out) == 0 || out[len(out)-1].r == '\n' || out[len(out)-1].r == ' ' || i+1 == len(cells) || cells[i+1].r == '\n') {
			continue
		}
		out = append(out, c)
	}
	// word reports whether the character at i makes a no-break space of c a typed
	// one. At the edge of code it carries a space, whatever is outside.
	word := func(i int, c noteCell) bool {
		return i >= 0 && i < len(out) && !unicode.IsSpace(out[i].r) && out[i].r != '\u2063' && (!c.code || out[i].code)
	}
	decoded := make([]noteCell, 0, len(out))
	for i := 0; i < len(out); i++ {
		c := out[i]
		carried := i+1 < len(out) && out[i+1].r == '\u2063'
		switch {
		case c.r == '\u2003' && carried:
			c.r = '\t'
			i++
		case c.r == '\u00a0' && carried:
			i++
		case c.r == '\u00a0' && (!word(i-1, c) || !word(i+1, c)):
			c.r = ' '
		}
		decoded = append(decoded, c)
	}
	return trimLineBreaks(decoded)
}

func trimLineBreaks(cells []noteCell) []noteCell {
	for len(cells) > 0 && cells[0].r == '\n' {
		cells = cells[1:]
	}
	for len(cells) > 0 && cells[len(cells)-1].r == '\n' {
		cells = cells[:len(cells)-1]
	}
	return cells
}

// trimLineEnds drops the spaces at the end of each line, except in kept cells.
// They are not visible, and Markdown drops them outside code. It returns the
// remaining cells and which of them are kept.
func trimLineEnds(cells []noteCell, kept []bool) ([]noteCell, []bool) {
	out, outKept := make([]noteCell, 0, len(cells)), make([]bool, 0, len(cells))
	trim := func() {
		for i := len(out) - 1; i >= 0 && !outKept[i] && out[i].r != '\n' && isProseSpace(out[i]); i-- {
			out, outKept = out[:i], outKept[:i]
		}
	}
	for i, c := range cells {
		if c.r == '\n' {
			trim()
		}
		out, outKept = append(out, c), append(outKept, kept[i])
	}
	trim()
	return out, outKept
}

// trimMark takes a mark off the outer characters of its ranges that match drop.
func trimMark(cells []noteCell, mark func(*noteMarks) *bool, drop func(noteCell) bool) {
	for i := 0; i < len(cells); {
		j := i
		for j < len(cells) && *mark(&cells[j].noteMarks) {
			j++
		}
		for k := i; k < j && drop(cells[k]); k++ {
			*mark(&cells[k].noteMarks) = false
		}
		for k := j - 1; k >= i && *mark(&cells[k].noteMarks) && drop(cells[k]); k-- {
			*mark(&cells[k].noteMarks) = false
		}
		i = max(j, i+1)
	}
}

// noteStyle is one way to write a paragraph as Markdown.
type noteStyle struct {
	escape bool // escape what push would read as Markdown
	tokens bool // but leave whole wikilinks, math, addresses and fences readable
	links  bool // write a link to its own text as [text](address)
	em     string
}

var noteStyles = []noteStyle{
	{em: "*"},
	{em: "_"},
	{links: true, em: "*"},
	{escape: true, tokens: true, em: "*"},
	{escape: true, tokens: true, links: true, em: "*"},
	{escape: true, tokens: true, links: true, em: "_"},
	{escape: true, links: true, em: "*"},
	{escape: true, links: true, em: "_"},
}

// errNoteBlock refuses a paragraph that no Markdown gives back exactly.
var errNoteBlock = fmt.Errorf("%w (a fenced or math block that Obsidian could read in another way)", errNoteNotMarkdown)

// errOpenFence names the way out: the end of the fence makes its text exact.
var errOpenFence = fmt.Errorf("%w (a code fence that never closes; add its closing line to the note in Zotero, then pull again)", errNoteNotMarkdown)

// formattedParagraph writes clean cells as the first, and so the most readable,
// Markdown that push renders back to the same characters and formatting.
func formattedParagraph(cells []noteCell) (string, error) {
	kept, err := literalBlockCells(cells)
	if err != nil {
		return "", err
	}
	cells, kept = trimLineEnds(cells, kept)
	var parts []string
	add := func(part []noteCell) error {
		if part = trimLineBreaks(part); len(part) == 0 {
			return nil
		}
		md, ok := fitParagraph(part)
		if !ok {
			return errNoteBlock
		}
		parts = append(parts, md)
		return nil
	}
	// A blank line ends a paragraph in Markdown, whatever it was in Zotero. Only
	// the blocks that push keeps as text can have one.
	start := 0
	for i := 1; i < len(cells); i++ {
		if i > start && cells[i-1].r == '\n' && cells[i].r == '\n' && (!kept[i-1] || !kept[i]) {
			if err := add(cells[start : i-1]); err != nil {
				return "", err
			}
			start = i + 1
		}
	}
	if start < len(cells) {
		if err := add(cells[start:]); err != nil {
			return "", err
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

// literalBlockCells marks the cells of closed fences with an info string and of
// math blocks. Their spaces and blank lines are content. Push also keeps a fence
// that never closes, but written back it would take in the rest of the vault
// file, so it is refused if escaping it would change its spaces.
func literalBlockCells(cells []noteCell) ([]bool, error) {
	kept := make([]bool, len(cells))
	for i := 0; i < len(cells); i++ {
		if i > 0 && cells[i-1].r != '\n' {
			continue
		}
		first := i
		for first < len(cells) && first < i+3 && cells[first].r == ' ' {
			first++
		}
		if first == len(cells) || !strings.ContainsRune("`~$", cells[first].r) {
			continue
		}
		text := plainNoteText(cells[i:])
		n := literalBlockLen(text)
		if n == 0 {
			if opener, body, _ := strings.Cut(text, "\n"); noteInfoFence.MatchString(strings.TrimSpace(opener)) && hasEdgeSpace(body) {
				return nil, errOpenFence
			}
		}
		end := i + utf8.RuneCountInString(text[:n])
		for ; i < end; i++ {
			kept[i] = true
		}
	}
	return kept, nil
}

// hasEdgeSpace reports whether a line of s is blank or has a space at an end.
func hasEdgeSpace(s string) bool {
	if s == "" {
		return false
	}
	for line := range strings.SplitSeq(s, "\n") {
		if line == "" || strings.TrimSpace(line) != line {
			return true
		}
	}
	return false
}

// fitParagraph writes a paragraph without blank lines. It moves or drops
// formatting that Markdown cannot place, but never changes the text.
func fitParagraph(cells []noteCell) (md string, ok bool) {
	strong := func(m *noteMarks) *bool { return &m.strong }
	em := func(m *noteMarks) *bool { return &m.em }
	code := func(m *noteMarks) *bool { return &m.code }
	// Markdown cannot have bold or emphasis next to its own outer spaces.
	trimMark(cells, strong, isProseSpace)
	trimMark(cells, em, isProseSpace)
	if md, ok = styledParagraph(cells); ok {
		return md, true
	}
	// CommonMark has no bold or emphasis that ends between punctuation and a
	// letter, as in <strong>Note:</strong>text. Move the edge; where even that
	// fails, leave formatting out.
	edge := func(c noteCell) bool { return isSpaceCell(c) || c.code || c.href != "" || util.IsPunctRune(c.r) }
	trimMark(cells, strong, edge)
	trimMark(cells, em, edge)
	all := func(noteCell) bool { return true }
	for _, without := range [][]func(*noteMarks) *bool{{}, {em}, {strong, em}, {code}, {strong, em, code}} {
		plainer := slices.Clone(cells)
		for _, mark := range without {
			trimMark(plainer, mark, all)
		}
		if md, ok = styledParagraph(plainer); ok {
			return md, true
		}
	}
	return "", false
}

func styledParagraph(cells []noteCell) (md string, ok bool) {
	for _, style := range noteStyles {
		w := noteMarkdownWriter{noteStyle: style, all: cells}
		w.write(0, len(cells), noteMarks{})
		if md = w.String(); rendersNoteCells(md, cells) {
			return md, true
		}
	}
	return md, false
}

// plainNoteText is the text without its formatting.
func plainNoteText(cells []noteCell) string {
	var b strings.Builder
	for _, c := range cells {
		b.WriteRune(c.r)
	}
	return b.String()
}

// rendersNoteCells reports whether push renders md to one paragraph equal to
// want. The paragraph after md shows a construct that md leaves open.
func rendersNoteCells(md string, want []noteCell) bool {
	w := writeFormattedNote(md + "\n\nx")
	if w.exposed || w.openMath {
		return false
	}
	root, err := parseNoteHTML(w.String())
	if err != nil || len(root.kids) != 2 || root.kids[0].tag != "p" || root.kids[1].tag != "p" {
		return false
	}
	got, err := collectNoteCells(nil, root.kids[0].kids, noteMarks{})
	if err != nil {
		return false
	}
	got = cleanNoteCells(got)
	if len(got) != len(want) {
		return false
	}
	for i := 0; i < len(got); {
		end := i + 1
		for end < len(got) && got[end].href == got[i].href {
			end++
		}
		// An address that is plain text in Zotero may come back as a link.
		bare := got[i].href != "" && got[i].href == plainNoteText(got[i:end])
		for ; i < end; i++ {
			g, w := got[i], want[i]
			if isSpaceCell(g) && isSpaceCell(w) && (g.r == '\n') == (w.r == '\n') {
				g.r, g.strong, g.em = w.r, w.strong, w.em
			}
			if bare && w.href == "" {
				g.href = ""
			}
			g.href, w.href = noteURLEscaper.Replace(g.href), noteURLEscaper.Replace(w.href)
			if g != w {
				return false
			}
		}
	}
	return true
}

// noteMarkdownWriter writes one paragraph in one style.
type noteMarkdownWriter struct {
	strings.Builder
	noteStyle
	all []noteCell
}

// extent is the end of the range from i on that has the same value of a mark.
func (w *noteMarkdownWriter) extent(i, end int, same func(a, b noteMarks) bool) int {
	j := i + 1
	for j < end && same(w.all[i].noteMarks, w.all[j].noteMarks) {
		j++
	}
	return j
}

// write writes all[i:end] inside the open marks, widest mark first.
func (w *noteMarkdownWriter) write(i, end int, open noteMarks) {
	for i < end {
		c := w.all[i]
		next, inner := i, open
		take := func(j int, m noteMarks) {
			if j > next {
				next, inner = j, m
			}
		}
		if c.strong && !open.strong {
			m := open
			m.strong = true
			take(w.extent(i, end, func(a, b noteMarks) bool { return b.strong }), m)
		}
		if c.em && !open.em {
			m := open
			m.em = true
			take(w.extent(i, end, func(a, b noteMarks) bool { return b.em }), m)
		}
		if c.href != "" && open.href == "" {
			m := open
			m.href, m.title = c.href, c.title
			take(w.extent(i, end, func(a, b noteMarks) bool { return a.href == b.href && a.title == b.title }), m)
		}
		switch {
		case next == i && c.code:
			next = w.extent(i, end, func(a, b noteMarks) bool { return a == b })
			w.WriteString(noteCodeSpan(plainNoteText(w.all[i:next])))
		case next == i:
			next = w.extent(i, end, func(a, b noteMarks) bool { return a == b })
			w.text(i, next, open.href != "")
		case inner.strong != open.strong:
			w.WriteString("**")
			w.write(i, next, inner)
			w.WriteString("**")
		case inner.em != open.em:
			em := w.em
			if !open.strong && (i > 0 && w.all[i-1].strong || next < end && w.all[next].strong) {
				em = "_" // keeps it apart from the ** beside it
			}
			w.WriteString(em)
			w.write(i, next, inner)
			w.WriteString(em)
		default:
			w.link(i, next, inner)
		}
		i = next
	}
}

func (w *noteMarkdownWriter) link(i, end int, open noteMarks) {
	label := plainNoteText(w.all[i:end])
	// After "<" the address would be an autolink, which hides the "<".
	if !w.links && open.title == "" && label == open.href && bareNoteURLLen(label) == len(label) && (i == 0 || w.all[i-1].r != '<') {
		w.WriteString(escapeNoteEntities(label))
		return
	}
	w.WriteString("[")
	w.write(i, end, open)
	w.WriteString("](" + escapeNoteEntities(noteLinkDestination(open.href)))
	if open.title != "" {
		w.WriteString(` "` + escapeNoteEntities(markdownTitleEscaper.Replace(open.title)) + `"`)
	}
	w.WriteString(")")
}

// noteURLEscaper encodes what an address in Markdown cannot hold. Browsers
// encode these characters in the same way, so the address stays the same.
var noteURLEscaper = strings.NewReplacer(" ", "%20", "<", "%3C", ">", "%3E")

func noteLinkDestination(href string) string {
	href = strings.ReplaceAll(noteURLEscaper.Replace(href), `\`, `\\`)
	depth := 0
	for _, r := range href {
		if r == '(' {
			depth++
		} else if r == ')' {
			if depth--; depth < 0 {
				break
			}
		}
	}
	if depth != 0 {
		href = strings.NewReplacer("(", `\(`, ")", `\)`).Replace(href)
	}
	return href
}

// escapeNoteEntities keeps prose from being HTML or an entity in Obsidian;
// noteProse reverses it.
func escapeNoteEntities(s string) string {
	return markdownHTMLStart.ReplaceAllStringFunc(s, func(m string) string {
		if m[0] == '<' {
			return "&lt;" + m[1:]
		}
		return "&amp;" + m[1:]
	})
}

// literalBlockLen is the length of the block at the start of s that
// noteFenceParser keeps as text, or 0.
func literalBlockLen(s string) int {
	first, next := markdownLine(s, 0)
	if indent, _ := util.IndentWidth([]byte(first), 0); indent > 3 {
		return 0
	}
	if open := strings.TrimSpace(first); strings.HasPrefix(open, "$$") {
		if !noteMathCloses([]byte(open), []byte(s[next:]), 0) {
			return 0
		}
		line, _ := markdownLine(s[next:], strings.Index(s[next:], "$$"))
		return next + strings.Index(s[next:], "$$") + len(line)
	}
	m := noteInfoFence.FindStringSubmatch(strings.TrimSpace(first))
	if m == nil {
		return 0
	}
	marker := m[1] + m[2]
	for start := len(first) + 1; start < len(s); {
		line, next := markdownLine(s, start)
		if closesNoteFence([]byte(line), 0, marker) {
			return start + len(line)
		}
		start = next
	}
	return 0
}

// noteCodeSpan also pads code with a space at both ends, which CommonMark strips.
func noteCodeSpan(code string) string {
	if strings.HasPrefix(code, " ") && strings.HasSuffix(code, " ") && strings.TrimSpace(code) != "" {
		code = " " + code + " "
	}
	return markdownCodeSpan(code)
}

// noteLineMarker matches the start of a line that push would read as a list,
// quote or code fence; its last character takes the escape.
var noteLineMarker = regexp.MustCompile(`^(?:[-+*](?:[ \t\n]|$)|>|~~~|[0-9]{1,9}[.)](?:[ \t\n]|$))`)

// noteLiteralLinkText is a link that noteLinkParser keeps as text, in a form
// simple enough that no character of it needs an escape.
var noteLiteralLinkText = regexp.MustCompile("^!?\\[[^\\[\\]\\\\`*_\\n<$!]+\\]\\(([^()\\s<>\\\\]*)\\)")

// text writes characters without unopened marks.
func (w *noteMarkdownWriter) text(i, end int, inLabel bool) {
	s := plainNoteText(w.all[i:end])
	for at := 0; at < len(s); {
		r, size := utf8.DecodeRuneInString(s[at:])
		lineStart := i == 0 || w.all[i-1].r == '\n'
		if lineStart && unicode.IsSpace(r) && r != '\n' && (w.escape || w.links) {
			// Markdown drops spaces at the start of a line, but not these.
			for at < len(s) && (s[at] == ' ' || s[at] == '\t') {
				w.WriteRune('\u00a0')
				at++
				i++
			}
			if r == ' ' || r == '\t' {
				continue
			}
		}
		rest := s[at:]
		if lineStart && !inLabel && (!w.escape || w.tokens) {
			if n := literalBlockLen(rest); n > 0 {
				if strings.HasPrefix(strings.TrimSpace(rest), "$$") {
					w.WriteString(escapeNoteEntities(rest[:n]))
				} else {
					w.WriteString(rest[:n]) // code: Obsidian shows it as it is
				}
				at += n
				i += utf8.RuneCountInString(rest[:n])
				continue
			}
		}
		if r == '<' || r == '&' {
			// Escape this character only if the match starts here.
			if at := markdownHTMLStart.FindStringIndex(rest); at != nil && at[0] == 0 {
				rest = escapeNoteEntities(rest[:at[1]])
				w.WriteString(rest[:strings.IndexByte(rest, ';')+1])
			} else {
				w.WriteRune(r)
			}
			at++
			i++
			continue
		}
		if !w.escape {
			w.WriteRune(r)
			at += size
			i++
			continue
		}
		if w.tokens && !inLabel {
			n := noteTokenLen(rest)
			if m := noteLiteralLinkText.FindStringSubmatch(rest); n == 0 && m != nil && (r == '!' || !safeNoteLink(m[1])) {
				n = len(m[0])
			}
			if n == 0 && (i == 0 || !unicode.IsLetter(w.all[i-1].r) && !unicode.IsDigit(w.all[i-1].r)) {
				n = bareNoteURLLen(rest)
			}
			if n > 0 {
				w.WriteString(escapeNoteEntities(rest[:n]))
				at += n
				i += utf8.RuneCountInString(rest[:n])
				continue
			}
		}
		if lineStart {
			if m := noteLineMarker.FindString(rest); m != "" && r >= '0' && r <= '9' {
				digits := len(m) - len(strings.TrimLeft(m, "0123456789"))
				w.WriteString(rest[:digits] + `\` + rest[digits:digits+1])
				at += digits + 1
				i += digits + 1
				continue
			} else if m != "" {
				w.WriteString(`\`)
				w.WriteRune(r)
				at += size
				i++
				continue
			}
		}
		if w.needsEscape(i, r, rest[size:], s[:at], inLabel) {
			w.WriteString(`\`)
		}
		w.WriteRune(r)
		at += size
		i++
	}
}

func (w *noteMarkdownWriter) needsEscape(i int, r rune, after, before string, inLabel bool) bool {
	next := '\n'
	if i+1 < len(w.all) {
		next = w.all[i+1].r
	}
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	switch r {
	case '*', '`':
		return true
	case '_':
		return after == "" || before == "" || !word(next) || !word(w.all[i-1].r)
	case '\\':
		return after == "" || next == '\n' || next < utf8.RuneSelf && util.IsPunct(byte(next)) //nolint:gosec // G115: checked to be ASCII.
	case '[':
		line, _ := markdownLine(after, 0)
		return inLabel || !w.tokens || next == '[' || strings.HasSuffix(strings.TrimSpace(line), "]:")
	case ']':
		return inLabel || next == '('
	case '!':
		return after == "" || next == '['
	case '$', '@':
		return !w.tokens
	case '.':
		return !w.tokens && len(before) >= 3 && strings.EqualFold(before[len(before)-3:], "www")
	case ':':
		return !w.tokens && strings.HasPrefix(after, "//") && strings.HasSuffix(before, "http") ||
			!w.tokens && strings.HasPrefix(after, "//") && strings.HasSuffix(before, "https")
	}
	return false
}
