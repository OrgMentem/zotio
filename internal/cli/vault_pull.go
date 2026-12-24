// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// `vault pull` is the safe, fast-forward reverse of `vault push`.
// It brings remote Zotero child-note edits into the user-owned "## Notes" region,
// but ONLY when the local region is unchanged since the last sync (a clean
// fast-forward). If both sides changed it reports a conflict and merges nothing.
// It only pulls notes in the managed shape this CLI writes (marker-gated), and
// converts the note HTML back to text conservatively — the verbatim push renderer
// round-trips losslessly; externally-added rich formatting degrades to plain text.

package cli

import (
	"errors"
	"fmt"
	"html"
	"path/filepath"
	"regexp"
	"strings"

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
	set, err := loadVaultNoteSet(outDir)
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
				applied = append(applied, pullOne(c, outDir, targetLib, n, flags, false, remotes[i]))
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
	if liveVer != n.state.NoteVersion || n.state.PendingRemoteHash != "" {
		if srcHash, ok := recoveredPushSource(n, liveHTML); ok {
			if preview {
				res.Status = "would_pull"
				res.Note = "recover the baseline of an earlier push; keep local notes"
				return res
			}
			return convergeNote(n, res, liveVer, liveHTML, srcHash)
		}
	}
	if liveVer == n.state.NoteVersion {
		res.Status = "unchanged"
		return res
	}

	// Remote moved. A clean fast-forward is only safe when the local region has
	// not changed since the last sync; otherwise both sides diverged.
	if sha256hex(strings.TrimSpace(n.region)) != n.state.SourceHash {
		res.Status = "would_conflict"
		res.Note = "local and remote both changed"
		if !preview {
			artifact, werr := writeConflictArtifact(outDir, n, liveVer, liveHTML)
			res.Status = "conflict"
			if werr != nil {
				res.Note = "local and remote both changed; failed to write conflict artifact: " + werr.Error()
			} else {
				res.Note = "local and remote both changed; see " + filepath.Base(artifact) + " (keep vault: " + vaultResolveCommand(n, "--keep-vault --allow-destructive") +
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

	newRegion := htmlNoteToMarkdown(liveHTML)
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
		Renderer:    vaultRenderer,
	}
	if aerr := applyPulledRegion(n.path, newRegion, n.state.SourceHash, st); aerr != nil {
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

// isManagedNoteHTML reports whether the note was written by this CLI (so pull
// only ever rewrites a vault region from a note it owns, never arbitrary HTML).
func isManagedNoteHTML(noteHTML string) bool {
	return strings.HasPrefix(strings.TrimSpace(noteHTML), "<h1>Obsidian notes —")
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
// keeping the markers themselves.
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
	return body[:after] + "\n" + strings.Trim(newRegion, "\n") + "\n" + body[endAbs:], true
}

var managedTitle = regexp.MustCompile(`^<h1>Obsidian notes —[^<]*</h1>`)

// htmlNoteToMarkdown converts a managed Zotero note's HTML back to safe
// Markdown text. It reverses the paragraph-verbatim renderer (block tags ->
// blank lines, <br> -> newline, other tags stripped to their text) and drops
// the managed title/ownership prefix lines. Every decoded text character that
// could start HTML or an entity is re-escaped for Markdown: remote Zotero note
// content is never trusted to supply executable Markdown HTML.
func htmlNoteToMarkdown(noteHTML string) string {
	r := strings.NewReplacer(
		"<br>", "\n", "<br/>", "\n", "<br />", "\n",
		"</p>", "\n\n", "</h1>", "\n\n", "</h2>", "\n\n", "</h3>", "\n\n",
		"</h4>", "\n\n", "</h5>", "\n\n", "</h6>", "\n\n",
		"</li>", "\n", "</blockquote>", "\n\n", "</div>", "\n\n",
	)
	// Drop only the header push wrote, matched as HTML: a user's paragraph may
	// start with the same words.
	body := managedTitle.ReplaceAllString(strings.TrimSpace(noteHTML), "")
	body = strings.TrimPrefix(strings.TrimSpace(body), "<p><em>"+vaultNoteOwnerLine+"</em></p>")
	text := escapeMarkdownHTML(html.UnescapeString(stripHTMLTags(r.Replace(body))))
	return strings.Join(splitParagraphs(text), "\n\n")
}

// markdownHTMLStart matches the only text CommonMark can read as HTML: a "<"
// that can open a tag, comment or autolink, and an "&" that forms an entity.
var markdownHTMLStart = regexp.MustCompile(`<[A-Za-z/!?]|&(?:#[0-9]+|#[xX][0-9A-Fa-f]+|[A-Za-z][A-Za-z0-9]*);`)

// escapeMarkdownHTML prevents text decoded from remote HTML from becoming an
// HTML tag or entity when Obsidian parses the resulting Markdown. Everything
// else stays as typed, so quotes, callouts and "R&D" keep working.
func escapeMarkdownHTML(s string) string {
	return markdownHTMLStart.ReplaceAllStringFunc(s, func(m string) string {
		if m[0] == '<' {
			return "&lt;" + m[1:]
		}
		return "&amp;" + m[1:]
	})
}

var markdownHTMLEntityUnescaper = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">")

// unescapeMarkdownHTML reverses exactly the entity transport form emitted by
// escapeMarkdownHTML. It intentionally leaves other named entities untouched:
// a vault author who wrote "&copy;" means those literal characters.
func unescapeMarkdownHTML(s string) string {
	return markdownHTMLEntityUnescaper.Replace(s)
}

// stripHTMLTags removes <...> spans. Safe on Zotero-sanitized note HTML, where
// any literal '<' in content is entity-escaped (so the only raw '<' are tags).
func stripHTMLTags(s string) string {
	var b strings.Builder
	depth := 0
	var quote rune
	for _, r := range s {
		if depth == 0 {
			if r == '<' {
				depth++
			} else {
				b.WriteRune(r)
			}
			continue
		}

		if quote != 0 {
			if r == quote {
				quote = 0
			}
			continue
		}

		switch r {
		case '<':
			depth++
		case '>':
			depth--
			if depth == 0 {
				quote = 0
			}
		case '\'', '"':
			quote = r
		}
	}
	return b.String()
}
