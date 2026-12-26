// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// `attachments add` — attach a local file to an EXISTING item as a synced
// stored (imported_file) child through the Zotero Web API's three-step
// file-upload protocol: create child -> authorize upload -> upload + register.
// https://www.zotero.org/support/dev/web_api/v3/file_upload
//
// Retry safety: before creating anything, the parent's imported_file children
// are reconciled by filename + registered MD5. An identical retry no-ops, and a
// crashed run's pending child (no registered file, with the title and content
// type this run would create) is resumed. Different content under the same
// filename, or a pending child that does not match, is a conflict — never a
// silent overwrite.

package cli

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // G501: Zotero's upload protocol identifies file content by MD5; not a security primitive here.
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

// usesConnectorReparentRoute is the single definition of "this invocation takes
// the connector re-parent route". Both the command and the storage precondition
// that waives itself for that route ask this one function, so the waiver and the
// behaviour cannot drift apart in separate files.
func usesConnectorReparentRoute(mode string, flags *rootFlags) bool {
	return strings.TrimSpace(mode) == "stored" && strings.TrimSpace(flags.via) == "connector"
}

// zoteroItemKeyRE keeps user-supplied keys out of URL path tricks; real Zotero
// keys are 8 uppercase alphanumerics, tolerated up to 32 for forks/tests.
var zoteroItemKeyRE = regexp.MustCompile(`^[A-Za-z0-9]{1,32}$`)

func newAttachmentsCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "attachments",
		Short: "Attachment file operations",
	}
	cmd.AddCommand(newAttachmentsAddCmd(flags))
	cmd.AddCommand(newAttachmentsRestoreCmd(flags))
	cmd.AddCommand(newAttachmentsStripWriteMarkersCmd(flags))
	return cmd
}

// newAttachmentsAddCmd uploads a local file as a stored child of an existing item.
func newAttachmentsAddCmd(flags *rootFlags) *cobra.Command {
	var mode, legacyMode string
	var title string

	cmd := &cobra.Command{
		Use:   "add <parent-key> <file>",
		Short: "Attach a local file to an existing item",
		Long: `Attach a local file (typically a PDF) to an existing item. Mode "stored"
uploads an imported_file child that syncs to all devices. Mode "linked-file"
records the absolute local path without consuming Zotero storage quota; the
bytes remain local to this machine.

A stored upload through the Zotero Web API always lands in Zotero's OWN cloud
storage and is billed against that storage plan. When Zotero desktop keeps files
elsewhere (a personal WebDAV server, or file syncing turned off) that upload is
refused rather than silently misrouted.

--via connector is the local route for that case. Zotero's connector cannot
attach to an item that already exists, so this creates a temporary parent and
the file in one connector session — putting the bytes in whatever file store the
desktop actually uses — then moves the attachment onto your item and trashes the
temporary parent. Moving it relocates no bytes: every storage name derives from
the attachment's own key, not its parent's. Requires Zotero desktop running,
and write access for the move: a zotero.org key or, without one, the permission
that 'zotio auth local' gets from Zotero 10.

The route is opt-in and never chosen by --via auto, because it creates and
trashes a temporary item in your library. Pass --allow-zotero-cloud instead to
accept the cloud upload.

All routes are retry-safe. Stored files reconcile by filename and registered
MD5, and linked files by absolute path. The connector route reconciles on
content hash alone, because Zotero names the stored file after the parent item
rather than after your file: an identical retry no-ops, a run interrupted
before the move is resumed rather than duplicated. Every connector retry cleans
up empty temporary parents left by earlier runs once they are more than seven
minutes old, even if the new upload fails. A retry issued before Zotero has
registered the hash of an interrupted upload waits for the hash, and stops with
an error instead of adding a second copy if it does not appear. One limit
remains: two simultaneous runs against one item can both add a copy.

By default this previews the planned attachment; apply with --yes.`,
		Args: cobra.ExactArgs(2),
		Annotations: map[string]string{
			"zotio:method": "POST",
			"zotio:path":   "/items/{key}/file",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("mode") {
				if !flags.quiet {
					fmt.Fprintln(cmd.ErrOrStderr(), "Flag --mode has been deprecated, use --attach-mode")
				}
				if cmd.Flags().Changed("attach-mode") {
					return usageErr(fmt.Errorf("--mode is the deprecated name of --attach-mode; pass only --attach-mode"))
				}
				mode = legacyMode
			}
			mode = strings.TrimSpace(mode)
			if mode != "stored" && mode != "linked-file" {
				return usageErr(fmt.Errorf("--attach-mode must be stored or linked-file"))
			}
			parentKey := strings.TrimSpace(args[0])
			if err := validateKeyArg("item", parentKey); err != nil {
				return err
			}
			var req storedUploadRequest
			var err error
			if mode == "linked-file" {
				if err := refuseGroupLinkedFile(flags); err != nil {
					return err
				}
				req, err = newLinkedFileRequest(parentKey, args[1], title)
			} else {
				req, err = newStoredUploadRequest(parentKey, args[1], title)
			}
			if err != nil {
				return err
			}

			// --via connector selects the local route: create a temporary parent
			// plus the file in one connector session, move the attachment onto
			// the real item, trash the temporary parent. It is never selected by
			// "auto", because creating and trashing an item in the operator's
			// library is not a routing detail they should discover afterwards.
			viaConnector := usesConnectorReparentRoute(mode, flags)
			if viaConnector {
				cfg, err := flags.loadConfig()
				if err != nil {
					return err
				}
				if writeGroupID(cfg, flags.group) != "" {
					return usageErr(fmt.Errorf("--via connector cannot honor --group or a group base URL; the desktop connector has no group parameter"))
				}
				if strings.TrimSpace(flags.connectorTarget) != "" {
					return usageErr(fmt.Errorf("attachments add --via connector files under the item you name; remove --connector-target"))
				}
				// The connector can store the file but cannot move it onto the
				// item. Without a route for that edit nothing may start: the file
				// would stay under a temporary parent.
				if resolveMutationMode(flags).Apply && cfg.AuthHeader() == "" && !flags.takeLocalRoute(cmd.Context()) {
					return preconditionErr(fmt.Errorf("attachments add --via connector saves the file through Zotero desktop and then moves it onto the item, and that edit needs write access; nothing was sent: run 'zotio auth local' once (Zotero 10 or later), or 'zotio auth set-token --stdin' for a zotero.org key"))
				}
			}

			var c *client.Client
			if resolveMutationMode(flags).Apply {
				c, err = flags.newWriteClient()
				if err != nil {
					return err
				}
			}

			kind := "attachment_upload"
			var change string
			if mode == "linked-file" {
				kind = "attachment_link"
				change = "linked-file -> " + req.Path
			} else {
				change = fmt.Sprintf("stored -> %s (%d bytes, md5 %s)", req.Filename, req.Size, req.MD5[:8])
				if viaConnector {
					change += " via desktop connector, then re-parented"
				}
			}
			op := mutation.Op{
				ID:      "attachments.add:001:" + mode,
				Key:     parentKey,
				Kind:    kind,
				Changes: []mutation.Change{{Field: "attachment", Add: change}},
				Apply: func() (string, any, error) {
					if viaConnector {
						return applyConnectorReparentUpload(cmd.Context(), cmd, flags, c, req)
					}
					if mode == "linked-file" {
						return applyLinkedAttachment(c, req, flags)
					}
					req.ExistingParent = true
					return applyStoredUpload(cmd.Context(), c, req, flags)
				},
			}
			// The shared terminal preview prints only each op's kind and key, which
			// is identical for a cloud upload, a connector upload that creates and
			// trashes a temporary item, and a linked path. Describe the file and
			// the route in the preview; the applied result keeps the shared render.
			var previewLine func(mutation.Envelope) string
			if !resolveMutationMode(flags).Apply {
				previewLine = func(mutation.Envelope) string {
					return attachmentsAddPreviewText(req, mode, viaConnector)
				}
			}
			env, runErr := runMutation(cmd.Context(), flags, "attachments.add", []mutation.Op{op})
			return renderMutationResult(cmd, flags, env, runErr, previewLine)
		},
	}
	cmd.Flags().StringVar(&mode, "attach-mode", "stored", "Attachment handling: stored (synced) or linked-file (local path)")
	// --mode is the pre-0.30 name. papio still passes it (its zotio floor
	// predates --attach-mode), so it stays accepted, hidden, with a stderr
	// deprecation note, until papio's floor reaches the release that added
	// --attach-mode.
	cmd.Flags().StringVar(&legacyMode, "mode", "stored", "Deprecated: use --attach-mode")
	_ = cmd.Flags().MarkHidden("mode")
	cmd.Flags().StringVar(&title, "title", "", "Attachment title (default: the file name)")
	return cmd
}

// refuseTrashedParent refuses to add a file to an item in the trash: the file
// would be out of sight, and gone with the item when the trash is emptied. A
// parent the write plane does not show yet is left to the create itself.
func refuseTrashedParent(c *client.Client, parentKey string, flags *rootFlags) error {
	body, _, err := c.GetWithVersion("/items/"+parentKey, nil)
	if isNotFoundOrLag(err) {
		return nil
	}
	if err != nil {
		return classifyAPIError(fmt.Errorf("reading target item %s: %w", parentKey, err), flags)
	}
	if itemAlreadyTrashed(body) {
		return trashedParentErr(flags, parentKey)
	}
	return nil
}

func trashedParentErr(flags *rootFlags, parentKey string) error {
	return usageErr(fmt.Errorf("target %s is in the trash; restore it first with '%s'", parentKey, libraryScopedCommand(flags, "zotio items restore "+parentKey+" --yes")))
}

// attachmentsAddPreviewText describes what an apply would do, for the terminal
// preview: the file, its mode, and the route with its side effects.
func attachmentsAddPreviewText(req storedUploadRequest, mode string, viaConnector bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Would attach a file to %s (preview; pass --yes to apply)\n", req.ParentKey)
	fmt.Fprintf(&b, "  file:  %s\n", sanitizeForTerminal(req.Path))
	switch {
	case mode == "linked-file":
		b.WriteString("  mode:  linked-file\n")
		b.WriteString("  route: records the absolute path only; no bytes are uploaded and no storage quota is used")
	case viaConnector:
		fmt.Fprintf(&b, "  size:  %d bytes, md5 %s\n", req.Size, req.MD5)
		b.WriteString("  mode:  stored\n")
		fmt.Fprintf(&b, "  route: Zotero desktop connector: creates a temporary parent item, saves the file under it, moves the attachment onto %s, then trashes the temporary parent", req.ParentKey)
	default:
		fmt.Fprintf(&b, "  size:  %d bytes, md5 %s\n", req.Size, req.MD5)
		b.WriteString("  mode:  stored\n")
		b.WriteString("  route: Zotero Web API upload into Zotero's own cloud storage, billed to the library owner's plan; refused when Zotero desktop keeps files elsewhere (pass --via connector for that case)")
	}
	return b.String()
}

// applyStoredUpload maps upload outcomes onto mutation-engine statuses so both
// `attachments add` and `import apply --attach-mode stored` report identically.
func applyStoredUpload(ctx context.Context, c *client.Client, req storedUploadRequest, flags *rootFlags) (string, any, error) {
	// Backstop for the routes preflight cannot decide in advance: import
	// apply's per-entry fallback to the Web route, and import pdf's
	// retro-attach onto an already-existing duplicate.
	if err := guardStoredUpload(ctx, flags, req.Route); err != nil {
		return "failed", nil, err
	}
	if c == nil {
		return "failed", nil, fmt.Errorf("missing write client")
	}
	if req.ExistingParent {
		if err := refuseTrashedParent(c, req.ParentKey, flags); err != nil {
			return "failed", nil, err
		}
	}
	outcome, err := uploadStoredAttachment(ctx, c, req, flags)
	var conflict *storedConflictError
	if errors.As(err, &conflict) {
		return "conflict", conflict.Error(), nil
	}
	if err != nil {
		if outcome.Key != "" {
			return failedStoredUploadWithChild(req, outcome, err)
		}
		return "failed", nil, err
	}
	if outcome.Status == storedUploadReused {
		return "no_op", map[string]any{"item_key": outcome.Key, "note": "identical stored attachment already present"}, nil
	}
	return "applied", map[string]any{"item_key": outcome.Key, "upload": outcome.Status}, nil
}

// failedStoredUploadWithChild reports an upload that failed after its child
// item existed on the server. A child this run created is a committed write, as
// is a registration that may have landed, so the detail carries "committed":
// that is what keeps the run in the mutation journal when nothing was applied.
// A child an earlier run created and this run only failed to finish added
// nothing, so it is reported without the marker.
func failedStoredUploadWithChild(req storedUploadRequest, outcome storedUploadOutcome, err error) (string, any, error) {
	detail := map[string]any{
		"item_key":   outcome.Key,
		"parent_key": req.ParentKey,
		"upload":     outcome.Status,
		"registered": false,
		"message":    err.Error(),
	}
	if outcome.Status == storedUploadUploaded || outcome.Uncertain {
		detail["committed"] = true
	}
	if outcome.Uncertain {
		detail["registered"] = "unknown"
		return "conflict", detail, err
	}
	return "failed", detail, err
}

func applyLinkedAttachment(c *client.Client, req storedUploadRequest, flags *rootFlags) (string, any, error) {
	if c == nil {
		return "failed", nil, fmt.Errorf("missing write client")
	}
	if err := refuseTrashedParent(c, req.ParentKey, flags); err != nil {
		return "failed", nil, err
	}
	key, created, err := ensureLinkedAttachment(c, req, flags)
	var conflict *storedConflictError
	if errors.As(err, &conflict) {
		return "conflict", conflict.Error(), nil
	}
	if err != nil {
		return "failed", nil, err
	}
	detail := map[string]any{"item_key": key, "path": req.Path}
	if !created {
		detail["note"] = "identical linked-file attachment already present"
		return "no_op", detail, nil
	}
	return "applied", detail, nil
}

// ensureLinkedAttachment returns the linked_file child for req and whether this
// run created it. A child found before any POST is pre-existing (false); a child
// found only by reconciling after this run's ambiguous or 412 POST is this run's
// own write (true), even though the response never said so.
func ensureLinkedAttachment(c *client.Client, req storedUploadRequest, flags *rootFlags) (string, bool, error) {
	if key, err := findLinkedAttachment(c, req.ParentKey, req.Path); err != nil {
		return "", false, err
	} else if key != "" {
		return key, false, nil
	}
	tokenHash := sha256.Sum256([]byte("zotio.attachments.add.linked\x00" + req.ParentKey + "\x00" + req.Path))
	token := hex.EncodeToString(tokenHash[:16])
	item := map[string]any{
		"itemType": "attachment", "linkMode": "linked_file", "parentItem": req.ParentKey,
		"title": req.Title, "path": req.Path, "contentType": req.ContentType,
	}
	var resp json.RawMessage
	for generation := 0; ; generation++ {
		var err error
		resp, _, err = c.PostWithHeaders("/items", []map[string]any{item}, map[string]string{"Zotero-Write-Token": writeTokenGeneration(token, generation)})
		if err == nil {
			break
		}
		var respErr *client.APIError
		if client.IsAmbiguousWriteError(err) || (errors.As(err, &respErr) && respErr.StatusCode == http.StatusPreconditionFailed) {
			key, reconcileErr := findLinkedAttachment(c, req.ParentKey, req.Path)
			if reconcileErr == nil && key != "" {
				// The lookup before dispatch found no child, so this one is the
				// create whose response was lost: created, not pre-existing.
				return key, true, nil
			}
			// A used token with no live attachment left means the earlier one
			// was deleted: a deliberate re-add takes the next token.
			if reconcileErr == nil && respErr != nil && generation+1 < writeTokenMaxGenerations {
				continue
			}
			return "", false, &storedConflictError{fmt.Sprintf(
				"the create of linked file %q under %s may have been submitted, but no matching attachment was found; review the item manually: %v",
				req.Path, req.ParentKey, err)}
		}
		return "", false, classifyAPIError(err, flags)
	}
	key, ok := createdItemKey(resp)
	if !ok {
		if refused := importRejection(resp); refused != nil && checkBatchEnvelope(resp, 1) == nil {
			return "", false, refused
		}
		return "", false, fmt.Errorf("could not read created linked-file attachment key from /items response")
	}
	return key, true, nil
}

func findLinkedAttachment(c *client.Client, parentKey, path string) (string, error) {
	rows, err := attachmentChildRows(c, parentKey)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if row.Data.ItemType == "attachment" && row.Data.LinkMode == "linked_file" && row.Data.Path == path && row.Data.Deleted == 0 {
			return row.Key, nil
		}
	}
	return "", nil
}

// findLinkedURLAttachment reports an existing, untrashed linked_url child of
// parentKey pointing at url, read from the WRITE plane. `items enrich` guards
// its linked-url POST with it: the work queue is a mirror query that cannot see
// a child created since the last sync, so a repeated run would otherwise stack
// duplicate links on one item. The desktop plane lags a Web write by a sync
// cycle, so it cannot answer this question.
func findLinkedURLAttachment(ctx context.Context, r writePlaneReader, parentKey, url string) (string, error) {
	if url == "" {
		return "", nil
	}
	for start := 0; ; start += connectorChildrenPageSize {
		params := map[string]string{
			"itemType": "attachment",
			"limit":    strconv.Itoa(connectorChildrenPageSize),
			"start":    strconv.Itoa(start),
		}
		data, _, err := r.GetFromWriteBaseWithVersionContext(ctx, "/items/"+parentKey+"/children", params)
		if err != nil {
			return "", fmt.Errorf("listing children of %s: %w", parentKey, err)
		}
		page, err := decodeListPage[childRow](data, fmt.Sprintf("children of %s at start %d", parentKey, start))
		if err != nil {
			return "", err
		}
		for _, row := range page {
			if row.Data.ItemType == "attachment" && row.Data.LinkMode == "linked_url" && row.Data.URL == url && row.Data.Deleted == 0 {
				return row.Key, nil
			}
		}
		if len(page) < connectorChildrenPageSize {
			return "", nil
		}
	}
}

// storedUploadRequest carries everything the upload protocol needs for one file.
type storedUploadRequest struct {
	ParentKey   string
	Path        string
	Filename    string
	Title       string
	ContentType string
	Size        int64
	MD5         string
	MtimeMS     int64
	WriteToken  string
	// Route words the storage guard's refusal; the zero value makes no claim.
	Route storedUploadRoute
	// ExistingParent says that this run did not create the parent, so it may be
	// in the trash.
	ExistingParent bool
}

// Upload outcome statuses.
const (
	storedUploadUploaded = "uploaded" // fresh child created and file registered
	storedUploadResumed  = "resumed"  // pending child from an earlier run completed
	storedUploadReused   = "reused"   // identical file already attached; no write
)

// storedUploadOutcome reports which path the protocol took.
//
// Key is set whenever a child item exists on the server, including when the
// upload failed after it was created: the caller needs it to leave durable
// evidence of that write. Uncertain marks a registration whose response never
// arrived, so the file may or may not be registered.
type storedUploadOutcome struct {
	Key       string
	Status    string
	Uncertain bool
}

// registrationUncertainError is the final registration request's lost
// response. The file may already be registered, so it is not a definitive
// failure and must not be reported as one.
type registrationUncertainError struct{ err error }

func (e *registrationUncertainError) Error() string { return e.err.Error() }
func (e *registrationUncertainError) Unwrap() error { return e.err }

// storedConflictError marks outcomes that need human review; callers report
// them as mutation status "conflict" rather than a hard failure.
type storedConflictError struct{ msg string }

func (e *storedConflictError) Error() string { return e.msg }

// newStoredUploadRequest validates the local file and precomputes the protocol
// inputs (MD5, mtime, content type, deterministic write token). Reading the
// file here keeps preview network-free while showing real plan evidence.
//
// The digest streams and only the content-type probe is retained. Holding the
// whole file meant a stored upload cost its size in resident memory from plan
// through apply, and the upload then copied it again; size and mtime are
// enough to describe the payload, and the bytes are re-read from disk at the
// moment they are sent.
func newStoredUploadRequest(parentKey, path, title string) (storedUploadRequest, error) {
	absPath, info, filename, title, err := attachmentFileDetails(path, title)
	if err != nil {
		return storedUploadRequest{}, err
	}
	md5hex, err := fileMD5(absPath)
	if err != nil {
		return storedUploadRequest{}, fmt.Errorf("reading attachment: %w", err)
	}
	probe, err := readAttachmentContentProbe(absPath)
	if err != nil {
		return storedUploadRequest{}, fmt.Errorf("reading attachment: %w", err)
	}
	req := storedUploadRequest{
		Path:        absPath,
		Filename:    filename,
		Title:       title,
		ContentType: storedAttachmentContentType(filename, probe),
		Size:        info.Size(),
		MD5:         md5hex,
		MtimeMS:     info.ModTime().UnixMilli(),
	}
	bindStoredUploadParent(&req, parentKey)
	return req, nil
}

func bindStoredUploadParent(req *storedUploadRequest, parentKey string) {
	req.ParentKey = parentKey
	token := sha256.Sum256([]byte("zotio.attachments.add\x00" + parentKey + "\x00" + req.Filename + "\x00" + req.MD5))
	req.WriteToken = hex.EncodeToString(token[:16])
}

// fileMD5 streams the digest so hashing does not scale memory with file size.
// Zotero's upload authorization is keyed by MD5, so the algorithm is fixed by
// the protocol.
func fileMD5(path string) (string, error) {
	file, err := os.Open(path) //nolint:gosec // G304: uploading a user-named local file is the command's purpose.
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	return attachmentMD5(file)
}

func attachmentMD5(src io.Reader) (string, error) {
	digest := md5.New() //nolint:gosec // G401: Zotero identifies stored files by MD5.
	if _, err := io.Copy(digest, src); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// newLinkedFileRequest records only file metadata. Linked files are never
// uploaded, so do not read or retain their full contents.
func newLinkedFileRequest(parentKey, path, title string) (storedUploadRequest, error) {
	absPath, info, filename, title, err := attachmentFileDetails(path, title)
	if err != nil {
		return storedUploadRequest{}, err
	}
	probe, err := readAttachmentContentProbe(absPath)
	if err != nil {
		return storedUploadRequest{}, fmt.Errorf("reading attachment: %w", err)
	}
	return storedUploadRequest{
		ParentKey:   parentKey,
		Path:        absPath,
		Filename:    filename,
		Title:       title,
		ContentType: storedAttachmentContentType(filename, probe),
		MtimeMS:     info.ModTime().UnixMilli(),
	}, nil
}

func attachmentFileDetails(path, title string) (string, os.FileInfo, string, string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", nil, "", "", usageErr(fmt.Errorf("resolving attachment path: %w", err))
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return "", nil, "", "", usageErr(fmt.Errorf("attachment file: %w", err))
	}
	if !info.Mode().IsRegular() {
		return "", nil, "", "", usageErr(fmt.Errorf("attachment %s is not a regular file", absPath))
	}
	if info.Size() == 0 {
		return "", nil, "", "", usageErr(fmt.Errorf("attachment %s is empty", absPath))
	}
	filename := filepath.Base(absPath)
	// The server trims field values. Send the title it will store, so that a
	// retry recognises its own unfinished upload.
	if title = trimTagName(title); title == "" {
		title = trimTagName(filename)
	}
	return absPath, info, filename, title, nil
}

const attachmentContentProbeBytes = 512

func readAttachmentContentProbe(path string) ([]byte, error) {
	file, err := os.Open(path) //nolint:gosec // G304: reading a user-named local file is the command's purpose.
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	return io.ReadAll(io.LimitReader(file, attachmentContentProbeBytes))
}

func storedAttachmentContentType(filename string, probe []byte) string {
	if strings.EqualFold(filepath.Ext(filename), ".pdf") && bytes.HasPrefix(probe, []byte("%PDF-")) {
		return "application/pdf"
	}
	// Sniffing sees only the ZIP container, and Zotero opens a book in its
	// reader by this type.
	if strings.EqualFold(filepath.Ext(filename), ".epub") && bytes.HasPrefix(probe, []byte("PK\x03\x04")) {
		return "application/epub+zip"
	}
	// Zotero compares the bare type, so a charset parameter would keep a web
	// page out of its reader.
	contentType, _, _ := strings.Cut(http.DetectContentType(probe), ";")
	return contentType
}

// uploadStoredAttachment runs the full reconcile-create-authorize-upload-register
// protocol for one file against one existing parent item.
func uploadStoredAttachment(ctx context.Context, c *client.Client, req storedUploadRequest, flags *rootFlags) (storedUploadOutcome, error) {
	sibling, err := findStoredSibling(c, req)
	if err != nil {
		return storedUploadOutcome{}, err
	}
	if sibling.ExistingKey != "" {
		return storedUploadOutcome{Key: sibling.ExistingKey, Status: storedUploadReused}, nil
	}
	if sibling.ConflictKey != "" {
		if sibling.ConflictMD5 == "" {
			return storedUploadOutcome{}, &storedConflictError{fmt.Sprintf(
				"item %s already has stored attachment %q (key %s) with no registered file yet, and its title or content type differs from this upload; refusing to duplicate or overwrite — review manually",
				req.ParentKey, req.Filename, sibling.ConflictKey)}
		}
		return storedUploadOutcome{}, &storedConflictError{fmt.Sprintf(
			"item %s already has stored attachment %q (key %s) with different content (md5 %s, ours %s); refusing to duplicate or overwrite — review manually",
			req.ParentKey, req.Filename, sibling.ConflictKey, sibling.ConflictMD5, req.MD5)}
	}

	key := sibling.PendingKey
	status := storedUploadResumed
	if key == "" {
		status = storedUploadUploaded
		key, err = createStoredAttachmentChild(c, req, flags)
		if err != nil {
			return storedUploadOutcome{}, err
		}
	}
	if err := registerStoredFile(ctx, c, key, req, flags); err != nil {
		var uncertain *registrationUncertainError
		if errors.As(err, &uncertain) {
			// The registration may have committed with its response lost. Ask
			// the write plane before claiming either outcome.
			if sibling, readErr := findStoredSibling(c, req); readErr == nil && sibling.ExistingKey == key {
				return storedUploadOutcome{Key: key, Status: status}, nil
			}
			return storedUploadOutcome{Key: key, Status: status, Uncertain: true}, fmt.Errorf(
				"attachment item %s was created and registering its file may have succeeded, but no response arrived (a retry reconciles it): %w", key, err)
		}
		return storedUploadOutcome{Key: key, Status: status}, fmt.Errorf("attachment item %s created but its file is not registered (a retry resumes it): %w", key, err)
	}
	return storedUploadOutcome{Key: key, Status: status}, nil
}

// storedSibling classifies the parent's imported_file children sharing the
// requested filename so retries resume or no-op instead of duplicating.
type storedSibling struct {
	ExistingKey string // same filename, same registered md5 (fully uploaded)
	PendingKey  string // our own create whose upload never registered
	ConflictKey string // same filename, user content: another md5, or a pending child we did not create
	ConflictMD5 string // empty when the conflicting child has no registered file
}

func findStoredSibling(c *client.Client, req storedUploadRequest) (storedSibling, error) {
	// Read every live child from the API so retry reconciliation cannot miss a
	// matching attachment beyond Zotero's default 25-row page.
	rows, err := attachmentChildRows(c, req.ParentKey)
	if err != nil {
		return storedSibling{}, err
	}
	var sibling storedSibling
	for _, row := range rows {
		if row.Data.ItemType != "attachment" || row.Data.Deleted != 0 ||
			row.Data.LinkMode != "imported_file" || row.Data.Filename != req.Filename {
			continue
		}
		switch row.Data.MD5 {
		case req.MD5:
			// An identical-content match wins over any same-filename conflict
			// seen earlier in the page: the caller reuses it, so stale
			// conflict state must not survive it.
			sibling.ExistingKey = row.Key
			sibling.ConflictKey, sibling.ConflictMD5 = "", ""
			return sibling, nil
		case "":
			// A desktop attachment whose file has not synced yet has no md5
			// either, and the API marks no owner. A child without the title and
			// content type our create sends is not ours to upload into; one that
			// has both is taken as our unfinished upload.
			if row.Data.Title != req.Title || row.Data.ContentType != req.ContentType {
				sibling.ConflictKey, sibling.ConflictMD5 = row.Key, ""
			} else if sibling.PendingKey == "" {
				sibling.PendingKey = row.Key
			}
		default:
			sibling.ConflictKey = row.Key
			sibling.ConflictMD5 = row.Data.MD5
		}
	}
	return sibling, nil
}

// createStoredAttachmentChild POSTs the imported_file child under the parent.
func createStoredAttachmentChild(c *client.Client, req storedUploadRequest, flags *rootFlags) (string, error) {
	item := map[string]any{
		"itemType":    "attachment",
		"linkMode":    "imported_file",
		"parentItem":  req.ParentKey,
		"title":       req.Title,
		"filename":    req.Filename,
		"contentType": req.ContentType,
	}
	var resp json.RawMessage
	for generation := 0; ; generation++ {
		var err error
		resp, _, err = c.PostWithHeaders("/items", []map[string]any{item}, map[string]string{"Zotero-Write-Token": writeTokenGeneration(req.WriteToken, generation)})
		if err == nil {
			break
		}
		var respErr *client.APIError
		if client.IsAmbiguousWriteError(err) || (errors.As(err, &respErr) && respErr.StatusCode == http.StatusPreconditionFailed) {
			// The deterministic write token was already accepted once (lost
			// response). Reconcile instead of creating a second child.
			sibling, rerr := findStoredSibling(c, req)
			if rerr == nil {
				if sibling.ExistingKey != "" {
					return sibling.ExistingKey, nil
				}
				if sibling.PendingKey != "" {
					return sibling.PendingKey, nil
				}
				// The token was used, yet no live attachment of ours exists: its
				// earlier child was deleted. That is a deliberate re-add, not a
				// lost response, so it takes the next token.
				if respErr != nil && generation+1 < writeTokenMaxGenerations {
					continue
				}
			}
			return "", &storedConflictError{fmt.Sprintf(
				"the create of %q under %s may have been submitted, but no matching attachment was found; review the item manually: %v",
				req.Filename, req.ParentKey, err)}
		}
		return "", classifyStoredUploadError("creating stored attachment item", err, flags)
	}
	key, ok := createdItemKey(resp)
	if !ok {
		if refused := importRejection(resp); refused != nil && checkBatchEnvelope(resp, 1) == nil {
			return "", refused
		}
		// The create was accepted but its response proves nothing: reconcile
		// against the parent's children before declaring the outcome unknown.
		if sibling, rerr := findStoredSibling(c, req); rerr == nil {
			if sibling.ExistingKey != "" {
				return sibling.ExistingKey, nil
			}
			if sibling.PendingKey != "" {
				return sibling.PendingKey, nil
			}
		}
		return "", &storedConflictError{fmt.Sprintf(
			"creating %q under %s returned a response without a readable attachment key; the child may already exist, so review the item manually before retrying",
			req.Filename, req.ParentKey)}
	}
	return key, nil
}

// registerStoredFile runs upload authorization, the payload upload, and upload
// registration for an existing child attachment that has no registered file.
func registerStoredFile(ctx context.Context, c *client.Client, key string, req storedUploadRequest, flags *rootFlags) error {
	form := url.Values{}
	form.Set("md5", req.MD5)
	form.Set("filename", req.Filename)
	form.Set("filesize", strconv.FormatInt(req.Size, 10))
	form.Set("mtime", strconv.FormatInt(req.MtimeMS, 10))
	resp, _, err := c.PostFormWithHeaders("/items/"+key+"/file", form, map[string]string{"If-None-Match": "*"})
	if err != nil {
		return classifyStoredUploadError("authorizing upload", err, flags)
	}
	var auth struct {
		Exists      int    `json:"exists"`
		URL         string `json:"url"`
		ContentType string `json:"contentType"`
		Prefix      string `json:"prefix"`
		Suffix      string `json:"suffix"`
		UploadKey   string `json:"uploadKey"`
	}
	if err := json.Unmarshal(resp, &auth); err != nil {
		return fmt.Errorf("parsing upload authorization: %w", err)
	}
	if auth.Exists == 1 {
		// Zotero keyed this response by req.MD5 and has already associated those
		// bytes. No local body is sent or registration follows, so a later local
		// edit cannot affect the server-side association.
		return nil
	}
	if auth.URL == "" || auth.UploadKey == "" {
		return fmt.Errorf("upload authorization missing url/uploadKey")
	}
	if err := postUploadPayload(ctx, c, auth.URL, auth.ContentType, auth.Prefix, auth.Suffix, req); err != nil {
		return err
	}
	reg := url.Values{}
	reg.Set("upload", auth.UploadKey)
	if _, _, err := c.PostFormWithHeaders("/items/"+key+"/file", reg, map[string]string{"If-None-Match": "*"}); err != nil {
		if client.IsAmbiguousWriteError(err) {
			return &registrationUncertainError{err: classifyStoredUploadError("registering upload", err, flags)}
		}
		return classifyStoredUploadError("registering upload", err, flags)
	}
	return nil
}

// postUploadPayload POSTs prefix+file+suffix to the storage URL returned by
// upload authorization. The URL is bearer-signed: never log or persist it.
//
// The file is read from disk as it is sent, so an upload costs a buffer, not
// the file's size, and each attempt reopens rather than replaying a retained
// copy. That makes staleness detectable and worth detecting: the digest the
// server authorized was computed at plan time, so a file edited in between
// would upload bytes that do not match their own MD5. Fail instead.
func postUploadPayload(ctx context.Context, c *client.Client, uploadURL, contentType, prefix, suffix string, req storedUploadRequest) error {
	u, err := url.Parse(uploadURL)
	if err != nil || !uploadURLTrusted(u) {
		host := "<unparseable>"
		if u != nil {
			host = u.Scheme + "://" + u.Host
		}
		return fmt.Errorf("refusing file upload to untrusted storage host %s", host)
	}
	// The body transfer scales with the file, so it must not inherit the API
	// client's whole-request timeout (--timeout, 30s by default): a file that
	// needs longer than that on the operator's uplink could never be uploaded,
	// and every retry would re-send it under the same budget and fail the same
	// way. The timeout bounds a stall instead: the transfer is abandoned when no
	// byte moves for that long. Cancellation still applies through ctx.
	httpClient := externalFetchHTTPClient(c.HTTPClient, false)
	idle := httpClient.Timeout
	httpClient.Timeout = 0
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dog := newUploadWatchdog(idle, cancel)
	defer dog.stop()
	envelope := func() (io.ReadCloser, error) {
		source, err := openVerifiedAttachmentSource(req)
		if err != nil {
			// Tagged, so a reopen on redirect that finds the file changed is
			// reported as such rather than withheld as a transport cause.
			return nil, &uploadSourceError{err: err}
		}
		return readerWithCloser{
			Reader: dog.watch(uploadSourceReader{io.MultiReader(strings.NewReader(prefix), source, strings.NewReader(suffix))}),
			closer: source,
		}, nil
	}
	body, err := envelope()
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, body)
	if err != nil {
		return fmt.Errorf("building upload request: %w", err)
	}
	// net/http cannot size a MultiReader, and storage backends reject a chunked
	// upload here, so declare the length. GetBody reopens the file so a
	// redirect or retry replays from disk instead of a retained copy.
	httpReq.ContentLength = int64(len(prefix)) + req.Size + int64(len(suffix))
	httpReq.GetBody = envelope
	if contentType != "" {
		httpReq.Header.Set("Content-Type", contentType)
	}
	// httpClient re-resolves and vets the storage host at dial time so a signed
	// HTTPS URL cannot reach a private address through DNS rebinding.
	// The generic redirect gate accepts public http:// targets, and GetBody
	// lets a 307/308 replay the whole envelope, so an HTTPS upload must not
	// follow a redirect down to plaintext. The message names no URL: the
	// Location can carry the signed query.
	publicRedirectGate := httpClient.CheckRedirect
	httpClient.CheckRedirect = func(redirectReq *http.Request, via []*http.Request) error {
		if u.Scheme == "https" && redirectReq.URL.Scheme != "https" {
			return errors.New("refusing upload redirect from https to a non-https URL")
		}
		return publicRedirectGate(redirectReq, via)
	}
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		// The local file failing mid-stream (it shrank, grew, or changed under
		// its authorized digest) is this process's own text and names no URL,
		// so it is reported as is: it tells the operator to rerun.
		var sourceErr *uploadSourceError
		if errors.As(err, &sourceErr) {
			return fmt.Errorf("uploading file payload: %w", sourceErr)
		}
		if dog.fired() {
			return fmt.Errorf("uploading file payload: no data moved for %s, so the transfer was abandoned; raise --timeout to allow a slower connection", idle)
		}
		// Anything else came from the transport. *url.Error prints the request
		// URL, and its cause can quote a redirect Location; both carry the
		// signed query that grants upload access. Report only the origin and a
		// URL-free cause, keeping the original error wrapped.
		return outboundRequestError("uploading file payload", uploadURL, err)
	}
	defer resp.Body.Close()
	dog.stop()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("file payload upload returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// uploadResponseWait is how long the storage host may take to answer once the
// whole body has been handed to the transport. The kernel and the host can
// still be draining what was written, so the idle bound alone would cut off a
// slow but healthy transfer here.
const uploadResponseWait = 2 * time.Minute

// uploadWatchdog cancels an upload that stops moving. Every body read that
// returns bytes re-arms it. A zero idle disables it (--timeout 0).
type uploadWatchdog struct {
	idle  time.Duration
	timer *time.Timer
	trip  atomic.Bool
}

func newUploadWatchdog(idle time.Duration, cancel context.CancelFunc) *uploadWatchdog {
	d := &uploadWatchdog{idle: idle}
	if idle > 0 {
		d.timer = time.AfterFunc(idle, func() {
			d.trip.Store(true)
			cancel()
		})
	}
	return d
}

func (d *uploadWatchdog) stop() {
	if d.timer != nil {
		d.timer.Stop()
	}
}

func (d *uploadWatchdog) fired() bool { return d.trip.Load() }

// watch re-arms the watchdog as r makes progress and, at the end of the body,
// switches it to the response wait.
func (d *uploadWatchdog) watch(r io.Reader) io.Reader {
	if d.timer == nil {
		return r
	}
	return uploadProgressReader{r: r, dog: d}
}

type uploadProgressReader struct {
	r   io.Reader
	dog *uploadWatchdog
}

func (p uploadProgressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	switch {
	case err == io.EOF:
		p.dog.timer.Reset(max(p.dog.idle, uploadResponseWait))
	case n > 0:
		p.dog.timer.Reset(p.dog.idle)
	}
	return n, err
}

// openVerifiedAttachmentSource opens one constant-memory source whose final
// read proves the file still matches the metadata hashed during planning.
func openVerifiedAttachmentSource(req storedUploadRequest) (io.ReadCloser, error) {
	if err := assertUploadSourceUnchanged(req); err != nil {
		return nil, err
	}
	file, err := os.Open(req.Path) //nolint:gosec // G304: uploading a user-named local file is the command's purpose.
	if err != nil {
		return nil, fmt.Errorf("opening attachment for upload: %w", err)
	}
	digest := md5.New() //nolint:gosec // G401: Zotero identifies stored files by MD5.
	limited := &io.LimitedReader{R: file, N: req.Size}
	return readerWithCloser{
		Reader: &verifiedUploadSource{
			Reader:     io.TeeReader(limited, digest),
			digest:     digest,
			expected:   req.MD5,
			filename:   req.Filename,
			limited:    limited,
			authorized: req.Size,
			trailing:   file,
		},
		closer: file,
	}, nil
}

// readerWithCloser pairs an upload envelope with its source file, so the
// descriptor is released whether the transport finishes, retries, or
// abandons the body.
type readerWithCloser struct {
	io.Reader
	closer io.Closer
}

func (r readerWithCloser) Close() error { return r.closer.Close() }

// uploadSourceError marks a failure reading the local upload body, so the
// transport error that carries it can be told apart from one net/http built
// from the signed storage URL.
type uploadSourceError struct{ err error }

func (e *uploadSourceError) Error() string { return e.err.Error() }
func (e *uploadSourceError) Unwrap() error { return e.err }

// uploadSourceReader tags every non-EOF read error as an uploadSourceError.
type uploadSourceReader struct{ r io.Reader }

func (r uploadSourceReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && err != io.EOF {
		err = &uploadSourceError{err: err}
	}
	return n, err
}

// verifiedUploadSource hashes exactly the authorized file bytes supplied for
// one file body. It withholds one byte until that extent is complete and still
// matches its authorized digest, retaining only constant memory.
type verifiedUploadSource struct {
	io.Reader
	digest     hash.Hash
	expected   string
	filename   string
	limited    *io.LimitedReader
	authorized int64
	trailing   io.Reader

	held      byte
	hasHeld   bool
	exhausted bool
}

func (r *verifiedUploadSource) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.exhausted {
		return r.release(p)
	}
	if !r.hasHeld {
		var next [1]byte
		n, err := r.Reader.Read(next[:])
		if n > 0 {
			r.held, r.hasHeld = next[0], true
		}
		if err == io.EOF {
			if err := r.verify(); err != nil {
				r.hasHeld = false
				return 0, err
			}
			return r.release(p)
		}
		if err != nil {
			r.hasHeld = false
			return 0, err
		}
		if n == 0 {
			return 0, nil
		}
	}

	if len(p) == 1 {
		var next [1]byte
		n, err := r.Reader.Read(next[:])
		if n == 0 {
			if err == io.EOF {
				if err := r.verify(); err != nil {
					r.hasHeld = false
					return 0, err
				}
				return r.release(p)
			}
			return 0, err
		}
		if err == io.EOF {
			if err := r.verify(); err != nil {
				r.hasHeld = false
				return 0, err
			}
			p[0], r.held, r.hasHeld = r.held, next[0], true
			return 1, nil
		}
		if err != nil {
			r.hasHeld = false
			return 0, err
		}
		p[0], r.held = r.held, next[0]
		return 1, nil
	}

	n, err := r.Reader.Read(p[1:])
	if n == 0 {
		if err == io.EOF {
			if err := r.verify(); err != nil {
				r.hasHeld = false
				return 0, err
			}
			return r.release(p)
		}
		return 0, err
	}
	if err == io.EOF {
		if err := r.verify(); err != nil {
			r.hasHeld = false
			return 0, err
		}
		p[0] = r.held
		r.hasHeld = false
		return n + 1, nil
	}
	if err != nil {
		r.hasHeld = false
		return 0, err
	}
	p[0], r.held = r.held, p[n]
	return n, nil
}

func (r *verifiedUploadSource) verify() error {
	r.exhausted = true
	if r.limited != nil && r.limited.N != 0 {
		return fmt.Errorf("attachment %s shrank after it was hashed: expected %d bytes but reached EOF after %d; rerun to upload the current file",
			r.filename, r.authorized, r.authorized-r.limited.N)
	}
	if r.trailing != nil {
		var extra [1]byte
		n, err := r.trailing.Read(extra[:])
		if n > 0 {
			return fmt.Errorf("attachment %s grew after it was hashed: expected %d bytes; rerun to upload the current file", r.filename, r.authorized)
		}
		if err != nil && err != io.EOF {
			return fmt.Errorf("checking attachment %s after upload: %w", r.filename, err)
		}
	}
	got := hex.EncodeToString(r.digest.Sum(nil))
	if got != r.expected {
		return fmt.Errorf("attachment %s changed after it was hashed: uploaded bytes MD5 %s does not match authorized MD5 %s; rerun to upload the current file", r.filename, got, r.expected)
	}
	return nil
}

func (r *verifiedUploadSource) release(p []byte) (int, error) {
	if !r.hasHeld {
		return 0, io.EOF
	}
	p[0] = r.held
	r.hasHeld = false
	return 1, nil
}

// assertUploadSourceUnchanged refuses to send a file that moved under the plan.
// The MD5 and size in req were measured before authorization; uploading
// different bytes under that digest would register a file the server believes
// it verified.
func assertUploadSourceUnchanged(req storedUploadRequest) error {
	info, err := os.Stat(req.Path)
	if err != nil {
		return fmt.Errorf("re-checking attachment before upload: %w", err)
	}
	if info.Size() != req.Size || info.ModTime().UnixMilli() != req.MtimeMS {
		return fmt.Errorf("attachment %s changed after it was hashed (size %d->%d, mtime %d->%d); rerun to upload the current file",
			req.Filename, req.Size, info.Size(), req.MtimeMS, info.ModTime().UnixMilli())
	}
	return nil
}

// uploadURLTrusted permits Zotero's HTTPS storage endpoints plus loopback test
// servers, mirroring the client's base-URL trust rule.
func uploadURLTrusted(u *url.URL) bool {
	if u == nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

// classifyStoredUploadError maps the upload protocol's documented failure codes
// to actionable messages, falling back to the generic API classifier.
func classifyStoredUploadError(stage string, err error, flags *rootFlags) error {
	var respErr *client.APIError
	if errors.As(err, &respErr) {
		switch respErr.StatusCode {
		case http.StatusForbidden:
			return authErr(fmt.Errorf("%s: file editing is denied for this library/API key (HTTP 403): %w", stage, err))
		case http.StatusConflict:
			return apiErr(fmt.Errorf("%s: the target library is locked (HTTP 409); retry once sync settles: %w", stage, err))
		case http.StatusPreconditionFailed:
			return apiErr(fmt.Errorf("%s: the attachment changed remotely since it was read (HTTP 412); re-run to reconcile: %w", stage, err))
		case http.StatusRequestEntityTooLarge:
			return apiErr(fmt.Errorf("%s: the upload exceeds the library owner's Zotero storage quota (HTTP 413): %w", stage, err))
		case http.StatusPreconditionRequired:
			return apiErr(fmt.Errorf("%s: missing If-Match/If-None-Match precondition (HTTP 428) — this is a zotio bug: %w", stage, err))
		}
	}
	return classifyAPIError(fmt.Errorf("%s: %w", stage, err), flags)
}
