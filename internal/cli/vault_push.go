// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// `vault push` mirrors each note's user-owned "## Notes" region to a single
// tool-owned Zotero child note. Reads stay local; writes go to the Web API via
// newWriteClient (hybrid routing). Conflicts are detected, never overwritten:
// the local region is compared by hash to a stored baseline, and the remote note
// body is checked before any write. `vault conflicts`/`vault resolve` close the
// loop. The default renderer is paragraph-verbatim: the Markdown is reproduced as
// readable <p> blocks with nothing interpreted, so wikilinks/tables/callouts are
// never mangled. [vault].push_renderer opts in to the one in vault_markdown.go.

package cli

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/cliutil"
	"zotio/internal/mutation"
)

const (
	vaultConflictsDir = "_vault-zotero-conflicts"
	vaultStatePrefix  = "<!-- zotio:state "
	vaultRenderer     = "verbatim-v2" // v1 let Zotero collapse indentation and repeated spaces
	// vaultMarkdownRenderer names the opt-in renderer. The state comment records
	// the renderer of each note, so that a config change alone never changes
	// how a note is read back.
	vaultMarkdownRenderer = "markdown-v1"
	// vaultUnknownRenderer records that a write which changed the renderer may
	// or may not be in Zotero, so that nothing says how to read the live body.
	vaultUnknownRenderer = "unknown"
	noteStateSchema      = 1
	// vaultNoteOwnerLine is the second line of every note push writes.
	vaultNoteOwnerLine = "Managed from the vault by zotio. Edit in Obsidian."
)

// pushState is the per-note sync baseline, stored as a hidden comment in the
// note body so Obsidian Properties stay free of opaque bookkeeping.
type pushState struct {
	Schema      int    `json:"schema"`
	NoteKey     string `json:"note_key"`
	NoteVersion int    `json:"note_version"`
	SourceHash  string `json:"source_hash"`
	RemoteHash  string `json:"remote_hash"`
	Renderer    string `json:"renderer"`
	// Persist intent before PATCH so a lost baseline can recognize our own write.
	PendingSourceHash string `json:"pending_source_hash,omitempty"`
	PendingRemoteHash string `json:"pending_remote_hash,omitempty"`
	// PendingRenderer is the renderer of the intent when it is not Renderer.
	PendingRenderer string `json:"pending_renderer,omitempty"`
}

type pushNote struct {
	path    string
	citekey string
	itemKey string
	// library is the library the note proves, which getNote requires Zotero to
	// serve the bound child note from: zotero_library, else the group its
	// select link names. "" when neither proves a library.
	library   string
	id        vaultNoteIdentity
	region    string
	hasRegion bool
	state     pushState
	// runLibrary is the library of the run that loaded the note ("" for a
	// personal library whose ID is unknown). Its conflict records and the
	// resolve commands they show are named for it, so one library's cleanup
	// never removes another's.
	runLibrary string
	// otherNoteKeys maps each child note key bound by a vault note the run
	// does not own to the libraries those notes record ("" for none). One map
	// is shared by every note of the run.
	otherNoteKeys map[string][]string
	// sharedItemKey reports that another note of the vault holds the same item
	// key, such as a copied file, so only the file name selects this one.
	sharedItemKey bool
	// renderer is what push writes this note with; "" is vaultRenderer. The
	// renderer of the live body is state.Renderer.
	renderer string
}

type pushRecoveryEvidence struct {
	State         string   `json:"state"`
	ParentKey     string   `json:"parent_key"`
	ContentSHA256 string   `json:"content_sha256"`
	CandidateKeys []string `json:"candidate_keys,omitempty"`
}

type pushResult struct {
	File     string                `json:"file"`
	ItemKey  string                `json:"item_key,omitempty"`
	NoteKey  string                `json:"note_key,omitempty"`
	Status   string                `json:"status"`
	Note     string                `json:"note,omitempty"`
	Recovery *pushRecoveryEvidence `json:"recovery,omitempty"`
}

type vaultPushPlan struct {
	result          pushResult
	note            *pushNote
	sourceHash      string
	desiredHTML     string
	remoteVersion   int
	remoteHTML      string
	recoveredSource string
	// recoveredRenderer wrote the live body that recoveredSource belongs to.
	recoveredRenderer string
	// switched tells the user that an update also changes the renderer.
	switched string
}

func (p vaultPushPlan) changesNote() bool {
	switch p.result.Status {
	case "would_create", "would_update", "would_conflict":
		return true
	default:
		return false
	}
}

func newVaultPushCmd(flags *rootFlags) *cobra.Command {
	var flagOut string
	cmd := &cobra.Command{
		Use:   "push [--vault <dir>]",
		Short: "Write each note's \"## Notes\" region back to a Zotero child note",
		Long: `Push the user-owned Notes region of each vault note to a single managed Zotero
child note (Obsidian -> Zotero). Reads stay local; writes go to the Web API (an
api_key must be configured). Idempotent and conflict-safe: a note is only written
when its Notes region changed since the last push, the remote note body is checked
first, and a divergent remote is never overwritten — a conflict artifact is
written under ` + vaultConflictsDir + `/ and reported instead.

Previews by default; nothing is written until you pass --yes. --dry-run always
wins, even together with --yes. Each note write (create, update, or conflict)
counts against --max-changes.`,
		Example: `  zotio vault push --dry-run
  zotio vault push --yes --vault ~/vault/refs`,
		Annotations: map[string]string{"mcp:read-only": "false"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			outDir, err := resolveVaultOutDir(flags, flagOut)
			if err != nil {
				return err
			}
			preview := !resolveMutationMode(flags).Apply
			run := func() error {
				return executeVaultPush(cmd, flags, outDir, preview)
			}
			if preview {
				return run()
			}
			return withVaultWriterLock(cmd, outDir, "pushing vault", run)
		},
	}
	cmd.Flags().StringVar(&flagOut, "vault", "", "Vault directory (overrides [vault].root + notes_dir from config)")
	return cmd
}

func executeVaultPush(cmd *cobra.Command, flags *rootFlags, outDir string, preview bool) error {
	set, err := loadVaultNoteSetFor(flags, outDir)
	if err != nil {
		return err
	}
	notes, warnings := set.notes, set.warnings
	if len(notes) == 0 && len(warnings) > 0 {
		return printVaultWriteReport(cmd, nil, outDir, flags, preview, "Pushed", "Would push", warnings)
	}

	c, err := flags.newWriteClient()
	if err != nil {
		return err
	}
	c.DryRun = false // push gates writes on the threaded preview value; reads must be live

	targetLib := vaultPushTargetLibrary(c)
	if strings.HasPrefix(targetLib, "groups/") {
		fmt.Fprintf(os.Stderr, "→ pushing notes to GROUP library %s (members may read them)\n", targetLib)
	}
	// A note of another library, or one whose library cannot be proven in a
	// vault shared between libraries, is never read or written here.
	scope := set.scope(targetLib)

	// Remote version map for all bound notes: detects remote-only changes
	// (honest "unchanged" vs "remote_changed") and remote deletion.
	// The parents of notes to create are read along: one that is listed is not
	// in the trash, which spares planVaultPush a request for it.
	readKeys := make([]string, 0, len(notes))
	for _, n := range notes {
		if scope.refusal(n.id) != "" {
			continue
		}
		if n.state.NoteKey != "" {
			readKeys = append(readKeys, n.state.NoteKey)
		} else if n.hasRegion && strings.TrimSpace(n.region) != "" && validateKeyArg("item", n.itemKey) == nil {
			readKeys = append(readKeys, n.itemKey)
		}
	}
	versions, err := fetchNoteVersions(c, readKeys)
	if err != nil {
		if ce := classifyAPIError(err, flags); ce != nil {
			return ce
		}
		return err
	}

	plans := make([]vaultPushPlan, 0, len(notes))
	var ops []mutation.Op
	for _, n := range notes {
		var p vaultPushPlan
		if why := scope.refusal(n.id); why != "" {
			p = vaultPushPlan{note: n, result: pushResult{File: filepath.Base(n.path), ItemKey: n.itemKey, NoteKey: n.state.NoteKey, Status: "skipped", Note: why}}
		} else {
			p = planVaultPush(c, targetLib, n, versions, flags)
		}
		plans = append(plans, p)
		if p.changesNote() {
			ops = append(ops, mutation.Op{Kind: "vault_note_write", Changes: []mutation.Change{{Field: "note"}}})
		}
	}
	// A preview evaluates the same gate so it predicts what apply refuses.
	if gateErr := vaultGateFailure(cmd, flags, "vault_push", ops); gateErr != nil {
		return gateErr
	}
	results := make([]pushResult, 0, len(plans))
	for _, p := range plans {
		res := p.result
		if !preview && p.changesNote() {
			res = p.apply(c, outDir, flags)
			if res.Status == "converged" || res.Status == "updated" {
				res = clearSolvedConflicts(outDir, p.note, res)
			}
		}
		results = append(results, res)
	}
	return printVaultWriteReport(cmd, results, outDir, flags, preview, "Pushed", "Would push", warnings)
}

// Scope the push to the same library as its reads and writes. The Web URL
// already identifies the resolved library, even when preview does not save it.
func vaultPushTargetLibrary(c *client.Client) string {
	u, err := url.Parse(c.BaseURL)
	if err != nil {
		return ""
	}
	dir, id := path.Split(strings.TrimRight(u.Path, "/"))
	kind := path.Base(dir)
	switch kind {
	case "users":
		if isLocalZoteroAPI(c.BaseURL) {
			// The desktop can serve any signed-in user at /api/users/0.
			id = c.Config.UserID
		}
	case "groups":
	default:
		return ""
	}
	if !isAllDigits(id) {
		return ""
	}
	// Canonical, so a base path /groups/077 names the same library as a note
	// recording groups/77.
	library := canonicalVaultLibrary(kind + "/" + id)
	if strings.HasSuffix(library, "/0") {
		return ""
	}
	return library
}

// vaultLibraryMismatch returns why note n must not be read or written against
// targetLib, or "" when it may. A note with no recorded zotero_library is
// unscoped. A note that records one fails closed when the active library is
// unknown (personal user ID not cached), because the check cannot be made.
// This is a pre-check, not proof: the cached user ID names the Web API
// account, not the account a keyless desktop serves. getNote proves the
// library from each note response.
func vaultLibraryMismatch(n *pushNote, targetLib string) string {
	switch {
	case n.library == "":
		return ""
	case targetLib == "":
		return "library " + n.library + " recorded but the active library is unknown"
	case canonicalVaultLibrary(n.library) != canonicalVaultLibrary(targetLib):
		return "library " + n.library + " != target " + targetLib
	}
	return ""
}

// planVaultPush observes each note once. The gate and apply use the same
// classification; a failed read cannot add a note to the approved write set.
func planVaultPush(c *client.Client, targetLib string, n *pushNote, versions map[string]int, flags *rootFlags) vaultPushPlan {
	p := vaultPushPlan{
		note:   n,
		result: pushResult{File: filepath.Base(n.path), ItemKey: n.itemKey, NoteKey: n.state.NoteKey},
	}
	res := &p.result

	if n.itemKey == "" {
		res.Status = "skipped"
		res.Note = "no zotero_key; run 'vault sync' first"
		return p
	}
	if why := vaultLibraryMismatch(n, targetLib); why != "" {
		res.Status = "skipped"
		res.Note = why
		return p
	}
	if !n.hasRegion {
		res.Status = "skipped"
		res.Note = "no notes region; run 'vault sync' to add markers"
		return p
	}

	region := strings.TrimSpace(n.region)
	p.sourceHash = sha256hex(region)

	// Never pushed yet.
	if n.state.NoteKey == "" {
		if region == "" {
			res.Status = "empty"
			res.Note = "empty notes region; nothing to create"
			return p
		}
		if _, live := versions[n.itemKey]; !live {
			trashed, err := vaultItemTrashed(c, n.itemKey)
			if err != nil {
				res.Status = "failed"
				res.Note = pushErr(err, flags)
				return p
			}
			if trashed {
				res.Status = "skipped"
				res.Note = trashedParentErr(flags, n.itemKey).Error()
				return p
			}
		}
		p.desiredHTML = n.render()
		res.Status = "would_create"
		return p
	}

	// Previously pushed.
	liveVer, alive := versions[n.state.NoteKey]
	if !alive {
		res.Status = "remote_deleted"
		// Shell-quote citekeys in displayed resolve commands, including
		// terminal output.
		res.Note = "child note missing remotely; run " + vaultResolveCommand(n, "--recreate") + " to re-create"
		return p
	}
	localChanged := !n.unchangedSince(n.state.SourceHash)
	if localChanged || n.state.PendingRemoteHash != "" {
		ver, liveHTML, err := getNote(c, n.state.NoteKey, n.itemKey, n.library)
		if err != nil {
			res.Status = "failed"
			res.Note = pushErr(err, flags)
			return p
		}
		if ver <= 0 {
			res.Status = "failed"
			res.Note = "Zotero did not report a positive note version"
			return p
		}
		liveVer = ver
		p.remoteVersion, p.remoteHTML = ver, liveHTML
		p.desiredHTML = n.render()
		if source, renderer, ok := recoveredPushSource(n, liveHTML, localChanged); ok {
			p.recoveredSource, p.recoveredRenderer = source, renderer
			res.Status = "would_update"
			return p
		}
	}

	if !localChanged {
		if liveVer != n.state.NoteVersion {
			res.Status = "remote_changed"
			res.Note = "Zotero note changed remotely; review before editing"
		} else {
			res.Status = "unchanged"
		}
		return p
	}

	if liveVer != n.state.NoteVersion && sha256hex(p.remoteHTML) != n.state.RemoteHash {
		res.Status = "would_conflict"
		res.Note = "local and remote both changed"
	} else {
		res.Status = "would_update"
		if was, now := knownVaultRenderer(n.state.Renderer), n.writeRenderer(); was != now && n.state.Renderer != vaultUnknownRenderer {
			p.switched = fmt.Sprintf("this push renders the whole Notes region with %s; the last one used %s", now, was)
			res.Note = p.switched
		}
	}
	return p
}

// vaultItemTrashed reports whether the item of a note is in the trash, where a
// new child note would be out of sight and erased with the item. An item that
// the write plane does not show yet is left to the create itself.
func vaultItemTrashed(c *client.Client, itemKey string) (bool, error) {
	body, _, err := c.GetWithVersion("/items/"+url.PathEscape(itemKey), nil)
	if isNotFoundOrLag(err) {
		return false, nil
	}
	return err == nil && itemAlreadyTrashed(body), err
}

// apply executes an approved entry. The first PATCH guards the planning
// version. A later 412 can only reclassify this same note.
func (p vaultPushPlan) apply(c *client.Client, outDir string, flags *rootFlags) pushResult {
	n, res := p.note, p.result
	res.Note = ""
	switch res.Status {
	case "would_create":
		return applyVaultPushCreate(c, outDir, n, res, p.sourceHash, p.desiredHTML, flags)
	case "would_conflict":
		return vaultPushConflict(outDir, n, res, p.remoteVersion, p.remoteHTML)
	}
	if p.recoveredSource != "" {
		res = convergeNote(n, res, p.remoteVersion, p.remoteHTML, p.recoveredSource, p.recoveredRenderer)
		if res.Status == "failed" || p.sourceHash == p.recoveredSource {
			return res
		}
	}
	res = patchWithConflict(c, outDir, n, p.sourceHash, p.desiredHTML, p.remoteVersion, flags)
	if res.Status == "updated" {
		res.Note = p.switched
	}
	return res
}

func applyVaultPushCreate(c *client.Client, outDir string, n *pushNote, res pushResult, srcHash, desiredHTML string, flags *rootFlags) pushResult {
	created, err := createManagedNote(c, n, srcHash, desiredHTML)
	if err != nil {
		res.Status = "failed"
		res.Note = pushErr(err, flags)
		var conflict *childNoteCreateConflict
		if errors.As(err, &conflict) {
			res.Status = "conflict"
			res.Recovery = &conflict.Evidence
		}
		return res
	}
	res.NoteKey = created.Key
	if created.Reconciled {
		res.Recovery = &pushRecoveryEvidence{
			State:         "adopted",
			ParentKey:     n.itemKey,
			ContentSHA256: sha256hex(desiredHTML),
			CandidateKeys: []string{created.Key},
		}
	}
	if created.Diverged {
		own, liveVer, liveHTML, err := bindAdoptedNote(c, n, created.Key)
		switch {
		case err != nil:
			res.Status = "failed"
			res.Note = pushErr(err, flags)
		case !own:
			return vaultPushConflict(outDir, n, res, liveVer, liveHTML)
		default:
			res.Status = "reconciled"
			res.Note = "existing managed child bound; local notes remain unchanged; run vault push --yes to send local edits"
		}
		return res
	}
	if err := finalizeState(n, created.Key, srcHash, created.Reconciled, c); err != nil {
		res.Status = "failed"
		res.Note = err.Error()
		return res
	}
	if created.Reconciled {
		res.Status = "converged"
	} else {
		res.Status = "created"
	}
	return res
}

// patchWithConflict retries a rejected PATCH only if the current remote note
// body still matches the baseline.
func patchWithConflict(c *client.Client, outDir string, n *pushNote, srcHash, desiredHTML string, version int, flags *rootFlags) pushResult {
	res := pushResult{File: filepath.Base(n.path), ItemKey: n.itemKey, NoteKey: n.state.NoteKey}

	reconciled, err := patchPendingNote(c, n, srcHash, desiredHTML, version)
	if err == nil {
		if ferr := finalizeState(n, n.state.NoteKey, srcHash, false, c); ferr != nil {
			res.Status = "failed"
			res.Note = ferr.Error()
			return res
		}
		if reconciled {
			res.Status = "converged"
		} else {
			res.Status = "updated"
		}
		return res
	}
	if apiStatus(err) != 412 {
		res.Status = "failed"
		res.Note = pushErr(err, flags)
		return res
	}

	// Stale precondition. Read the live note and classify.
	liveVer, liveHTML, gerr := getNote(c, n.state.NoteKey, n.itemKey, n.library)
	if gerr != nil {
		res.Status = "failed"
		res.Note = pushErr(gerr, flags)
		return res
	}
	switch {
	case sha256hex(liveHTML) == n.state.RemoteHash:
		// Remote body unchanged; only item version moved (metadata). Retry once.
		reconciled, rerr := patchPendingNote(c, n, srcHash, desiredHTML, liveVer)
		if rerr == nil {
			if ferr := finalizeState(n, n.state.NoteKey, srcHash, false, c); ferr != nil {
				res.Status = "failed"
				res.Note = ferr.Error()
				return res
			}
			if reconciled {
				res.Status = "converged"
			} else {
				res.Status = "updated"
			}
			return res
		}
		// The retry failed. Exactly one situation still counts as success: the
		// live body already IS the desired content, so nothing is left to
		// write. Every other retry failure is a failed write and must be
		// reported. This branch used to `fallthrough`, which enters the next
		// case body without evaluating its condition, so any transport error
		// was recorded as "converged" with RemoteHash pinned to the OLD remote
		// body and SourceHash to the NEW local one. That baseline claims the
		// remote holds content it does not hold, and no later push retries it.
		if source, renderer, ok := recoveredPushSource(n, liveHTML, true); ok && source == srcHash {
			return convergeNote(n, res, liveVer, liveHTML, source, renderer)
		}
		res.Status = "failed"
		res.Note = pushErr(rerr, flags)
		return res
	default:
		if source, renderer, ok := recoveredPushSource(n, liveHTML, true); ok && source == srcHash {
			// Another device already wrote our exact content; fast-forward baseline.
			return convergeNote(n, res, liveVer, liveHTML, source, renderer)
		}
		return vaultPushConflict(outDir, n, res, liveVer, liveHTML)
	}
}

func vaultPushConflict(outDir string, n *pushNote, res pushResult, liveVer int, liveHTML string) pushResult {
	artifact, err := writeConflictArtifact(outDir, n, liveVer, liveHTML)
	res.Status = "conflict"
	if err != nil {
		res.Note = "remote note diverged; failed to write conflict artifact: " + err.Error()
	} else {
		res.Note = "remote note diverged; see " + filepath.Base(artifact) + "; resolve with " + vaultResolveCommand(n, "--keep-vault --allow-destructive") +
			" or " + vaultResolveCommand(n, "--keep-remote --allow-destructive")
	}
	return res
}

// convergeNote records a proven source/remote pair without replacing local text.
// Callers must establish that liveHTML matches either today's desired body or
// the persisted pending body, and pass that body's source hash and renderer.
// Later local edits then remain dirty rather than being mistaken for
// already-pushed text.
func convergeNote(n *pushNote, res pushResult, liveVer int, liveHTML, srcHash, renderer string) pushResult {
	n.state.NoteVersion = liveVer
	n.state.RemoteHash = sha256hex(liveHTML)
	n.state.SourceHash = srcHash
	n.state.PendingSourceHash = ""
	n.state.PendingRemoteHash = ""
	n.state.PendingRenderer = ""
	n.state.Renderer = renderer
	if werr := writeNoteState(n.path, n.state); werr != nil {
		res.Status = "failed"
		res.Note = werr.Error()
		return res
	}
	res.Status = "converged"
	return res
}

// render is the note body push writes for the current Notes region. Unlike the
// source hash it keeps the first line's indentation.
func (n *pushNote) render() string { return n.renderWith(n.writeRenderer()) }

func (n *pushNote) renderWith(renderer string) string {
	region := strings.TrimRight(n.region, " \t\n")
	if renderer == vaultMarkdownRenderer {
		return managedNoteHeader(n.citekey) + formattedNoteBody(region)
	}
	return markdownToNoteHTML(n.citekey, region)
}

// writeRenderer is the renderer of the next push of n.
func (n *pushNote) writeRenderer() string { return cmp.Or(n.renderer, vaultRenderer) }

// knownVaultRenderer maps a recorded renderer to the current one of its kind.
func knownVaultRenderer(recorded string) string {
	if recorded == vaultMarkdownRenderer {
		return recorded
	}
	return vaultRenderer
}

// configuredVaultRenderer reads [vault].push_renderer.
func configuredVaultRenderer(flags *rootFlags) (string, error) {
	vc := vaultConfig(flags)
	if vc == nil {
		return vaultRenderer, nil
	}
	switch name := strings.ToLower(strings.TrimSpace(vc.PushRenderer)); name {
	case "", "verbatim":
		return vaultRenderer, nil
	case "markdown":
		return vaultMarkdownRenderer, nil
	default:
		return "", configErr(fmt.Errorf("invalid [vault].push_renderer %q: must be verbatim or markdown", vc.PushRenderer))
	}
}

// unchangedSince reports whether the Notes region still is the text of
// sourceHash. Baselines saved before CRLF regions were read as LF hashed the
// CRLF bytes.
func (n *pushNote) unchangedSince(sourceHash string) bool {
	region := strings.TrimSpace(n.region)
	return sha256hex(region) == sourceHash || sha256hex(strings.ReplaceAll(region, "\n", "\r\n")) == sourceHash
}

// isPendingWrite reports whether liveHTML is the body of the saved write
// intent. Older intents hashed the sent HTML, not its cleaned form.
func (n *pushNote) isPendingWrite(liveHTML string) bool {
	pending := n.state.PendingRemoteHash
	return pending != "" && (noteDigest(liveHTML) == pending || sha256hex(liveHTML) == pending)
}

// noteDigest hashes a note in the form that survives Zotero's note cleaner,
// which the server runs on every write: it adds newlines between blocks, writes
// <br> as <br />, decodes quote entities and collapses whitespace. A body read
// back from Zotero never equals the sent bytes, so compare digests.
func noteDigest(noteHTML string) string {
	root, err := parseNoteHTML(noteBody(noteHTML))
	if err != nil {
		return sha256hex(noteHTML)
	}
	var b strings.Builder
	writeCleanedNote(&b, root, false)
	return sha256hex(b.String())
}

// noteCollapsible is the whitespace the cleaner collapses; no-break and em
// spaces are not part of it.
var noteCollapsible = regexp.MustCompile(`[ \t\r\n]+`)

func writeCleanedNote(b *strings.Builder, n *noteNode, pre bool) {
	block := n.tag == "body" || n.tag == "li" || isNoteBlock(n)
	breaks := func(k *noteNode) bool { return k.tag == "br" || k.tag == "li" || isNoteBlock(k) }
	for i, k := range n.kids {
		if k.tag != "" {
			b.WriteString("<" + k.tag)
			for _, a := range k.attrs {
				b.WriteString(" " + a.Name.Local + `="` + html.EscapeString(a.Value) + `"`)
			}
			b.WriteString(">")
			writeCleanedNote(b, k, pre || k.tag == "pre")
			b.WriteString("</" + k.tag + ">")
			continue
		}
		text := k.text
		if !pre {
			text = noteCollapsible.ReplaceAllString(text, " ")
			if (i == 0 && block) || (i > 0 && breaks(n.kids[i-1])) {
				text = strings.TrimPrefix(text, " ")
			}
			if (i == len(n.kids)-1 && block) || (i+1 < len(n.kids) && breaks(n.kids[i+1])) {
				text = strings.TrimSuffix(text, " ")
			}
		}
		b.WriteString(html.EscapeString(text))
	}
}

// recoveredPushSource recognizes a landed write even if its baseline did not
// reach disk, and returns the source and renderer of its body. The saved intent
// proves it. Without that, equal characters prove it only if bodyRenderer knows
// how to read the body, because the same characters can be literal or Markdown:
// the body must be what the recorded renderer makes of this text or, for a push
// that is about to send it (sending), what the configured one makes.
// This also recovers state files that predate the pending intent fields.
func recoveredPushSource(n *pushNote, liveHTML string, sending bool) (source, renderer string, ok bool) {
	live := noteDigest(liveHTML)
	if n.state.PendingSourceHash != "" && n.isPendingWrite(liveHTML) {
		return n.state.PendingSourceHash, n.pendingRenderer(live), true
	}
	recorded, known := n.bodyRenderer(liveHTML)
	if !known || live != noteDigest(n.render()) {
		return "", "", false
	}
	source = sha256hex(strings.TrimSpace(n.region))
	if live == noteDigest(n.renderWith(recorded)) {
		return source, recorded, true
	}
	return source, n.writeRenderer(), sending
}

// pendingRenderer is the renderer of the saved write intent, whose body has the
// digest live. An older version saved its intent under the renderer name of the
// baseline, although it wrote with vaultRenderer.
func (n *pushNote) pendingRenderer(live string) string {
	renderer := cmp.Or(n.state.PendingRenderer, n.state.Renderer)
	if renderer != vaultMarkdownRenderer && live == noteDigest(n.renderWith(vaultRenderer)) {
		return vaultRenderer
	}
	return renderer
}

// bodyRenderer is the one rule for which renderer wrote the live body: the saved
// intent if the body is its body, else the recorded renderer. It is not known
// when an unfinished write could have changed the renderer and the body is
// neither that write nor the recorded one, because it was edited since.
func (n *pushNote) bodyRenderer(liveHTML string) (renderer string, known bool) {
	if n.isPendingWrite(liveHTML) {
		return n.pendingRenderer(noteDigest(liveHTML)), true
	}
	if n.state.Renderer == vaultUnknownRenderer {
		return "", false
	}
	recorded := knownVaultRenderer(n.state.Renderer)
	if n.state.PendingRemoteHash != "" && sha256hex(liveHTML) != n.state.RemoteHash &&
		knownVaultRenderer(cmp.Or(n.state.PendingRenderer, recorded)) != recorded {
		return "", false
	}
	return recorded, true
}

func recordPendingPush(n *pushNote, srcHash, desiredHTML string) error {
	st := n.state
	if st.NoteKey == "" {
		// A bound note keeps the renderer of its live body until a write lands.
		st.Schema, st.Renderer = noteStateSchema, n.writeRenderer()
	}
	if st.NoteKey != "" && st.PendingRenderer != "" {
		// The new intent replaces one that changed the renderer and never ended.
		st.Renderer = vaultUnknownRenderer
	}
	st.PendingSourceHash = srcHash
	st.PendingRemoteHash = noteDigest(desiredHTML)
	st.PendingRenderer = ""
	if r := n.writeRenderer(); r != st.Renderer {
		st.PendingRenderer = r
	}
	if err := writeNoteState(n.path, st); err != nil {
		return fmt.Errorf("saving pending note write: %w", err)
	}
	n.state = st
	return nil
}

// patchPendingNote keeps intent only while a write might have landed. A definite
// rejection restores the state before it, ahead of classification or retry; every
// retry records its own intent immediately before dispatch.
func patchPendingNote(c *client.Client, n *pushNote, srcHash, desiredHTML string, version int) (bool, error) {
	before := n.state
	if err := recordPendingPush(n, srcHash, desiredHTML); err != nil {
		return false, err
	}
	reconciled, err := patchNote(c, n.state.NoteKey, desiredHTML, version)
	if isRejectedWrite(err) {
		if clearErr := writeNoteState(n.path, before); clearErr != nil {
			return false, fmt.Errorf("PATCH rejected (%w), but clearing its pending intent failed: %w", err, clearErr)
		}
		n.state = before
	}
	return reconciled, err
}

// isRejectedWrite reports whether err proves that Zotero did not do the write.
func isRejectedWrite(err error) bool {
	status := apiStatus(err)
	return status >= 400 && status < 500 && status != 408 && !client.IsAmbiguousWriteError(err)
}

// finalizeState fetches the just-written note to capture the sanitized remote
// HTML and authoritative version, then persists the baseline into the note file.
// adopted marks a child that was found and not written by this run.
func finalizeState(n *pushNote, noteKey, srcHash string, adopted bool, c *client.Client) error {
	ver, remoteHTML, err := getNote(c, noteKey, n.itemKey, n.library)
	if err != nil {
		return fmt.Errorf("note written but reading it back failed: %w", err)
	}
	renderer := n.writeRenderer()
	if live := noteDigest(remoteHTML); n.isPendingWrite(remoteHTML) {
		// An adopted child can be from an earlier create, before a config change.
		renderer = n.pendingRenderer(live)
	} else if adopted && renderer != vaultRenderer && live == noteDigest(n.renderWith(vaultRenderer)) {
		renderer = vaultUnknownRenderer // the text is the same in both, so it proves neither
	}
	n.state = pushState{
		Schema:      noteStateSchema,
		NoteKey:     noteKey,
		NoteVersion: ver,
		SourceHash:  srcHash,
		RemoteHash:  sha256hex(remoteHTML),
		Renderer:    renderer,
	}
	return writeNoteState(n.path, n.state)
}

// --- vault conflicts ---

func newVaultConflictsCmd(flags *rootFlags) *cobra.Command {
	var flagOut string
	cmd := &cobra.Command{
		Use:         "conflicts [--vault <dir>]",
		Short:       "List unresolved Zotero note write-back conflicts",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireTabularOutput(flags, cmd.CommandPath()); err != nil {
				return err
			}
			outDir, err := resolveVaultOutDir(flags, flagOut)
			if err != nil {
				return err
			}
			dir := filepath.Join(outDir, vaultConflictsDir)
			entries, err := os.ReadDir(dir)
			if err != nil {
				if os.IsNotExist(err) {
					entries = nil
				} else {
					return err
				}
			}
			files := make([]string, 0, len(entries))
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
					files = append(files, e.Name())
				}
			}
			if flags.asJSON {
				data, _ := json.Marshal(map[string]any{"dir": dir, "conflicts": files})
				return printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags)
			}
			out := cmd.OutOrStdout()
			if len(files) == 0 {
				fmt.Fprintln(out, "No conflicts.")
				return nil
			}
			fmt.Fprintf(out, "%d conflict(s) in %s:\n", len(files), dir)
			for _, f := range files {
				fmt.Fprintln(out, "  "+sanitizeForTerminal(f))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&flagOut, "vault", "", "Vault directory (overrides [vault].root + notes_dir from config)")
	return cmd
}

// --- vault resolve ---

func newVaultResolveCmd(flags *rootFlags) *cobra.Command {
	var (
		flagOut        string
		flagKeepVault  bool
		flagKeepRemote bool
		flagRecreate   bool
	)
	cmd := &cobra.Command{
		Use:   "resolve <citekey-or-item-key> (--keep-vault | --keep-remote) [--vault <dir>]",
		Short: "Resolve a note write-back conflict by keeping the vault or the remote copy",
		Long: `Resolve a conflict (or a remotely-deleted note) by choosing a direction:

--keep-vault writes the vault's Notes region over the Zotero child note, using
the live remote version as the precondition. --recreate re-creates a child note
that was deleted in Zotero.

The target is a citation key, item key, note key, or note file name (with or
without .md) that names one note.

--keep-remote does the reverse: it pulls the live Zotero note body over the
vault Notes region, discarding local edits (a forced 'vault pull'). Only notes
in the shape this CLI writes are pulled.

Exactly one direction is required so the destructive side is explicit, but a
direction is not consent: it only selects WHICH side wins. Previews by default,
describing the note and side that would be written without creating, patching,
or removing anything; pass --yes to apply. --dry-run always wins over --yes.
--keep-vault and --keep-remote each overwrite one side, so both need
--allow-destructive, in the preview as well as the apply; without it they print
ok:false with destructive_opt_in_required and exit non-zero. --recreate does not.
The resolved conflict artifact is removed on success. Counts as one change
against --max-changes.`,
		Example: `  zotio vault resolve smith2024 --keep-vault --allow-destructive
  zotio vault resolve smith2024 --keep-vault --allow-destructive --yes
  zotio vault resolve smith2024 --keep-remote --allow-destructive --yes
  zotio vault resolve smith2024 --recreate --yes`,
		Annotations: map[string]string{"mcp:read-only": "false"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if flagKeepVault && flagKeepRemote {
				return usageErr(fmt.Errorf("--keep-vault and --keep-remote are opposite directions; pass only one"))
			}
			if flagKeepRemote && flagRecreate {
				return usageErr(fmt.Errorf("--recreate re-creates the remote note from the vault copy; not valid with --keep-remote"))
			}
			if !flagKeepVault && !flagKeepRemote && !flagRecreate {
				return usageErr(fmt.Errorf("refusing to resolve without a direction: pass --keep-vault, --keep-remote (or --recreate)"))
			}
			// An empty target would match every note without a citation key.
			if strings.TrimSpace(args[0]) == "" {
				return usageErr(fmt.Errorf("refusing to resolve an empty target: pass the item key, note key, citation key, or file name of one note"))
			}
			outDir, err := resolveVaultOutDir(flags, flagOut)
			if err != nil {
				return err
			}
			// .Apply is true only under --yes without --dry-run, so preview
			// defaults to true and --dry-run always beats --yes. --keep-vault /
			// --keep-remote / --recreate only pick a direction; they are never
			// consent to write.
			preview := !resolveMutationMode(flags).Apply
			run := func() error {
				set, err := loadVaultNoteSetFor(flags, outDir)
				if err != nil {
					return err
				}
				target := args[0]
				var matches []*pushNote
				for _, cand := range set.notes {
					name := filepath.Base(cand.path)
					if cand.citekey == target || cand.itemKey == target || cand.state.NoteKey == target ||
						name == target || strings.TrimSuffix(name, ".md") == target {
						matches = append(matches, cand)
					}
				}
				if len(matches) == 0 {
					return notFoundErr(fmt.Errorf("no vault note matches %q (by citekey, item key, note key, or file name)", target))
				}

				c, err := flags.newWriteClient()
				if err != nil {
					return err
				}
				// Client dry-run is left exactly as flags resolved it (never
				// forced off): the client suppresses only mutating verbs under
				// --dry-run, so the reads below (getNote et al.) stay live and an
				// accurate preview can detect e.g. a remotely-deleted note; no write
				// on any path below is ever reached before the preview check.

				// The library is the one the resolved client reads and writes,
				// as for push: a Web base naming a group owns that group's notes
				// with or without --group. Only a note of this library can
				// match: a shared vault can hold another library's note with the
				// same citekey or key, before or after this one.
				activeLib := vaultPushTargetLibrary(c)
				scope := set.scope(activeLib)
				var owned []*pushNote
				var refused []string
				for _, cand := range matches {
					if why := scope.refusal(cand.id); why != "" {
						refused = append(refused, filepath.Base(cand.path)+": "+why)
						continue
					}
					owned = append(owned, cand)
				}
				if len(owned) == 0 {
					return preconditionErr(fmt.Errorf("no vault note for %q belongs to %s (%s); refusing to resolve against a different library",
						target, vaultLibraryLabel(activeLib), strings.Join(refused, "; ")))
				}
				if len(owned) > 1 {
					// A shared citation key must never pick a note by path order.
					names := make([]string, len(owned))
					for i, cand := range owned {
						names[i] = fmt.Sprintf("%s: item %s", filepath.Base(cand.path), cand.itemKey)
						if cand.state.NoteKey != "" {
							names[i] += ", note " + cand.state.NoteKey
						}
					}
					return usageErr(fmt.Errorf("%q matches %d vault notes (%s); pass an item key, note key, or file name that names only one of them",
						target, len(owned), strings.Join(names, "; ")))
				}
				n := owned[0]
				if !n.hasRegion {
					return fmt.Errorf("note %s has no notes region", filepath.Base(n.path))
				}
				// Same pre-check as push and pull: a note recording a library
				// while the active personal user ID is unknown fails closed.
				if why := vaultLibraryMismatch(n, activeLib); why != "" {
					return preconditionErr(fmt.Errorf("note %s: %s; refusing to resolve against a different library", filepath.Base(n.path), why))
				}

				out := cmd.OutOrStdout()
				row := pushResult{File: filepath.Base(n.path), ItemKey: n.itemKey, NoteKey: n.state.NoteKey}
				// kept lists old conflict records whose library is unclear,
				// left in place by the cleanup after a resolve.
				var kept []string
				emit := func(status, text string) error {
					if len(kept) > 0 {
						text += "; " + strings.Join(kept, "; ")
					}
					row.Status = status
					row.Note = text
					if flags.asJSON {
						return printRunReport(out, vaultWriteReport{
							Out:     outDir,
							DryRun:  flags.dryRun,
							Preview: preview,
							Counts:  map[string]int{status: 1},
							Results: []pushResult{row},
						}, flags, !preview)
					}
					_, werr := fmt.Fprintln(out, sanitizeErrorForTerminal(text))
					return werr
				}
				// gate evaluates --max-changes and --allow-destructive in
				// preview and apply alike. A direction that overwrites the
				// remote note or discards local edits is destructive.
				gate := func(destructive bool) error {
					return vaultGateFailure(cmd, flags, "vault_resolve", vaultResolveGateOps(destructive))
				}

				// --keep-remote pulls the remote note over the vault Notes region
				// (discards local edits), the mirror of --keep-vault. Reads remote
				// and writes locally; never writes to Zotero.
				if flagKeepRemote {
					if n.state.NoteKey == "" {
						return fmt.Errorf("note %s has no Zotero child note to keep (nothing pushed yet)", n.citekey)
					}
					liveVer, liveHTML, gerr := getNote(c, n.state.NoteKey, n.itemKey, n.library)
					if gerr != nil {
						if apiStatus(gerr) == 404 {
							return fmt.Errorf("remote note %s was deleted; nothing to keep (use --keep-vault --recreate to re-create it)", n.state.NoteKey)
						}
						return vaultNoteReadErr(gerr, flags)
					}
					// The preview refuses this too: apply cannot do it.
					if _, _, rerr := n.readRemote(liveHTML); errors.Is(rerr, errUnknownNoteRenderer) {
						return keepRemoteUnclearErr(n)
					}
					if gateErr := gate(true); gateErr != nil {
						return gateErr
					}
					if preview {
						return emit("would_resolve", fmt.Sprintf("Would resolve %s: remote note %s would be pulled into vault (local Notes changes discarded)", n.citekey, n.state.NoteKey))
					}
					var rerr error
					if kept, rerr = keepRemoteResolve(outDir, n, liveVer, liveHTML); rerr != nil {
						return rerr
					}
					return emit("resolved", fmt.Sprintf("Resolved %s: remote note %s pulled into vault (local Notes changes discarded)", n.citekey, n.state.NoteKey))
				}

				region := strings.TrimSpace(n.region)
				srcHash := sha256hex(region)
				desiredHTML := n.render()

				if n.state.NoteKey == "" || flagRecreate {
					// A live bound note is not re-created: adopting it would
					// bypass the --allow-destructive consent of --keep-vault.
					if n.state.NoteKey != "" {
						versions, verr := fetchNoteVersions(c, []string{n.state.NoteKey})
						if verr != nil {
							return classifyAPIError(verr, flags)
						}
						if _, alive := versions[n.state.NoteKey]; alive {
							return preconditionErr(fmt.Errorf("child note %s still exists; --recreate only re-creates a deleted note (use --keep-vault or --keep-remote with --allow-destructive)", n.state.NoteKey))
						}
					}
					if terr := refuseTrashedParent(c, n.itemKey, flags); terr != nil {
						return terr
					}
					if gateErr := gate(false); gateErr != nil {
						return gateErr
					}
					if preview {
						return emit("would_resolve", fmt.Sprintf("Would resolve %s: child note would be (re)created under item %s", n.citekey, n.itemKey))
					}
					replaced := n.state.NoteKey
					created, cerr := createManagedNote(c, n, srcHash, desiredHTML)
					if cerr != nil {
						return classifyAPIError(cerr, flags)
					}
					row.NoteKey = created.Key
					if created.Diverged {
						own, liveVer, liveHTML, berr := bindAdoptedNote(c, n, created.Key)
						if berr != nil {
							return vaultNoteReadErr(berr, flags)
						}
						if !own {
							if eerr := emit("conflict", vaultPushConflict(outDir, n, row, liveVer, liveHTML).Note); eerr != nil {
								return eerr
							}
							return vaultReportExit("resolve", map[string]int{"conflict": 1}, 0)
						}
						kept = removeConflictArtifacts(outDir, n, replaced)
						return emit("reconciled", fmt.Sprintf("Bound existing child note %s for %s; local notes remain unchanged; run vault push --yes to send local edits", created.Key, n.citekey))
					}
					if ferr := finalizeState(n, created.Key, srcHash, created.Reconciled, c); ferr != nil {
						return ferr
					}
					kept = removeConflictArtifacts(outDir, n, replaced)
					verb, status := "Recreated", "recreated"
					if created.Reconciled {
						verb, status = "Reconciled", "reconciled"
					}
					return emit(status, fmt.Sprintf("%s child note %s for %s", verb, created.Key, n.citekey))
				}

				// --keep-vault: overwrite remote using the live version as precondition.
				liveVer, _, gerr := getNote(c, n.state.NoteKey, n.itemKey, n.library)
				if gerr != nil {
					return vaultNoteReadErr(gerr, flags)
				}
				if gateErr := gate(true); gateErr != nil {
					return gateErr
				}
				if preview {
					return emit("would_resolve", fmt.Sprintf("Would resolve %s: vault copy would be written to Zotero note %s", n.citekey, n.state.NoteKey))
				}
				if _, perr := patchPendingNote(c, n, srcHash, desiredHTML, liveVer); perr != nil {
					return classifyAPIError(perr, flags)
				}
				if ferr := finalizeState(n, n.state.NoteKey, srcHash, false, c); ferr != nil {
					return ferr
				}
				kept = removeConflictArtifacts(outDir, n)
				return emit("resolved", fmt.Sprintf("Resolved %s: vault copy written to Zotero note %s", n.citekey, n.state.NoteKey))
			}
			if preview {
				return run()
			}
			return withVaultWriterLock(cmd, outDir, "resolving vault", run)
		},
	}
	cmd.Flags().StringVar(&flagOut, "vault", "", "Vault directory (overrides [vault].root + notes_dir from config)")
	cmd.Flags().BoolVar(&flagKeepVault, "keep-vault", false, "Write the vault copy over the Zotero note (required direction)")
	cmd.Flags().BoolVar(&flagKeepRemote, "keep-remote", false, "Pull the Zotero note over the vault Notes region (discards local edits)")
	cmd.Flags().BoolVar(&flagRecreate, "recreate", false, "Re-create a child note deleted in Zotero")
	return cmd
}

// vaultResolveGateOps is the single synthetic op vault resolve charges against
// --max-changes: exactly one note is ever created, patched, or pulled per
// invocation, so one op with one Change is enough for CheckGates to count it.
// destructive marks directions that overwrite the remote note or discard the
// vault's local edits, which need --allow-destructive.
func vaultResolveGateOps(destructive bool) []mutation.Op {
	return []mutation.Op{{Kind: "vault_note_resolve", Destructive: destructive, Changes: []mutation.Change{{Field: "note"}}}}
}

// vaultGateFailure evaluates the --max-changes and --allow-destructive gates
// for ops. It returns nil when they pass. When a gate refuses, it renders the
// mutation envelope (ok:false with error{code,message}) and returns the typed
// gate error marked rendered, so a preview exits exactly as apply would.
func vaultGateFailure(cmd *cobra.Command, flags *rootFlags, operation string, ops []mutation.Op) error {
	if mutation.CheckGates(mutationOptions(flags), ops) == nil {
		return nil
	}
	env, runErr := mutation.Run(mutationOptions(flags), operation, ops)
	return renderMutationResult(cmd, flags, env, classifyMutationErr(env, runErr), nil)
}

// vaultNoteReadErr maps a getNote failure in vault resolve to its CLI error: a
// binding that Zotero contradicts is a precondition (exit 9), not an API fault.
func vaultNoteReadErr(err error, flags *rootFlags) error {
	if errors.Is(err, errNoteBindingMismatch) {
		return preconditionErr(err)
	}
	return classifyAPIError(err, flags)
}

// keepRemoteResolve pulls the live remote note body over the vault Notes region,
// discarding local edits, refreshes the per-note baseline, and clears the
// conflict artifact. It is the symmetric counterpart of --keep-vault: a forced
// `vault pull` the user invokes when the remote copy should win. Foreign
// (non-managed) HTML is refused so an arbitrary Zotero note is never imported.
func keepRemoteResolve(outDir string, n *pushNote, liveVer int, liveHTML string) (kept []string, err error) {
	if !isManagedNoteHTML(liveHTML) {
		return nil, fmt.Errorf("remote note %s is not in the managed shape; refusing to import foreign HTML — resolve by hand", n.state.NoteKey)
	}
	newRegion, renderer, err := n.readRemote(liveHTML)
	if errors.Is(err, errUnknownNoteRenderer) {
		return nil, keepRemoteUnclearErr(n)
	}
	if err != nil {
		return nil, fmt.Errorf("remote note %s: %w; refusing to import it — resolve by hand", n.state.NoteKey, err)
	}
	st := pushState{
		Schema:      noteStateSchema,
		NoteKey:     n.state.NoteKey,
		NoteVersion: liveVer,
		SourceHash:  sha256hex(strings.TrimSpace(newRegion)),
		RemoteHash:  sha256hex(liveHTML),
		Renderer:    renderer,
	}
	if err := applyPulledRegion(n.path, newRegion, sha256hex(strings.TrimSpace(n.region)), st); err != nil {
		return nil, err
	}
	return removeConflictArtifacts(outDir, n), nil
}

// keepRemoteUnclearErr refuses --keep-remote for a body that two renderers would
// read differently, and says how to keep its text.
func keepRemoteUnclearErr(n *pushNote) error {
	return preconditionErr(fmt.Errorf("remote note %s: %w; refusing to import it. Copy the text you want to keep from the note in Zotero into the Notes region of %s, then run: %s",
		n.state.NoteKey, errUnknownNoteRenderer, filepath.Base(n.path), vaultResolveCommand(n, "--keep-vault --allow-destructive --yes")))
}

// --- enumeration + parsing ---

// vaultNoteSet is one vault as push, pull and resolve read it: the notes in its
// root, which they write back, and the identities of every managed note under
// it, nested folders included, which decide note ownership.
type vaultNoteSet struct {
	notes []*pushNote
	// walk holds the identity of every managed note read, including notes
	// skipped with a warning, so a shared vault is recognized even when the
	// only note of the other library is unreadable for write-back.
	walk     vaultWalk
	warnings []string
}

// scope decides which notes of the set belong to active, the library of the
// run ("" for a personal library whose ID is unknown). It records on each note
// the run's library, which names its conflict records, and the child note keys
// bound by notes the run does not own, which keep an old conflict record of
// another library from being taken for this one.
func (s vaultNoteSet) scope(active string) vaultNoteScope {
	scope := s.walk.scope(active)
	others := map[string][]string{}
	for _, n := range s.notes {
		if n.state.NoteKey != "" && scope.refusal(n.id) != "" {
			others[n.state.NoteKey] = append(others[n.state.NoteKey], n.id.recordedLibrary())
		}
	}
	for _, n := range s.notes {
		n.runLibrary = scope.active
		n.otherNoteKeys = others
	}
	return scope
}

// loadVaultNoteSetFor loads the notes for a command that writes, and sets the
// configured renderer on them.
func loadVaultNoteSetFor(flags *rootFlags, outDir string) (vaultNoteSet, error) {
	renderer, err := configuredVaultRenderer(flags)
	if err != nil {
		return vaultNoteSet{}, err
	}
	set, err := loadVaultNoteSet(outDir)
	for _, n := range set.notes {
		n.renderer = renderer
	}
	return set, err
}

func loadVaultNoteSet(outDir string) (vaultNoteSet, error) {
	var set vaultNoteSet
	walk, err := walkVaultNotes(outDir, false, func(f vaultWalkFile) error {
		if !f.top {
			return nil
		}
		name := filepath.Base(f.path)
		if f.err != nil {
			set.warnings = append(set.warnings, fmt.Sprintf("reading vault note %s: %v", name, f.err))
			return nil
		}
		pn, perr := parsePushNoteData(f.path, string(f.data), f.id)
		if perr != nil {
			set.warnings = append(set.warnings, fmt.Sprintf("reading vault note %s: %v", name, perr))
			return nil
		}
		set.notes = append(set.notes, pn)
		return nil
	})
	if err != nil {
		return set, inputFileErr(fmt.Errorf("reading vault dir: %w", err))
	}
	set.walk = walk
	sort.Slice(set.notes, func(i, j int) bool { return set.notes[i].path < set.notes[j].path })
	byItem := map[string]*pushNote{}
	for _, n := range set.notes {
		if first := byItem[n.itemKey]; first != nil {
			first.sharedItemKey, n.sharedItemKey = true, true
		} else {
			byItem[n.itemKey] = n
		}
	}
	return set, nil
}

func parsePushNoteData(path, body string, id vaultNoteIdentity) (*pushNote, error) {
	region, has := extractNotesRegion(body)
	st, serr := parseStateComment(body)
	if serr != nil {
		// A corrupt state comment means we cannot tell whether this note is already
		// synced. Fail closed: returning the error makes loadVaultNoteSet record a
		// warning and skip the note, rather than pushOne treating it as
		// unmanaged (NoteKey == "") and creating a duplicate remote note.
		return nil, serr
	}
	library := id.library
	if library == "" && id.linkLibrary != vaultPersonalLibrary {
		// A select link names a group by ID, so it proves the library a bound
		// child note must be served from. The personal link carries no ID.
		library = id.linkLibrary
	}
	return &pushNote{
		path:      path,
		citekey:   vaultNoteKeyValue(body, "citekey"),
		itemKey:   id.key,
		library:   library,
		id:        id,
		region:    region,
		hasRegion: has,
		state:     st,
	}, nil
}

func extractNotesRegion(body string) (string, bool) {
	bi := strings.Index(body, vaultNotesBegin)
	if bi < 0 {
		return "", false
	}
	after := bi + len(vaultNotesBegin)
	rel := strings.Index(body[after:], vaultNotesEnd)
	if rel < 0 {
		return "", false
	}
	// LF only, so a CRLF copy of a note hashes and pushes like the original.
	return strings.Trim(strings.ReplaceAll(body[after:after+rel], "\r\n", "\n"), "\n"), true
}

func parseStateComment(body string) (pushState, error) {
	var st pushState
	i := strings.Index(body, vaultStatePrefix)
	if i < 0 {
		return st, nil
	}
	rest := body[i+len(vaultStatePrefix):]
	end := strings.Index(rest, " -->")
	if end < 0 {
		// A truncated comment is as corrupt as invalid JSON: reading it as "no
		// state" would send pushOne down the create path and duplicate a child
		// note that already exists.
		return pushState{}, fmt.Errorf("parsing vault state comment: missing closing %q", " -->")
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(rest[:end])), &st); err != nil {
		return pushState{}, fmt.Errorf("parsing vault state comment: %w", err)
	}
	return st, nil
}

func stateComment(st pushState) string {
	b, _ := json.Marshal(st)
	return vaultStatePrefix + string(b) + " -->"
}

// writeNoteState replaces the hidden state comment (or appends it after the notes
// region) and writes the file atomically, refusing to clobber a concurrent edit.
func writeNoteState(path string, st pushState) error {
	data, err := readVaultFile(path)
	if err != nil || data == nil {
		return fmt.Errorf("reading note for state update: %w", err)
	}
	return atomicReplace(path, data, []byte(replaceOrInsertStateComment(string(data), st)))
}

// replaceOrInsertStateComment swaps the hidden state comment in place, or inserts
// it after the notes-end marker (outside the user region), else at EOF.
func replaceOrInsertStateComment(body string, st pushState) string {
	comment := stateComment(st)
	eol := "\n"
	if strings.Contains(body, "\r\n") {
		eol = "\r\n"
	}
	if i := strings.Index(body, vaultStatePrefix); i >= 0 {
		if rel := strings.Index(body[i:], " -->"); rel >= 0 {
			return body[:i] + comment + body[i+rel+len(" -->"):]
		}
		// A terminator-less prefix is a truncated state comment. The comment is
		// one line, so overwrite to the end of that line instead of leaving the
		// stub in place and inserting a second comment that would make the next
		// parse span both.
		lineEnd := len(body)
		if nl := strings.IndexByte(body[i:], '\n'); nl >= 0 {
			// Past the prefix, so lineEnd-1 is always inside body.
			lineEnd = i + nl
			if body[lineEnd-1] == '\r' {
				lineEnd--
			}
		}
		return body[:i] + comment + body[lineEnd:]
	}
	if ei := strings.Index(body, vaultNotesEnd); ei >= 0 {
		insertAt := ei + len(vaultNotesEnd)
		return body[:insertAt] + eol + comment + body[insertAt:]
	}
	return strings.TrimRight(body, "\r\n") + eol + comment + eol
}

// --- conflict artifacts ---

func writeConflictArtifact(outDir string, n *pushNote, liveVer int, liveHTML string) (string, error) {
	dir := filepath.Join(outDir, vaultConflictsDir)
	// Conflict artifacts contain personal vault notes and remote Zotero HTML,
	// so keep the directory private.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}
	label := n.citekey
	if n.sharedItemKey {
		// Copies can share the citekey, child key and remote version but
		// contain different local edits. Keep the file identity before any cut.
		label = sha256hex(filepath.Base(n.path))[:16] + "--" + label
	}
	name := vaultConflictRecordPrefix(label, n.state.NoteKey, n.runLibrary) + strconv.Itoa(liveVer) + ".md"
	path := filepath.Join(dir, name)

	var b strings.Builder
	b.WriteString("# Conflict: " + markdownInlineText(cmp.Or(n.citekey, n.itemKey)) + "\n\n")
	b.WriteString("The Zotero child note changed remotely and the vault Notes region also changed.\n")
	b.WriteString("Neither side was overwritten. Review, then resolve.\n\n")
	b.WriteString("- Vault note: " + conflictRecordFile(n) + "\n")
	b.WriteString("- Library: " + markdownInlineText(vaultLibraryLabel(n.runLibrary)) + "\n")
	b.WriteString("- Zotero note: " + markdownInlineText(zoteroSelectLinkIn(n.runLibrary, n.state.NoteKey)) + "\n")
	b.WriteString("- Baseline version: " + strconv.Itoa(n.state.NoteVersion) + " · live version: " + strconv.Itoa(liveVer) + "\n\n")
	// Quote the displayed command argument and use variable-length fences so
	// keys read from the note cannot break the sh block.
	b.WriteString("Resolve — keep the vault copy (writes to Zotero):\n\n")
	b.WriteString(markdownFence("sh", vaultResolveCommand(n, "--keep-vault --allow-destructive")+"\n") + "\n\n")
	b.WriteString("…or keep the remote copy (overwrites the vault Notes region):\n\n")
	b.WriteString(markdownFence("sh", vaultResolveCommand(n, "--keep-remote --allow-destructive")+"\n") + "\n\n")
	b.WriteString("## Local Notes (vault)\n\n")
	b.WriteString(n.region + "\n\n")
	b.WriteString("## Remote note (Zotero, HTML)\n\n")
	// Choose a fence longer than any backtick run in remote HTML so Zotero
	// content cannot escape into Markdown.
	b.WriteString(markdownFence("html", liveHTML+"\n"))

	return path, cliutil.AtomicWriteDurableFile(path, []byte(b.String()), 0o600, 0o700)
}

// markdownFence returns a fence that outgrows untrusted remote HTML, and also
// protects command fences that contain untrusted citekeys.
func markdownFence(lang, body string) string {
	fence := "```"
	for strings.Contains(body, fence) {
		fence += "`"
	}
	return fence + lang + "\n" + body + fence + "\n"
}

// markdownInlineText keeps inline Markdown labels from inheriting raw
// frontmatter control characters or backticks from citekeys.
func markdownInlineText(s string) string {
	replacer := strings.NewReplacer("\r", " ", "\n", " ", "[", "\\[", "]", "\\]", "`", "\\`")
	return replacer.Replace(s)
}

// shellSingleQuote formats displayed shell commands with single-quote semantics
// so values read from a note cannot add flags or commands.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// vaultConflictLibraryTag is the library part of a conflict record's name.
func vaultConflictLibraryTag(library string) string {
	library = canonicalVaultLibrary(library)
	if library == "" || library == vaultPersonalLibrary {
		return "personal"
	}
	return strings.ReplaceAll(library, "/", "-")
}

// vaultConflictNameMax bounds a conflict record name before ".md", like a note
// name.
const vaultConflictNameMax = 120

// vaultConflictRecordPrefix is a conflict record's name up to its version:
// "<citekey>--<noteKey>--<library>--remote-v". Only the citekey part is
// shortened to fit, leaving room for any version number, so the note key and
// library always survive: cleanup matches them.
func vaultConflictRecordPrefix(citekey, noteKey, library string) string {
	suffix := vaultConflictRecordSuffix(noteKey, library)
	const versionDigits = 20
	budget := max(vaultConflictNameMax-len(suffix)-versionDigits, 1)
	return truncateVaultFilename(sanitizeVaultFilename(citekey), budget) + suffix
}

func vaultConflictRecordSuffix(noteKey, library string) string {
	return "--" + sanitizeVaultFilename(noteKey) + "--" + vaultConflictLibraryTag(library) + "--remote-v"
}

// vaultResolveCommand is the resolve command for note n in the run's library:
// a group record carries --group, so the command reaches that group. It names
// the item key, or the file name when the item key is not unique: a citation
// key can be absent or shared by several items.
func vaultResolveCommand(n *pushNote, args string) string {
	group := ""
	if id, ok := strings.CutPrefix(canonicalVaultLibrary(n.runLibrary), "groups/"); ok {
		group = id
	}
	target := n.itemKey
	if n.sharedItemKey {
		target = filepath.Base(n.path)
	}
	return renderFollowUpCommand(group, shellSingleQuote, commandText("vault resolve"), commandValue(target), commandText(args))
}

// zoteroSelectLinkIn is the zotero://select link of key in library.
func zoteroSelectLinkIn(library, key string) string {
	segment := "library"
	if strings.HasPrefix(library, "groups/") {
		segment = library
	}
	return "zotero://select/" + segment + "/items/" + url.PathEscape(key)
}

// clearSolvedConflicts removes the conflict records of a note whose two sides
// agree again, so `vault conflicts` stops listing it.
func clearSolvedConflicts(outDir string, n *pushNote, res pushResult) pushResult {
	for _, kept := range removeConflictArtifacts(outDir, n) {
		if res.Note != "" {
			res.Note += "; "
		}
		res.Note += kept
	}
	return res
}

// removeConflictArtifacts removes the conflict records of note n, and of the
// child notes it was bound to before (replaced), in the run's library. A record
// named for another library is left alone, and so is one that
// names another file while a copy of n is in the vault. A record written
// before records were named for a library is removed when its own content
// shows it is n's; one whose library is unclear is left in place, and the
// returned messages say how to remove it.
func removeConflictArtifacts(outDir string, n *pushNote, replaced ...string) []string {
	dir := filepath.Join(outDir, vaultConflictsDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	// The citation key in a record's name can be an older one.
	var own []string
	for _, key := range append(replaced, n.state.NoteKey) {
		if key != "" {
			own = append(own, vaultConflictRecordSuffix(key, n.runLibrary))
		}
	}
	legacy := sanitizeVaultFilename(n.citekey+"--"+n.state.NoteKey) + "--remote-v"
	var kept []string
	for _, e := range entries {
		name := e.Name()
		stem, ok := strings.CutSuffix(name, ".md")
		if !ok || !e.Type().IsRegular() {
			continue
		}
		// Only the final version marker identifies a record. A citation key
		// can itself contain a different note's complete record prefix.
		const marker = "--remote-v"
		i := strings.LastIndex(stem, marker)
		if i < 0 {
			continue
		}
		prefix := stem[:i+len(marker)]
		if _, err := strconv.ParseUint(stem[len(prefix):], 10, 64); err != nil {
			continue
		}
		path := filepath.Join(dir, name)
		switch {
		case slices.ContainsFunc(own, func(suffix string) bool { return strings.HasSuffix(prefix, suffix) }):
			if n.sharedItemKey {
				if _, file := conflictRecordSubject(path); file != "" && file != conflictRecordFile(n) {
					continue
				}
			}
			_ = os.Remove(path)
		case prefix == legacy:
			owned, unclear := legacyConflictRecordOwner(path, n)
			switch {
			case owned:
				_ = os.Remove(path)
			case unclear != "":
				kept = append(kept, fmt.Sprintf("kept conflict record %s: it predates library-named records and %s; once you have checked it, remove it with: rm %s",
					name, unclear, shellSingleQuote(path)))
			}
		}
	}
	return kept
}

// conflictRecordSubject reads which library's note and which vault file a
// conflict record is about; either is "" when the record does not say.
func conflictRecordSubject(path string) (library, file string) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: a record inside the user's own vault conflicts folder.
	if err != nil {
		return "", ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.HasPrefix(line, "## ") {
			break // The quoted note bodies can contain the same labels.
		}
		if link, ok := strings.CutPrefix(line, "- Zotero note: "); ok {
			library = libraryFromZoteroSelect(strings.TrimSpace(link))
		}
		if name, ok := strings.CutPrefix(line, "- Vault note: "); ok {
			file = strings.TrimSpace(name)
		}
	}
	return library, file
}

// conflictRecordFile is n's file as its conflict records name it.
func conflictRecordFile(n *pushNote) string {
	return "[[" + markdownInlineText(strings.TrimSuffix(filepath.Base(n.path), ".md")) + "]]"
}

// legacyConflictRecordOwner decides from its own content whether a conflict
// record without a library in its name is note n's. It is not n's when it names
// another vault note or its Zotero link names another library. It is n's when
// that link names n's library by ID. Otherwise its child note key, which n
// binds, decides: it is n's unless a note the run does not own binds that key
// too and nothing in the record tells the two apart; then unclear says why.
func legacyConflictRecordOwner(path string, n *pushNote) (owned bool, unclear string) {
	linkLibrary, vaultNote := conflictRecordSubject(path)
	switch {
	case vaultNote != "" && vaultNote != conflictRecordFile(n):
		return false, ""
	case linkLibrary != "" && vaultLibrariesDiffer(linkLibrary, n.runLibrary):
		return false, ""
	case linkLibrary != "" && linkLibrary != vaultPersonalLibrary:
		return true, ""
	}
	for _, other := range n.otherNoteKeys[n.state.NoteKey] {
		// A link naming "the personal library" still tells a record apart
		// from a group's note; nothing tells it apart from another personal
		// account's note or from a note that names no library.
		if linkLibrary == "" || other == "" || strings.HasPrefix(other, "users/") {
			return false, "another vault note the run does not own binds child note " + n.state.NoteKey + ", so its library is unclear"
		}
	}
	return true, ""
}

// --- Zotero note API ---

type childNoteCreateResult struct {
	Key        string
	Rejected   bool // with an error: Zotero did not create a note
	Reconciled bool
	Diverged   bool // the adopted child's body is not the one that was to be written
}

type childNoteCreateConflict struct {
	Evidence pushRecoveryEvidence
	Cause    error
}

func (e *childNoteCreateConflict) Error() string {
	if len(e.Evidence.CandidateKeys) == 0 && apiStatus(e.Cause) == 412 {
		return fmt.Sprintf(
			"an identical note create under %s was accepted earlier and no live matching child note remains (it was deleted, or its content changed); Zotero will not accept the same create again inside its write-token window",
			e.Evidence.ParentKey,
		)
	}
	return fmt.Sprintf(
		"note create may have committed, but reconciliation found %d matching child note(s) under %s; candidates: %v",
		len(e.Evidence.CandidateKeys), e.Evidence.ParentKey, e.Evidence.CandidateKeys,
	)
}

func (e *childNoteCreateConflict) Unwrap() error {
	return e.Cause
}

// createChildNote creates the managed child note under a deterministic write
// token. A lost response is reconciled against the parent's children, and a
// later run replays the token, which Zotero refuses once it has finished the
// earlier request. Zotero answers any reuse of a token with 412 whether
// or not the object it created still exists, so a deliberate re-create after
// the note was deleted must not reuse the original token: replaces names the
// deleted note's key, and binds the token to that intent. Retrying the same
// re-create reuses the same key and so the same token.
// Before a fresh POST, discover any existing managed child independently of its
// content: a previous create may have landed before its local binding was saved.
// beforePost, when set, runs only when a create is about to be sent.
func createChildNote(c *client.Client, parentKey, noteHTML, replaces string, beforePost func() error) (childNoteCreateResult, error) {
	existing, err := findChildNoteCreate(c, parentKey, noteHTML, nil, false)
	if err != nil || existing.Key != "" {
		return existing, err
	}
	if beforePost != nil {
		if err := beforePost(); err != nil {
			return childNoteCreateResult{}, err
		}
	}
	body := []map[string]any{{
		"itemType":   "note",
		"parentItem": parentKey,
		"note":       noteHTML,
	}}
	token := writeToken(parentKey, noteHTML)
	if replaces != "" {
		token = writeToken(parentKey, noteHTML, "recreate", replaces)
	}
	headers := map[string]string{"Zotero-Write-Token": token}
	data, _, err := c.PostWithHeaders("/items", body, headers)
	if err != nil {
		if apiStatus(err) == 412 || client.IsAmbiguousWriteError(err) {
			return reconcileChildNoteCreate(c, parentKey, noteHTML, err)
		}
		return childNoteCreateResult{Rejected: isRejectedWrite(err)}, err
	}
	var resp struct {
		Success map[string]string          `json:"success"`
		Failed  map[string]json.RawMessage `json:"failed"`
	}
	if uerr := json.Unmarshal(data, &resp); uerr != nil {
		return reconcileChildNoteCreate(c, parentKey, noteHTML, fmt.Errorf("parsing create response: %w", uerr))
	}
	if len(resp.Failed) > 0 {
		return childNoteCreateResult{Rejected: true}, fmt.Errorf("Zotero rejected the note: %s", string(data))
	}
	key := resp.Success["0"]
	if key == "" {
		return reconcileChildNoteCreate(c, parentKey, noteHTML, fmt.Errorf("create succeeded but no note key returned: %s", string(data)))
	}
	return childNoteCreateResult{Key: key}, nil
}

// createManagedNote creates n's child note, or finds the managed child already
// there. It saves the create intent first, so a lost binding can later be proven
// to be this file's own write. A rejected create takes its intent back, so that
// a child found later is not taken for it.
func createManagedNote(c *client.Client, n *pushNote, srcHash, desiredHTML string) (childNoteCreateResult, error) {
	before := n.state
	created, err := createChildNote(c, n.itemKey, desiredHTML, n.state.NoteKey, func() error {
		return recordPendingPush(n, srcHash, desiredHTML)
	})
	if created.Rejected {
		if clearErr := writeNoteState(n.path, before); clearErr != nil {
			return created, fmt.Errorf("note create rejected (%w), but clearing its pending intent failed: %w", err, clearErr)
		}
		n.state = before
	}
	return created, err
}

// bindAdoptedNote binds n to a managed child whose body is not what n would
// write now. Only the saved create intent proves that the body is n's own; the
// baseline is then clean. Any other body gets a baseline that matches neither
// side, so push and pull report a conflict until the user resolves it.
func bindAdoptedNote(c *client.Client, n *pushNote, noteKey string) (own bool, liveVer int, liveHTML string, err error) {
	liveVer, liveHTML, err = getNote(c, noteKey, n.itemKey, n.library)
	if err != nil {
		return false, 0, "", fmt.Errorf("reading the existing child note %s: %w", noteKey, err)
	}
	st := pushState{Schema: noteStateSchema, NoteKey: noteKey, Renderer: vaultRenderer}
	if n.state.PendingRemoteHash != "" && knownVaultRenderer(cmp.Or(n.state.PendingRenderer, n.state.Renderer)) != vaultRenderer {
		// This child is an older one, or the one of the create, edited since.
		st.Renderer = vaultUnknownRenderer
	}
	if own = n.isPendingWrite(liveHTML); own {
		st.Renderer = n.pendingRenderer(noteDigest(liveHTML))
		st.NoteVersion, st.SourceHash, st.RemoteHash = liveVer, n.state.PendingSourceHash, sha256hex(liveHTML)
	}
	if err := writeNoteState(n.path, st); err != nil {
		return false, 0, "", err
	}
	n.state = st
	return own, liveVer, liveHTML, nil
}

func reconcileChildNoteCreate(c *client.Client, parentKey, noteHTML string, createErr error) (childNoteCreateResult, error) {
	return findChildNoteCreate(c, parentKey, noteHTML, createErr, true)
}

func findChildNoteCreate(c *client.Client, parentKey, noteHTML string, createErr error, exact bool) (childNoteCreateResult, error) {
	if err := validateKeyArg("item", parentKey); err != nil {
		return childNoteCreateResult{}, errors.Join(createErr, err)
	}
	const pageSize = 100
	desired := noteDigest(noteHTML)
	var matches []string
	diverged := false
	for start := 0; ; start += pageSize {
		data, _, err := c.GetFromWriteBaseWithVersion(
			"/items/"+url.PathEscape(parentKey)+"/children",
			map[string]string{
				"itemType": "note",
				"limit":    strconv.Itoa(pageSize),
				"start":    strconv.Itoa(start),
			},
		)
		if err != nil {
			return childNoteCreateResult{}, fmt.Errorf("reconciling a possibly committed note create: %w", errors.Join(createErr, err))
		}
		// A null page must not read as "no managed child exists": createChildNote
		// POSTs a second managed note whenever discovery finds nothing.
		rows, err := decodeListPage[struct {
			Key  string `json:"key"`
			Data struct {
				ItemType   string    `json:"itemType"`
				ParentItem string    `json:"parentItem"`
				Note       string    `json:"note"`
				Deleted    trashFlag `json:"deleted"`
			} `json:"data"`
		}](data, fmt.Sprintf("child notes of %s at start %d while reconciling a possibly committed create", parentKey, start))
		if err != nil {
			return childNoteCreateResult{}, errors.Join(createErr, err)
		}
		for _, row := range rows {
			if row.Data.ItemType != "note" || row.Data.Deleted != 0 || row.Data.ParentItem != parentKey {
				continue
			}
			if !isManagedNoteHTML(row.Data.Note) {
				continue
			}
			if exact && noteDigest(row.Data.Note) != desired {
				continue
			}
			if err := validateKeyArg("item", row.Key); err != nil {
				continue
			}
			matches = append(matches, row.Key)
			diverged = noteDigest(row.Data.Note) != desired
		}
		if len(rows) < pageSize {
			break
		}
	}
	sort.Strings(matches)
	if len(matches) == 1 {
		return childNoteCreateResult{Key: matches[0], Reconciled: true, Diverged: diverged}, nil
	}
	if !exact && len(matches) == 0 {
		return childNoteCreateResult{}, nil
	}
	return childNoteCreateResult{}, &childNoteCreateConflict{
		Evidence: pushRecoveryEvidence{
			State:         "committed_unknown",
			ParentKey:     parentKey,
			ContentSHA256: sha256hex(noteHTML),
			CandidateKeys: matches,
		},
		Cause: createErr,
	}
}

func patchNote(c *client.Client, noteKey, noteHTML string, version int) (bool, error) {
	// Note keys come from vault state comments; encode the path segment before
	// building the Zotero API path.
	if err := validateKeyArg("item", noteKey); err != nil {
		return false, err
	}
	path := "/items/" + url.PathEscape(noteKey)
	body := map[string]any{"note": noteHTML}
	_, detail, err := patchWithVersionGuard(c, path, body, version)
	if err != nil {
		return false, err
	}
	evidence, _ := detail.(map[string]any)
	return evidence["reconciled"] == true, nil
}

// errNoteBindingMismatch marks a vault state binding whose note key is not, in
// Zotero, a child note of the vault note's item. Callers refuse the operation.
var errNoteBindingMismatch = errors.New("vault note binding does not match Zotero")

// getNote reads a bound note and returns its version and HTML. It refuses (with
// errNoteBindingMismatch) unless Zotero files noteKey as a child note of
// parentKey: the vault state comment is user-editable and can be copied between
// files, so a reachable key is not proof that the note belongs to this item.
//
// library is the vault note's recorded zotero_library. When set, the response
// itself must name that library. The configured user ID cannot prove it: a
// keyless local read goes to /api/users/0, which serves whichever account the
// desktop is signed in to, and another account can hold the same keys.
func getNote(c *client.Client, noteKey, parentKey, library string) (int, string, error) {
	// Encode the state-derived note key as one path segment rather than allowing
	// slashes/dots to reshape the URL.
	if err := validateKeyArg("item", noteKey); err != nil {
		return 0, "", err
	}
	data, ver, err := c.GetWithVersion("/items/"+url.PathEscape(noteKey), nil)
	if err != nil {
		return 0, "", err
	}
	var obj struct {
		Version int               `json:"version"`
		Library servedLibraryJSON `json:"library"`
		Data    struct {
			ItemType   string `json:"itemType"`
			ParentItem string `json:"parentItem"`
			Note       string `json:"note"`
		} `json:"data"`
	}
	if uerr := json.Unmarshal(data, &obj); uerr != nil {
		return 0, "", fmt.Errorf("parsing note: %w", uerr)
	}
	if library != "" {
		served := obj.Library.segment()
		if served == "" {
			return 0, "", fmt.Errorf("%w: Zotero did not say which library serves note %s, and the vault note records %s; refusing to treat it as this note",
				errNoteBindingMismatch, noteKey, library)
		}
		if served != library {
			return 0, "", fmt.Errorf("%w: Zotero serves note %s from library %s, but the vault note records %s; refusing to treat it as this note",
				errNoteBindingMismatch, noteKey, served, library)
		}
	}
	if parentKey == "" || obj.Data.ItemType != "note" || obj.Data.ParentItem != parentKey {
		return 0, "", fmt.Errorf("%w: Zotero item %s is not a child note of item %q (itemType %q, parentItem %q); fix the vault note's zotero_key or state comment",
			errNoteBindingMismatch, noteKey, parentKey, obj.Data.ItemType, obj.Data.ParentItem)
	}
	if ver == 0 {
		ver = obj.Version
	}
	return ver, obj.Data.Note, nil
}

// servedLibraryJSON is the `library` object of a Zotero item response.
type servedLibraryJSON struct {
	Type string `json:"type"`
	ID   any    `json:"id"`
}

// segment returns the library as an API segment ("users/<id>" or
// "groups/<id>"), or "" when the response does not identify one. A signed-out
// desktop reports user id 0 (Zotero.Library.libraryTypeID falls back to 0),
// which names no account.
func (l servedLibraryJSON) segment() string {
	id, ok := l.ID.(float64)
	if !ok || id <= 0 || id != float64(int64(id)) {
		return ""
	}
	switch l.Type {
	case "user":
		return "users/" + strconv.FormatInt(int64(id), 10)
	case "group":
		return "groups/" + strconv.FormatInt(int64(id), 10)
	}
	return ""
}

// fetchNoteVersions returns a key->version map for the given note keys, batched
// (Zotero accepts up to 50 itemKey values per request). Missing keys are absent
// from the map (treated as remotely deleted).
//
// The read MUST bypass the response cache. Every version here becomes either a
// skip decision or an If-Unmodified-Since-Version precondition, and a cached
// map makes both wrong: a push that writes nothing leaves the map cached, so a
// remote edit inside the next five minutes is invisible to the diff, producing
// a silently skipped note or a guarded PATCH that 412s on a conflict that does
// not exist. GetWithVersion is the cache-bypassing read (see its doc comment);
// the header version it also returns describes the whole library rather than
// any one note, so it is discarded here. getNote above reads the same way.
func fetchNoteVersions(c *client.Client, keys []string) (map[string]int, error) {
	out := make(map[string]int, len(keys))
	for start := 0; start < len(keys); start += 50 {
		end := start + 50
		if end > len(keys) {
			end = len(keys)
		}
		for _, key := range keys[start:end] {
			if err := validateKeyArg("item", key); err != nil {
				return nil, err
			}
		}
		params := map[string]string{
			"itemKey": strings.Join(keys[start:end], ","),
			"format":  "versions",
		}
		data, _, err := c.GetWithVersion("/items", params)
		if err != nil {
			// A failed version fetch is unknown state, not absence; propagating
			// prevents false remote_deleted.
			return nil, fmt.Errorf("fetching Zotero note versions: %w", err)
		}
		var m map[string]int
		if err := json.Unmarshal(data, &m); err != nil {
			return nil, fmt.Errorf("parsing Zotero note versions: %w", err)
		}
		for k, v := range m {
			out[k] = v
		}
	}
	return out, nil
}

// --- rendering + hashing ---

// markdownToNoteHTML renders the Notes region as Zotero note HTML using the
// readable paragraph-verbatim strategy: blank-line-separated blocks become <p>,
// single newlines become <br>, every character is HTML-escaped, and no Markdown
// is interpreted. This reads as prose in Zotero while never corrupting wikilinks,
// tables, callouts, or code.
func markdownToNoteHTML(citekey, md string) string {
	var b strings.Builder
	b.WriteString(managedNoteHeader(citekey))
	// Pull preserves characters that can form Markdown HTML/entities as
	// entities, outside code. Decode that transport form before the single
	// canonical HTML escape so repeated pull/push cycles cannot compound
	// escapes.
	for _, block := range splitParagraphs(unescapeMarkdownHTML(md)) {
		b.WriteString("<p>")
		for i, ln := range strings.Split(block, "\n") {
			if i > 0 {
				b.WriteString("<br>")
			}
			b.WriteString(html.EscapeString(encodeNoteSpaces(ln)))
		}
		b.WriteString("</p>")
	}
	return b.String()
}

// managedNoteHeader is the title and ownership line of every note push writes.
func managedNoteHeader(citekey string) string {
	return "<h1>Obsidian notes — " + html.EscapeString(cmp.Or(citekey, "vault")) + "</h1>" +
		"<p><em>" + vaultNoteOwnerLine + "</em></p>"
}

// The cleaner and the editor keep these forms; htmlNoteToMarkdown decodes them
// with decodeNoteSpaces. U+2063 (invisible separator) marks a tab and a typed
// no-break space apart from the plain space carriers.
const (
	noteTab  = "\u2003\u2063"
	noteNBSP = "\u00a0\u2063"
)

// bareNBSP is a no-break space alone between two words. A space carrier always
// touches other whitespace or a line edge, so this one was typed in Zotero.
var (
	bareNBSP         = regexp.MustCompile(`([^\s\x{00a0}\x{2003}\x{2063}])\x{00a0}([^\s\x{00a0}\x{2003}\x{2063}])`)
	noteSpaceDecoder = strings.NewReplacer(noteTab, "\t", noteNBSP, "\u00a0", "\u00a0", " ")
)

func decodeNoteSpaces(md string) string {
	// Twice: matches cannot overlap, as in "a\u00a0b\u00a0c".
	for range 2 {
		md = bareNBSP.ReplaceAllString(md, "$1"+noteNBSP+"$2")
	}
	return noteSpaceDecoder.Replace(md)
}

// encodeNoteSpaces carries the whitespace of one line through Zotero, which
// collapses runs and trims line edges. A single space between words, the
// common case, stays as it is.
func encodeNoteSpaces(line string) string {
	var b strings.Builder
	for i := 0; i < len(line); {
		end := i
		for end < len(line) && (line[end] == ' ' || line[end] == '\t') {
			end++
		}
		if end == i {
			r, size := utf8.DecodeRuneInString(line[i:])
			if r == '\u00a0' {
				b.WriteString(noteNBSP)
			} else {
				b.WriteString(line[i : i+size])
			}
			i += size
			continue
		}
		if line[i:end] == " " && i > 0 {
			b.WriteByte(' ')
		} else {
			for k := i; k < end; k++ {
				switch {
				case line[k] == '\t':
					b.WriteString(noteTab)
				case k == i && i > 0 && end < len(line):
					b.WriteByte(' ')
				default:
					b.WriteString("\u00a0")
				}
			}
		}
		i = end
	}
	return b.String()
}

// splitParagraphs splits on blank lines into trimmed non-empty blocks.
func splitParagraphs(s string) []string {
	var blocks []string
	var cur []string
	flush := func() {
		if len(cur) > 0 {
			block := strings.Trim(strings.Join(cur, "\n"), "\n")
			if strings.TrimSpace(block) != "" {
				blocks = append(blocks, block)
			}
			cur = nil
		}
	}
	for _, ln := range strings.Split(s, "\n") {
		if strings.TrimSpace(ln) == "" {
			flush()
			continue
		}
		cur = append(cur, ln)
	}
	flush()
	return blocks
}

func sha256hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func writeToken(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:16]) // 32 hex chars
}

// writeTokenMaxGenerations bounds how many times one create intent may be
// re-minted after Zotero reports its token already used with nothing live left
// to adopt.
const writeTokenMaxGenerations = 8

// writeTokenGeneration derives the nth token for one create intent. Zotero
// answers any reuse of a write token with 412, whether or not the object it
// created still exists, so a create whose earlier twin was deleted needs the
// next generation. Generation 0 is base itself; a retry of the same intent walks
// the same sequence, so a lost response still replays the token it sent.
func writeTokenGeneration(base string, generation int) string {
	if generation == 0 {
		return base
	}
	return writeToken(base, "generation", strconv.Itoa(generation))
}

func apiStatus(err error) int {
	var ae *client.APIError
	if errors.As(err, &ae) {
		return ae.StatusCode
	}
	return 0
}

// pushErr maps a write error to a concise, actionable message (read-only guard,
// version conflict, etc.) by reusing the shared classifier.
func pushErr(err error, flags *rootFlags) string {
	if ce := classifyAPIError(err, flags); ce != nil {
		return ce.Error()
	}
	return err.Error()
}

// --- shared output dir resolution ---

func resolveVaultOutDir(flags *rootFlags, flagOut string) (string, error) {
	outDir := strings.TrimSpace(flagOut)
	if outDir == "" {
		if vc := vaultConfig(flags); vc != nil {
			resolved, err := vaultResolveOut(vc)
			if err != nil {
				return "", err
			}
			outDir = resolved
		}
	}
	if outDir == "" {
		return "", usageErr(fmt.Errorf("no vault directory: pass --vault <dir> or set [vault].root in config"))
	}
	return outDir, nil
}

// --- report ---

type vaultWriteReport struct {
	Out      string         `json:"out"`
	DryRun   bool           `json:"dry_run"`
	Preview  bool           `json:"preview"`
	Counts   map[string]int `json:"counts"`
	Results  []pushResult   `json:"results"`
	Warnings []string       `json:"warnings,omitempty"`
}

func printVaultWriteReport(cmd *cobra.Command, results []pushResult, outDir string, flags *rootFlags, preview bool, doneVerb, dryVerb string, warningSlices ...[]string) error {
	var warnings []string
	for _, slice := range warningSlices {
		warnings = append(warnings, slice...)
	}
	counts := map[string]int{}
	for _, r := range results {
		counts[r.Status]++
	}
	if flags.asJSON {
		if err := printRunReport(cmd.OutOrStdout(), vaultWriteReport{
			Out:      outDir,
			DryRun:   flags.dryRun,
			Preview:  preview,
			Counts:   counts,
			Results:  results,
			Warnings: warnings,
		}, flags, !preview); err != nil {
			return err
		}
	} else {
		out := cmd.OutOrStdout()
		verb := doneVerb
		if preview {
			verb = dryVerb
		}
		fmt.Fprintf(out, "%s notes from %s: %s\n", verb, outDir, summarizeCounts(counts))
		for _, r := range results {
			if r.Status == "unchanged" {
				continue
			}
			line := fmt.Sprintf("  [%s] %s", r.Status, sanitizeForTerminal(r.File))
			if r.Note != "" {
				line += " — " + sanitizeErrorForTerminal(r.Note)
			}
			fmt.Fprintln(out, line)
		}
		for _, warning := range warnings {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", sanitizeForTerminal(warning))
		}
	}
	return markRendered(withCancelCause(cmd.Context(), vaultReportExit(cmd.Name(), counts, len(warnings))))
}

// vaultAppliedStatuses are the result words that mean a note write landed.
var vaultAppliedStatuses = []string{"created", "updated", "converged", "pulled", "recreated", "reconciled", "resolved"}

// vaultReportExit maps a vault write report to its exit error. A conflict
// (conflict, would_conflict: a lost precondition) exits 1 everywhere. Exit 13
// means part of the run landed and part failed for a non-conflict reason
// (failed, remote_deleted) or part of the vault was unreadable (warnings).
// Nothing applied and a hard failure is a plain failure (exit 1).
func vaultReportExit(name string, counts map[string]int, warnings int) error {
	conflicts := counts["conflict"] + counts["would_conflict"]
	hard := counts["failed"] + counts["remote_deleted"]
	if warnings == 0 && hard == 0 && conflicts == 0 {
		return nil
	}
	applied := 0
	for _, status := range vaultAppliedStatuses {
		applied += counts[status]
	}
	reasons := make([]string, 0, 3)
	if warnings > 0 {
		reasons = append(reasons, fmt.Sprintf("%d warnings", warnings))
	}
	if hard > 0 {
		reasons = append(reasons, fmt.Sprintf("%d note failures", hard))
	}
	if conflicts > 0 {
		reasons = append(reasons, fmt.Sprintf("%d conflicts", conflicts))
	}
	err := fmt.Errorf("vault %s: %s; results incomplete", name, strings.Join(reasons, ", "))
	if warnings > 0 || (hard > 0 && applied > 0) {
		return degradedErr(err)
	}
	return err
}

func summarizeCounts(counts map[string]int) string {
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%d %s", counts[k], k))
	}
	if len(parts) == 0 {
		return "no notes"
	}
	return strings.Join(parts, ", ")
}
