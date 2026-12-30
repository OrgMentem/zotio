// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// `vault pull` is the safe, fast-forward reverse of `vault push`.
// It brings remote Zotero child-note edits into the user-owned "## Notes" region,
// but ONLY when the local region is unchanged since the last sync (a clean
// fast-forward). If both sides changed it reports a conflict and merges nothing.
// It only pulls notes in the managed shape this CLI writes (marker-gated), and
// converts the note HTML back to Markdown with the inverse of the renderer that
// push last used for that note. Formatting added in the Zotero editor becomes
// Markdown, and a note with content Markdown cannot carry is not pulled.

package cli

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

func newVaultPullCmd(flags *rootFlags) *cobra.Command {
	var flagOut string
	cmd := &cobra.Command{
		Use:   "pull [--vault <dir>]",
		Short: "Bring remote Zotero child-note edits into the \"## Notes\" region (fast-forward)",
		Long: `Pull edits made to a managed Zotero child note back into the vault note's
"## Notes" region. This is fast-forward only: a note is updated only when its
local region is unchanged since the last sync. If both the local region and the
remote note changed, it is reported as a conflict and nothing is merged or
overwritten (resolve by hand, or 'vault resolve --keep-vault --allow-destructive'
to keep the vault copy). Only notes in the shape this CLI writes are pulled.

Pull previews by default and writes to the vault only under --yes; --dry-run
always wins over --yes. Each note write it plans (a pull or a conflict
artifact) counts as one change against --max-changes.`,
		Example: `  zotio vault pull --dry-run
  zotio vault pull --yes
  zotio vault pull --yes --vault ~/vault/refs`,
		Annotations: map[string]string{"mcp:read-only": "false"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			outDir, err := resolveVaultOutDir(flags, flagOut)
			if err != nil {
				return err
			}
			// .Apply is true only under --yes with no --dry-run, so preview
			// defaults to true and --dry-run always beats --yes.
			preview := !resolveMutationMode(flags).Apply
			run := func() error {
				return executeVaultPull(cmd, flags, outDir, preview)
			}
			if preview {
				return run()
			}
			return withVaultWriterLock(cmd, outDir, "pulling vault", run)
		},
	}
	cmd.Flags().StringVar(&flagOut, "vault", "", "Vault directory (overrides [vault].root + notes_dir from config)")
	return cmd
}

func executeVaultPull(cmd *cobra.Command, flags *rootFlags, outDir string, preview bool) error {
	set, err := loadVaultNoteSetFor(flags, outDir)
	if err != nil {
		return err
	}
	notes := set.notes
	c, err := flags.newWriteClient()
	if err != nil {
		return err
	}
	c.DryRun = false // pull gates the local write on preview; remote reads must be live
	// The library the resolved client reads, as for push: a Web base naming a
	// group owns that group's notes with or without --group.
	targetLib := vaultPushTargetLibrary(c)
	// A note of another library, or one whose library cannot be proven in a
	// vault shared between libraries, is never read or rewritten here.
	scope := set.scope(targetLib)

	// Classify every note once, caching whatever getNote() returned per note
	// in remotes. The apply pass below reuses that cache instead of
	// re-fetching: each candidate note gets exactly one live GET per run, and
	// a write can only ever be applied against the remote state CheckGates
	// already counted — never a fresher read that moved mid-run.
	remotes := make([]*remoteNoteState, len(notes))
	results := make([]pushResult, 0, len(notes))
	for i, n := range notes {
		remotes[i] = &remoteNoteState{}
		if why := scope.refusal(n.id); why != "" {
			results = append(results, pushResult{File: filepath.Base(n.path), ItemKey: n.itemKey, NoteKey: n.state.NoteKey, Status: "skipped", Note: why})
			continue
		}
		results = append(results, pullOne(c, outDir, targetLib, n, flags, true, remotes[i]))
	}
	// Gate on the writes this run actually plans (pulls and conflict
	// artifacts) before touching disk. A preview evaluates the same gate so it
	// predicts what apply would refuse.
	writes := 0
	for _, r := range results {
		if r.Status == "would_pull" || r.Status == "would_conflict" {
			writes++
		}
	}
	ops := make([]mutation.Op, writes)
	for i := range ops {
		ops[i] = mutation.Op{
			ID:      fmt.Sprintf("vault-pull-%d", i),
			Kind:    "vault_note_write",
			Changes: []mutation.Change{{Field: "note"}},
		}
	}
	if gateErr := vaultGateFailure(cmd, flags, "vault_pull", ops); gateErr != nil {
		return gateErr
	}
	if !preview {
		// Repeat the pass to apply the gated writes.
		applied := make([]pushResult, 0, len(notes))
		for i, n := range notes {
			switch results[i].Status {
			case "would_pull", "would_conflict":
				// These are the only statuses that reach a write below;
				// apply against the exact remote state classified above,
				// not a second fetch.
				res := pullOne(c, outDir, targetLib, n, flags, false, remotes[i])
				if res.Status == "converged" || res.Status == "pulled" {
					res = clearSolvedConflicts(outDir, n, res)
				}
				applied = append(applied, res)
			default:
				// Nothing to apply differently: reuse the classify result
				// verbatim rather than re-fetching a note that will not be
				// written to.
				applied = append(applied, results[i])
			}
		}
		results = applied
	}
	return printVaultWriteReport(cmd, results, outDir, flags, preview, "Pulled", "Would pull")
}

// remoteNoteState caches a single getNote() result for a note so the classify
// pass (which fetches) and a later apply pass for the same note (which
// reuses it) share exactly one live GET instead of two independent ones.
type remoteNoteState struct {
	fetched bool
	ver     int
	html    string
}

// pullOne runs the per-note fast-forward pull state machine. preview reports
// what would happen without writing to the vault. remote, when provided,
// caches the getNote() result across the two passes over the same note: a
// call that finds remote.fetched already true reuses remote.ver/remote.html
// instead of issuing another GET, so a note is fetched from Zotero at most
// once per run and the apply pass can never diverge from what was gated.
func pullOne(c *client.Client, outDir, targetLib string, n *pushNote, flags *rootFlags, preview bool, remote ...*remoteNoteState) pushResult {
	res := pushResult{File: filepath.Base(n.path), ItemKey: n.itemKey, NoteKey: n.state.NoteKey}

	if n.state.NoteKey == "" {
		res.Status = "skipped"
		res.Note = "never pushed; nothing to pull"
		return res
	}
	if why := vaultLibraryMismatch(n, targetLib); why != "" {
		res.Status = "skipped"
		res.Note = why
		return res
	}
	if !n.hasRegion {
		res.Status = "skipped"
		res.Note = "no notes region; run 'vault sync' first"
		return res
	}

	var rs *remoteNoteState
	if len(remote) > 0 {
		rs = remote[0]
	}

	var liveVer int
	var liveHTML string
	if rs != nil && rs.fetched {
		liveVer, liveHTML = rs.ver, rs.html
	} else {
		var err error
		liveVer, liveHTML, err = getNote(c, n.state.NoteKey, n.itemKey, n.library)
		if err != nil {
			if apiStatus(err) == 404 {
				res.Status = "remote_deleted"
				res.Note = "child note missing remotely; nothing to pull"
				return res
			}
			res.Status = "failed"
			res.Note = pushErr(err, flags)
			return res
		}
		if rs != nil {
			rs.fetched = true
			rs.ver = liveVer
			rs.html = liveHTML
		}
	}
	landed := n.isPendingWrite(liveHTML)
	recorded := !landed && liveVer != n.state.NoteVersion && sha256hex(liveHTML) == n.state.RemoteHash
	if !recorded && (liveVer != n.state.NoteVersion || n.state.PendingRemoteHash != "") {
		if srcHash, renderer, ok := recoveredPushSource(n, liveHTML, false); ok {
			if preview {
				res.Status = "would_pull"
				res.Note = "recover the baseline of an earlier push; keep local notes"
				return res
			}
			return convergeNote(n, res, liveVer, liveHTML, srcHash, renderer)
		}
	}
	if liveVer == n.state.NoteVersion {
		res.Status = "unchanged"
		return res
	}
	// The body is the recorded one: only metadata moved, such as a tag.
	if recorded {
		if preview {
			res.Status = "would_pull"
			res.Note = "record the new note version; keep local notes"
			return res
		}
		return convergeNote(n, res, liveVer, liveHTML, n.state.SourceHash, n.state.Renderer)
	}

	// Remote moved. A clean fast-forward is only safe when the local region has
	// not changed since the last sync; otherwise both sides diverged. An older
	// push that could not carry the region's whitespace counts as divergence:
	// its remote body would flatten the local text.
	why := ""
	switch {
	case !n.unchangedSince(n.state.SourceHash):
		why = "local and remote both changed"
	case n.olderRenderLostSpaces():
		why = "remote changed, and the earlier push could not carry the indentation or repeated spaces of the local notes"
	case isManagedNoteHTML(liveHTML):
		if _, _, err := n.readRemote(liveHTML); errors.Is(err, errUnknownNoteRenderer) {
			why = err.Error()
		}
	}
	if why != "" {
		res.Status = "would_conflict"
		res.Note = why
		if !preview {
			artifact, werr := writeConflictArtifact(outDir, n, liveVer, liveHTML)
			res.Status = "conflict"
			if werr != nil {
				res.Note = why + "; failed to write conflict artifact: " + werr.Error()
			} else {
				res.Note = why + "; see " + filepath.Base(artifact) + " (keep vault: " + vaultResolveCommand(n, "--keep-vault --allow-destructive") +
					"; keep remote: " + vaultResolveCommand(n, "--keep-remote --allow-destructive") + ")"
			}
		}
		return res
	}

	if !isManagedNoteHTML(liveHTML) {
		res.Status = "skipped"
		res.Note = "remote note is not in the managed shape; not pulling foreign HTML"
		return res
	}

	newRegion, renderer, err := n.readRemote(liveHTML)
	if err != nil {
		res.Status = "skipped"
		res.Note = err.Error() + "; not pulling"
		return res
	}
	if preview {
		res.Status = "would_pull"
		return res
	}
	st := pushState{
		Schema:      noteStateSchema,
		NoteKey:     n.state.NoteKey,
		NoteVersion: liveVer,
		SourceHash:  sha256hex(strings.TrimSpace(newRegion)),
		RemoteHash:  sha256hex(liveHTML),
		Renderer:    renderer,
	}
	if aerr := applyPulledRegion(n.path, newRegion, sha256hex(strings.TrimSpace(n.region)), st); aerr != nil {
		res.Status = "failed"
		res.Note = aerr.Error()
		if errors.Is(aerr, errVaultFileBusy) {
			res.Status = "conflict"
			res.Note = "vault notes changed during pull; nothing overwritten; retry vault pull after saving local edits"
		}
		return res
	}
	res.Status = "pulled"
	return res
}

// olderRenderLostSpaces reports whether the baseline was rendered before
// whitespace was carried and the region has whitespace that render lost.
func (n *pushNote) olderRenderLostSpaces() bool {
	if n.state.Renderer == vaultRenderer || n.state.Renderer == vaultMarkdownRenderer {
		return false
	}
	for _, line := range strings.Split(strings.TrimRight(n.region, " \t\n"), "\n") {
		if strings.TrimSpace(line) != "" && encodeNoteSpaces(line) != line {
			return true
		}
	}
	return false
}

// noteWrapperOpen is the element the Zotero editor saves a note inside:
// buildToHTML in zotero/note-editor wraps the content in
// <div data-schema-version="N">, with data-citation-items before it when the
// note cites.
var noteWrapperOpen = regexp.MustCompile(`^<div(?: [^<>]*)? data-schema-version="\d+"[^<>]*>`)

// noteBody returns noteHTML without the editor's wrapper.
func noteBody(noteHTML string) string {
	body := strings.TrimSpace(noteHTML)
	if open := noteWrapperOpen.FindString(body); open != "" && strings.HasSuffix(body, "</div>") {
		return strings.TrimSpace(body[len(open) : len(body)-len("</div>")])
	}
	return body
}

// isManagedNoteHTML reports whether the note was written by this CLI (so pull
// only ever rewrites a vault region from a note it owns, never arbitrary HTML).
func isManagedNoteHTML(noteHTML string) bool {
	return strings.HasPrefix(noteBody(noteHTML), "<h1>Obsidian notes —")
}

// applyPulledRegion replaces the user notes region with newRegion and updates the
// hidden state, in a single atomic compare-before-replace write. The fresh
// region must still match the source hash that authorized this replacement.
func applyPulledRegion(path, newRegion, sourceHash string, st pushState) error {
	data, err := readVaultFile(path)
	if err != nil || data == nil {
		return fmt.Errorf("reading note for pull: %w", err)
	}
	region, ok := extractNotesRegion(string(data))
	if !ok {
		return fmt.Errorf("notes region markers not found")
	}
	if sha256hex(strings.TrimSpace(region)) != sourceHash {
		return errVaultFileBusy
	}
	body, ok := replaceNotesRegion(string(data), newRegion)
	if !ok {
		return fmt.Errorf("notes region markers not found")
	}
	body = replaceOrInsertStateComment(body, st)
	return atomicReplace(path, data, []byte(body))
}

// replaceNotesRegion swaps the content between the notes markers for newRegion,
// keeping the markers themselves and the file's line ending.
func replaceNotesRegion(body, newRegion string) (string, bool) {
	bi := strings.Index(body, vaultNotesBegin)
	if bi < 0 {
		return body, false
	}
	after := bi + len(vaultNotesBegin)
	rel := strings.Index(body[after:], vaultNotesEnd)
	if rel < 0 {
		return body, false
	}
	endAbs := after + rel
	region := "\n" + strings.Trim(newRegion, "\n") + "\n"
	if strings.Contains(body, "\r\n") {
		region = strings.ReplaceAll(region, "\n", "\r\n")
	}
	return body[:after] + region + body[endAbs:], true
}

// noteNode is one element or, when tag is "", one run of text.
type noteNode struct {
	tag   string
	attrs []xml.Attr
	text  string
	kids  []*noteNode
}

func (n *noteNode) attr(name string) string {
	for _, a := range n.attrs {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func (n *noteNode) textContent() string {
	if n.tag == "br" {
		return "\n"
	}
	var b strings.Builder
	b.WriteString(n.text)
	for _, k := range n.kids {
		b.WriteString(k.textContent())
	}
	return b.String()
}

// noteMaxDepth bounds the recursion over a note's elements. The body comes from
// the server, and no list or quote a person writes nests this deep.
const noteMaxDepth = 100

func parseNoteHTML(body string) (*noteNode, error) {
	d := xml.NewDecoder(strings.NewReader("<body>" + body + "</body>")) //nolint:gosec // G709: read token by token into plain nodes; encoding/xml loads no external entities.
	d.Strict = false
	d.AutoClose = xml.HTMLAutoClose
	d.Entity = xml.HTMLEntity
	root := &noteNode{}
	stack := []*noteNode{root}
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parsing note HTML: %w", err)
		}
		parent := stack[len(stack)-1]
		switch t := tok.(type) {
		case xml.StartElement:
			el := &noteNode{tag: strings.ToLower(t.Name.Local), attrs: t.Attr}
			parent.kids = append(parent.kids, el)
			stack = append(stack, el)
			if len(stack) > noteMaxDepth {
				return nil, errNoteNotMarkdown
			}
		case xml.EndElement:
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			parent.kids = append(parent.kids, &noteNode{text: string(t)})
		}
	}
	return root.kids[0], nil
}

// htmlNoteToMarkdown converts a managed Zotero note back to Markdown: the
// verbatim paragraphs push renders, plus the formatting the Zotero editor adds.
// It drops only the managed title and ownership lines, and refuses content that
// Markdown cannot carry. Text that could start HTML or an entity is escaped:
// remote note content is never trusted to supply executable Markdown HTML. Code
// is not escaped, because Markdown shows it literally.
func htmlNoteToMarkdown(noteHTML string) (string, error) {
	root, err := parseNoteHTML(noteBody(noteHTML))
	if err != nil {
		return "", err
	}
	md, err := noteReader{}.blocks(withoutManagedHeader(root.kids))
	if err != nil {
		return "", err
	}
	return escapeMarkdownHTML(decodeNoteSpaces(md)), nil
}

// formattedNoteToMarkdown is htmlNoteToMarkdown for a note that the Markdown
// renderer wrote: rendering its result again gives the same note, except that
// headings, rules and strikethrough stay as their Markdown text.
func formattedNoteToMarkdown(noteHTML string) (string, error) {
	root, err := parseNoteHTML(noteBody(noteHTML))
	if err != nil {
		return "", err
	}
	md, err := noteReader{formatted: true}.blocks(withoutManagedHeader(root.kids))
	if err != nil {
		return "", err
	}
	if writeFormattedNote(md).comment {
		return "", fmt.Errorf("%w (code with HTML inside or next to a %%%% comment, which Obsidian could run)", errNoteNotMarkdown)
	}
	return md, nil
}

// errUnknownNoteRenderer refuses a body whose literal and formatted text cannot
// be told apart.
var errUnknownNoteRenderer = errors.New("an unfinished push may have changed how the note is formatted, and the note was edited in Zotero since, so its text could be literal or Markdown")

// readRemote converts the live note body with the inverse of the renderer that
// wrote it, whatever push is configured to use now. It returns that renderer.
func (n *pushNote) readRemote(liveHTML string) (region, renderer string, err error) {
	renderer, known := n.bodyRenderer(liveHTML)
	if !known {
		// Most notes have no text that the two inverses read differently. Their
		// text is safe to take, but it does not say which renderer wrote it.
		region, err = formattedNoteToMarkdown(liveHTML)
		if verbatim, verr := htmlNoteToMarkdown(liveHTML); err == nil && (verr != nil || verbatim != region) {
			return "", "", errUnknownNoteRenderer
		}
		return region, vaultUnknownRenderer, err
	}
	if renderer == vaultMarkdownRenderer {
		region, err = formattedNoteToMarkdown(liveHTML)
	} else {
		region, err = htmlNoteToMarkdown(liveHTML)
	}
	return region, renderer, err
}

func isBlankText(n *noteNode) bool {
	return n.tag == "" && strings.Trim(n.text, " \t\r\n") == ""
}

// withoutManagedHeader drops the title heading and ownership paragraph that
// push writes first. Look-alike paragraphs anywhere else are the user's.
func withoutManagedHeader(nodes []*noteNode) []*noteNode {
	next := func() *noteNode {
		for len(nodes) > 0 && isBlankText(nodes[0]) {
			nodes = nodes[1:]
		}
		if len(nodes) == 0 {
			return nil
		}
		return nodes[0]
	}
	if n := next(); n != nil && n.tag == "h1" && strings.HasPrefix(n.textContent(), "Obsidian notes —") {
		nodes = nodes[1:]
	}
	if n := next(); n != nil && n.tag == "p" && len(n.kids) == 1 && n.kids[0].tag == "em" && n.textContent() == vaultNoteOwnerLine {
		nodes = nodes[1:]
	}
	return nodes
}

var errNoteNotMarkdown = errors.New("the note has content that Markdown cannot carry")

func notMarkdown(n *noteNode) error {
	return fmt.Errorf("%w (<%s>)", errNoteNotMarkdown, n.tag)
}

// hasNoteLayout reports the alignment, indent and direction the Zotero editor
// puts on blocks. Markdown has no form for them.
func hasNoteLayout(n *noteNode) bool {
	for _, a := range n.attrs {
		switch a.Name.Local {
		case "style", "data-indent", "dir", "align":
			return true
		}
	}
	return false
}

func layoutNotMarkdown(n *noteNode) error {
	return fmt.Errorf("%w (alignment, indent or direction on <%s>)", errNoteNotMarkdown, n.tag)
}

func isNoteBlock(n *noteNode) bool {
	switch n.tag {
	case "p", "h1", "h2", "h3", "h4", "h5", "h6", "ul", "ol", "blockquote", "pre", "hr", "div":
		return true
	}
	return false
}

// markdownBlock is one block; list marks a list, which sits tight under the
// text of its list item.
type markdownBlock struct {
	text string
	list bool
}

// noteReader converts note blocks to Markdown. A formatted reader is the inverse
// of the Markdown renderer: it escapes text that push would read as Markdown.
type noteReader struct{ formatted bool }

func (nr noteReader) blocks(nodes []*noteNode) (string, error) {
	blocks, err := nr.collect(nil, nodes)
	if err != nil {
		return "", err
	}
	return joinMarkdownBlocks(blocks, false), nil
}

// joinMarkdownBlocks separates blocks by one blank line. An empty block (an
// empty paragraph in Zotero) adds one more.
func joinMarkdownBlocks(blocks []markdownBlock, tightLists bool) string {
	var b strings.Builder
	empty := 0
	for _, block := range blocks {
		if block.text == "" {
			empty++
			continue
		}
		if b.Len() > 0 {
			if tightLists && block.list && empty == 0 {
				b.WriteString("\n")
			} else {
				b.WriteString("\n\n" + strings.Repeat("\n", empty))
			}
		}
		empty = 0
		b.WriteString(block.text)
	}
	return b.String()
}

// inline converts the content of one paragraph. prefix is text before it that
// the paragraph does not have in Zotero, such as the marker of a heading.
func (nr noteReader) inline(prefix string, nodes []*noteNode) (string, error) {
	if !nr.formatted {
		text, err := markdownInline(nodes)
		return prefix + text, err
	}
	cells, err := collectNoteCells(nil, nodes, noteMarks{})
	if err != nil {
		return "", err
	}
	return formattedParagraph(append(noteCells(prefix, noteMarks{}), cleanNoteCells(cells)...))
}

func (nr noteReader) collect(blocks []markdownBlock, nodes []*noteNode) ([]markdownBlock, error) {
	var run []*noteNode // inline content outside any block element
	var list *noteNode  // the block before this one, when it was a list
	marker := 0
	flush := func() error {
		text, err := nr.inline("", run)
		run = nil
		if text = strings.Trim(text, "\n"); strings.TrimSpace(text) != "" {
			blocks = append(blocks, markdownBlock{text: text})
			list = nil
		}
		return err
	}
	for _, n := range nodes {
		if !isNoteBlock(n) {
			run = append(run, n)
			continue
		}
		if err := flush(); err != nil {
			return nil, err
		}
		if hasNoteLayout(n) {
			return nil, layoutNotMarkdown(n)
		}
		var text string
		var err error
		switch n.tag {
		case "div":
			if len(n.attrs) > 0 {
				return nil, notMarkdown(n)
			}
			list = nil
			if blocks, err = nr.collect(blocks, n.kids); err != nil {
				return nil, err
			}
			continue
		case "p":
			text, err = nr.inline("", n.kids)
			if text = strings.Trim(text, "\n"); strings.TrimSpace(text) == "" {
				text = ""
			}
		case "ul", "ol":
			// CommonMark joins two lists in a row unless their markers differ.
			if nr.formatted && list != nil && list.tag == n.tag {
				marker = 1 - marker
			} else {
				marker = 0
			}
			text, err = nr.list(n, marker)
		case "blockquote":
			if text, err = nr.blocks(n.kids); err == nil {
				lines := strings.Split(text, "\n")
				for i, line := range lines {
					if line == "" {
						lines[i] = ">"
					} else {
						lines[i] = "> " + line
					}
				}
				text = strings.Join(lines, "\n")
			}
		case "pre":
			text, err = nr.pre(n)
		case "hr":
			text = "---"
		default: // h1-h6
			text, err = nr.heading(n)
		}
		if err != nil {
			return nil, err
		}
		isList := n.tag == "ul" || n.tag == "ol"
		if isList {
			list = n
		} else if text != "" {
			list = nil
		}
		// A list that cannot interrupt a paragraph needs the blank line, and so
		// does one that could close math in the text before it.
		tight := isList && (!nr.formatted || interruptingList.MatchString(text) &&
			(len(blocks) == 0 || !strings.Contains(blocks[len(blocks)-1].text, "$$")))
		blocks = append(blocks, markdownBlock{text: text, list: tight})
	}
	return blocks, flush()
}

func (nr noteReader) heading(n *noteNode) (string, error) {
	marker := strings.Repeat("#", int(n.tag[1]-'0')) + " "
	if !nr.formatted {
		text, err := markdownInline(n.kids)
		return marker + strings.ReplaceAll(strings.Trim(text, "\n"), "\n", " "), err
	}
	cells, err := collectNoteCells(nil, n.kids, noteMarks{})
	if err != nil {
		return "", err
	}
	cells = cleanNoteCells(cells)
	for i := range cells {
		if cells[i].r == '\n' {
			cells[i].r = ' '
		}
	}
	return formattedParagraph(append(noteCells(marker, noteMarks{}), cells...))
}

// interruptingList matches a list that CommonMark also starts without a blank
// line after a paragraph.
var interruptingList = regexp.MustCompile(`^(?:[-*]|1[.)]) \S`)

// list writes a list with one of the two markers that Markdown has for it.
func (nr noteReader) list(list *noteNode, marker int) (string, error) {
	bullet, delimiter := "- ", ". "
	if marker > 0 {
		bullet, delimiter = "* ", ") "
	}
	number := 1
	if start, err := strconv.Atoi(list.attr("start")); err == nil && (!nr.formatted || start >= 0 && start < 1e9) {
		number = start
	}
	var items []string
	for _, li := range list.kids {
		if isBlankText(li) {
			continue
		}
		if li.tag != "li" {
			return "", notMarkdown(list)
		}
		if hasNoteLayout(li) {
			return "", layoutNotMarkdown(li)
		}
		blocks, err := nr.collect(nil, li.kids)
		if err != nil {
			return "", err
		}
		marker := bullet
		if list.tag == "ol" {
			marker = strconv.Itoa(number) + delimiter
			if number < 999_999_999 || !nr.formatted { // Markdown reads nine digits
				number++
			}
		}
		content := joinMarkdownBlocks(blocks, true)
		if first, _, _ := strings.Cut(content, "\n"); nr.formatted && noteBreakLine.MatchString(marker+first) {
			// "- ---" is a rule and not an item, and so is "- - -".
			if strings.Contains(first, " ") || len(first) == 1 {
				content = "\n" + content
			} else {
				content = `\` + content
			}
		}
		lines := strings.Split(content, "\n")
		for i := 1; i < len(lines); i++ {
			if lines[i] != "" {
				lines[i] = strings.Repeat(" ", len(marker)) + lines[i]
			}
		}
		if lines[0] == "" {
			marker = strings.TrimRight(marker, " ")
		}
		items = append(items, strings.TrimRight(marker+strings.Join(lines, "\n"), " "))
	}
	return strings.Join(items, "\n"), nil
}

func (nr noteReader) pre(pre *noteNode) (string, error) {
	for _, k := range pre.kids {
		if k.tag != "" && k.tag != "br" {
			return "", notMarkdown(k)
		}
	}
	code := pre.textContent()
	if !nr.formatted || pre.attr("class") == "math" {
		code = strings.TrimSuffix(code, "\n")
	}
	if pre.attr("class") == "math" {
		if nr.formatted {
			return formattedParagraph(cleanNoteCells(noteCells(code, noteMarks{})))
		}
		return code, nil // already delimited by $$
	}
	return strings.TrimSuffix(markdownFence("", code+"\n"), "\n"), nil
}

// noteInlineKind names what an inline node means to Markdown, or returns "" for
// one that Markdown cannot carry. "span" has no formatting of its own.
func noteInlineKind(n *noteNode) string {
	switch n.tag {
	case "":
		return "text"
	case "br", "code", "a":
		return n.tag
	case "strong", "b":
		return "strong"
	case "em", "i":
		return "em"
	case "s", "del", "strike":
		return "strike"
	case "span":
		if strings.TrimSuffix(strings.ReplaceAll(n.attr("style"), " ", ""), ";") == "text-decoration:line-through" {
			return "strike"
		}
		if len(n.attrs) == 0 || (len(n.attrs) == 1 && n.attr("class") == "math") {
			return "span"
		}
	}
	return ""
}

func markdownInline(nodes []*noteNode) (string, error) {
	var b strings.Builder
	for _, n := range nodes {
		kind := noteInlineKind(n)
		if kind == "text" {
			b.WriteString(n.text)
			continue
		}
		if kind == "br" {
			b.WriteString("\n")
			continue
		}
		inner, err := markdownInline(n.kids)
		if err != nil {
			return "", err
		}
		switch kind {
		case "strong":
			inner = wrapMarkdown("**", inner)
		case "em":
			inner = wrapMarkdown("*", inner)
		case "strike":
			inner = wrapMarkdown("~~", inner)
		case "code":
			inner = markdownCodeSpan(n.textContent())
		case "a":
			if inner, err = markdownLink(n, inner); err != nil {
				return "", err
			}
		case "span":
		default:
			return "", notMarkdown(n)
		}
		b.WriteString(inner)
	}
	return b.String(), nil
}

// wrapMarkdown puts the delimiter around the text, leaving outer whitespace
// outside: CommonMark does not open or close emphasis next to a space.
func wrapMarkdown(delim, s string) string {
	core := strings.TrimSpace(s)
	if core == "" {
		return s
	}
	start := strings.Index(s, core)
	return s[:start] + delim + core + delim + s[start+len(core):]
}

func markdownCodeSpan(code string) string {
	fence := "`"
	for strings.Contains(code, fence) {
		fence += "`"
	}
	if strings.HasPrefix(code, "`") || strings.HasSuffix(code, "`") {
		code = " " + code + " "
	}
	return fence + code + fence
}

var (
	markdownURLEscaper   = strings.NewReplacer(" ", "%20", "(", "%28", ")", "%29", "<", "%3C", ">", "%3E", "\n", "%0A")
	markdownTitleEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", " ")
)

func markdownLink(a *noteNode, label string) (string, error) {
	href := a.attr("href")
	if !safeNoteLink(href) {
		return "", notMarkdown(a)
	}
	title := a.attr("title")
	if label == href && title == "" && !strings.ContainsAny(href, " <>") {
		return href, nil
	}
	dest := markdownURLEscaper.Replace(href)
	if title != "" {
		dest += ` "` + markdownTitleEscaper.Replace(title) + `"`
	}
	return "[" + strings.NewReplacer("[", `\[`, "]", `\]`).Replace(label) + "](" + dest + ")", nil
}

// markdownHTMLStart matches the only text CommonMark can read as HTML: a "<"
// that can open a tag, comment or autolink, and an "&" that forms an entity.
var markdownHTMLStart = regexp.MustCompile(`<[A-Za-z/!?]|&(?:#[0-9]+|#[xX][0-9A-Fa-f]+|[A-Za-z][A-Za-z0-9]*);`)

// escapeMarkdownHTML prevents text decoded from remote HTML from becoming an
// HTML tag or entity when Obsidian parses the resulting Markdown. Everything
// else stays as typed, so quotes, callouts and "R&D" keep working, and so does
// code, which Markdown shows literally.
func escapeMarkdownHTML(s string) string {
	return mapOutsideMarkdownCode(s, escapeNoteEntities)
}

var markdownHTMLEntityUnescaper = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">")

// unescapeMarkdownHTML reverses exactly the entity transport form emitted by
// escapeMarkdownHTML. It intentionally leaves other named entities untouched:
// a vault author who wrote "&copy;" means those literal characters.
func unescapeMarkdownHTML(s string) string {
	return mapOutsideMarkdownCode(s, markdownHTMLEntityUnescaper.Replace)
}

// fenceOpening matches an opening fence that certainly opens a code block: at
// column 0, with at most a language word.
var fenceOpening = regexp.MustCompile("^(```+|~~~+)[A-Za-z0-9_+.-]*[ \t]*$")

// mapOutsideMarkdownCode applies f to s except to code, which Markdown shows
// literally. Text wrongly taken for code is live remote HTML, while text wrongly
// taken for prose only shows an entity, so this is an allow list and not a
// Markdown parser. It keeps a fence at column 0, and a one-line code span after
// nothing but ordinary prose and kept spans in its paragraph. Its decisions must
// not depend on what escape and unescape change, so that both directions select
// the same text.
func mapOutsideMarkdownCode(s string, f func(string) string) string {
	var out strings.Builder
	done := 0 // s[:done] is already written
	keep := func(from, to int) {
		out.WriteString(f(s[done:from]))
		out.WriteString(s[from:to])
		done = to
	}
	plain := true // nothing in this paragraph can consume a later backtick
	prev, line := "", ""
	for start, next := 0, 0; start < len(s); start = next {
		var end int
		prev = line
		line, end = markdownLine(s, start)
		next = end
		if strings.Trim(line, " \t") == "" {
			plain = true
			continue
		}
		// A lone CR hides a line break; math and comment blocks hide the
		// block structure that follows.
		if strings.Contains(line, "\r") || strings.Contains(line, "$$") || strings.Contains(line, "%%") {
			break
		}
		if m := fenceOpening.FindStringSubmatch(line); m != nil {
			closed := markdownFenceEnd(s, end, m[1])
			// Some renderers read a fence below "[label]:" as the link address.
			if closed < 0 || strings.HasSuffix(strings.TrimRight(prev, " \t"), "]:") {
				break
			}
			keep(start, closed)
			next, plain = closed, true
			continue
		}
		// Any other line that may open a fence, indented or inside a list or
		// quote, leaves the pairing of later fences unknown.
		opener := strings.TrimLeftFunc(line, func(r rune) bool {
			return unicode.IsSpace(r) || strings.ContainsRune(">-+*.)0123456789", r)
		})
		if strings.HasPrefix(opener, "```") || strings.HasPrefix(opener, "~~~") {
			break
		}
		for i := 0; plain && i < len(line); {
			if line[i] == '`' {
				n := markdownCodeSpanLen(line[i:])
				// A table row splits at '|' before it pairs backticks.
				if n == 0 || strings.Contains(line[i:i+n], "|") {
					plain = false
					break
				}
				keep(start+i, start+i+n)
				i += n
				continue
			}
			r, size := utf8.DecodeRuneInString(line[i:])
			plain = unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(" .,;:!?'\"()-_*", r)
			// A bare "www." link swallows the backticks that follow it.
			if i >= 3 && strings.EqualFold(line[i-3:i+size], "www.") {
				plain = false
			}
			i += size
		}
	}
	if done == 0 {
		return f(s)
	}
	out.WriteString(f(s[done:]))
	return out.String()
}

// markdownLine returns the line of s that begins at start, without its line
// ending, and the offset of the next line.
func markdownLine(s string, start int) (string, int) {
	line, next := s[start:], len(s)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line, next = line[:i], start+i+1
	}
	return strings.TrimSuffix(line, "\r"), next
}

// markdownCodeSpanLen is the length of the code span at the start of s, which
// begins with a backtick, or 0 when no run of the same length closes it.
func markdownCodeSpanLen(s string) int {
	n := len(s) - len(strings.TrimLeft(s, "`"))
	for i := n; i < len(s); {
		j := strings.IndexByte(s[i:], '`')
		if j < 0 {
			break
		}
		i += j
		m := len(s[i:]) - len(strings.TrimLeft(s[i:], "`"))
		if m == n {
			return i + n
		}
		i += m
	}
	return 0
}

// markdownFenceEnd returns the offset after the line that closes the fence
// opened by marker, searching from start. It returns -1 when no line certainly
// does: the fence is unclosed, or a line that only some renderers may take for
// the closing fence, such as an indented one, comes first.
func markdownFenceEnd(s string, start int, marker string) int {
	for start < len(s) {
		line, next := markdownLine(s, start)
		start = next
		if strings.Contains(line, "\r") {
			break
		}
		run := strings.TrimSpace(line)
		if len(run) >= len(marker) && strings.Trim(run, marker[:1]) == "" {
			if strings.TrimRight(line, " \t") != run {
				break
			}
			return next
		}
	}
	return -1
}
