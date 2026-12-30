// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Recognize local PDFs through Zotero's desktop Connector API.

package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/connector"
	"zotio/internal/mutation"
)

// How far back through recently added top-level items to look when resolving the
// keys Zotero just created. Generous enough for a batch import, small enough
// that an unrelated same-title item elsewhere in the library cannot collide.
const importPDFKeyLookupLimit = 50

// Slack subtracted from the pre-import wall clock before comparing against
// Zotero's dateAdded. Both processes share this machine's clock, so this only
// absorbs the API's second-level granularity and any rounding at the boundary.
const importPDFClockSkew = 2 * time.Minute

const importPDFCreateKind = "import_pdf"

type importPDFResult struct {
	File          string `json:"file"`
	Session       string `json:"session,omitempty"`
	Status        string `json:"status"`
	ImportedAfter string `json:"imported_after,omitempty"`
	CanRecognize  bool   `json:"can_recognize"`
	Title         string `json:"title,omitempty"`
	ItemType      string `json:"item_type,omitempty"`
	ItemKey       string `json:"item_key,omitempty"`
	AttachmentKey string `json:"attachment_key,omitempty"`
	DOI           string `json:"doi,omitempty"`
	KeysNote      string `json:"keys_note,omitempty"`
	// CollectionKey/CollectionNote report the outcome of --collection filing:
	// the resolved key and a human note (filed, already a member, or why not).
	CollectionKey  string `json:"collection_key,omitempty"`
	CollectionNote string `json:"collection_note,omitempty"`
	// DuplicateOf/DuplicateNote report the outcome of --on-duplicate: the
	// existing library item this file's DOI already matched, and what zotio
	// did about it (skipped, attached, or created anyway).
	DuplicateOf   string `json:"duplicate_of,omitempty"`
	DuplicateNote string `json:"duplicate_note,omitempty"`
	// pendingPath stays private: only this process can retire its own guard,
	// after the command journals and renders this successful outcome.
	pendingPath string
}

// Import pdf is connector-only because PDF recognition exists only in Zotero desktop.
func newImportPDFCmd(flags *rootFlags) *cobra.Command {
	var toFlag string
	var collectionNameFlag string
	var onDuplicateFlag string
	cmd := &cobra.Command{
		Use:   "pdf <path...>",
		Short: "Create items from PDFs using Zotero desktop recognition",
		Long: `Create Zotero items from local PDF files by asking the Zotero desktop Connector
API to save each PDF as a standalone attachment and run Zotero's metadata recognizer.

This command requires a local Zotero base URL, Zotero running, and Zotero's local API
preference enabled. Recognition failures are reported as unrecognized standalone PDF
attachments instead of hard errors. The plan phase probes the connector before
previewing or applying anything, so a missing desktop fails loudly instead of a
--dry-run silently planning an import that cannot run.

Before importing, each PDF is classified against your synced library the same way
'import scan' does (DOI match). A DOI that already has a copy on file is handled per
--on-duplicate (skip, attach, or create) instead of always minting a second item; a
synced library is required for that check, and its absence only disables the check,
never the import.

Each connector save keeps a replay guard for these exact PDF bytes until the
completed run is journaled and rendered. An interrupted or uncertain import
refuses another save. Check the library and reconcile the earlier session
before removing the guard file named in the refusal.

--to <key> files the created item into the collection with that key.
--collection-name <name> does the same by exact name, creating the collection
when it does not exist (like 'items add-to-collection'), which needs a Web API
key. Pass at most one. Zotero saves a PDF into the library that is selected in
its window, so the import is refused while a group library is selected there.

--via connector hands work to the running Zotero desktop, which surfaces its
own progress UI; zotio cannot dismiss it and the connector protocol exposes no
endpoint that closes or completes a save session. Observed 2026-08-22: roughly
78 consecutive one-per-item invocations left Zotero unresponsive with progress
windows accumulating; no proven mechanism has been established. Prefer one
invocation with many PDFs: import file --via connector and items create share
one session, and import apply saves all of its stored creates in one session
per invocation; its recognize and --fetch-pdf entries, like each PDF here,
still use one session each. --rate-limit governs only Web API requests and
does not pace connector calls.`,
		Args: cobra.MinimumNArgs(1),
		Annotations: map[string]string{
			"zotio:method": "POST",
			"zotio:path":   "/connector/saveStandaloneAttachment",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			dupMode := strings.TrimSpace(onDuplicateFlag)
			switch dupMode {
			case "skip", "attach", "create":
			default:
				return usageErr(fmt.Errorf("--on-duplicate must be one of skip, attach, create"))
			}
			if cmd.Flags().Changed("to") && cmd.Flags().Changed("collection-name") {
				return usageErr(fmt.Errorf("--to and --collection-name are mutually exclusive"))
			}
			if err := validateImportDestination(toFlag); err != nil {
				return err
			}
			collection := strings.TrimSpace(toFlag)
			collectionIsName := false
			if name := strings.TrimSpace(collectionNameFlag); name != "" {
				collection = name
				collectionIsName = true
			}
			idx, dupWarning := loadImportPDFDuplicateIndex(cmd.Context())
			type pdfInput struct {
				path      string
				scan      scanResult
				sameDOIAs string
			}
			newDOIs := map[string]string{} // DOI -> the input that creates its item
			inputs := make([]pdfInput, 0, len(args))
			for _, arg := range args {
				path, err := filepath.Abs(arg)
				if err != nil {
					return usageErr(fmt.Errorf("resolving PDF path %q: %w", arg, err))
				}
				in := pdfInput{path: path, scan: classifyPDF(cmd.Context(), path, idx, nil)}
				if doi := strings.ToLower(normalizeDOI(in.scan.DOI)); doi != "" && !isImportPDFDuplicate(in.scan) && dupMode != "create" {
					if first, seen := newDOIs[doi]; seen {
						in.sameDOIAs = first
					} else {
						newDOIs[doi] = path
					}
				}
				inputs = append(inputs, in)
			}
			// A key, or a name that exists, is filed by the connector session
			// itself; only a name to create needs the Web API afterwards.
			sessionCollection := ""
			if !collectionIsName {
				collection, sessionCollection = "", collection
			}
			lagSpent := false
			buildOps := func(conn *connector.Client) []mutation.Op {
				ops := make([]mutation.Op, 0, len(inputs))
				for i, in := range inputs {
					ops = append(ops, importPDFOpWithOptions(cmd, flags, conn, in.path, filepath.Base(in.path), i+1, importPDFOptions{
						Collection:        collection,
						SessionCollection: sessionCollection,
						LagSpent:          &lagSpent,
						OnDuplicate:       dupMode,
						Duplicate:         in.scan,
						SameDOIAs:         in.sameDOIAs,
					}))
				}
				return ops
			}
			// Local input is validated before the connector is probed, so a
			// missing PDF reports invalid (exit 2) even with no desktop.
			ops := buildOps(nil)
			invalid := false
			for _, op := range ops {
				if op.InvalidReason != "" {
					invalid = true
					break
				}
			}
			if !invalid {
				if via, err := flags.resolveCreateVia(cmd.Context(), false); err != nil {
					return preconditionErr(fmt.Errorf("import pdf requires the desktop connector: %w", err))
				} else if via != "connector" {
					return preconditionErr(fmt.Errorf("import pdf requires the desktop connector (local base URL + Zotero running)"))
				}
				conn, err := flags.newConnector()
				if err != nil {
					return err
				}
				// Settled before any PDF is sent, so that an ambiguous name or
				// a missing key does not leave an unfiled item behind.
				creates := slices.ContainsFunc(inputs, func(in pdfInput) bool { return dupMode == "create" || !isImportPDFDuplicate(in.scan) })
				if collection != "" && creates {
					key, err := importPDFNamedCollection(flags, collection)
					if err != nil {
						return err
					}
					if key != "" {
						collection, sessionCollection = "", key
					}
				}
				ops = buildOps(conn)
			}
			env, runErr := runMutation(cmd.Context(), flags, "import.pdf", ops)
			if dupWarning != "" {
				env.Warnings = append(env.Warnings, dupWarning)
			}
			if runErr == nil && env.Result != nil && env.Result.Summary.Applied > 0 {
				refreshItemsFromLocalAPI(cmd.Context(), flags)
			}
			return renderImportPDFMutationResult(cmd, flags, env, runErr)
		},
	}
	cmd.Flags().StringVar(&toFlag, "to", "", "Destination collection key to file the created item into")
	cmd.Flags().StringVar(&collectionNameFlag, "collection-name", "", "Exact collection name to file the created item into (created if absent)")
	cmd.Flags().StringVar(&onDuplicateFlag, "on-duplicate", "skip", "How to handle a PDF whose DOI already has a copy in the library: skip, attach, or create")
	return cmd
}

// renderImportPDFMutationResult completes both standalone and manifest PDF
// imports. The operation cannot retire its guard: recognition, filing, mirror
// refresh, journaling and output all happen after the desktop saves the PDF.
func renderImportPDFMutationResult(cmd *cobra.Command, flags *rootFlags, env mutation.Envelope, runErr error) error {
	renderErr := renderMutationResult(cmd, flags, env, runErr, nil)
	if renderErr != nil || cmd.Context().Err() != nil || env.Result == nil {
		return renderErr
	}
	journal, _ := env.Journal.(map[string]any)
	runID, _ := journal["run_id"].(string)
	if runID == "" {
		return renderErr
	}
	for _, item := range env.Result.Items {
		result, ok := item.Reason.(importPDFResult)
		if !ok || item.Status != "applied" || result.pendingPath == "" ||
			(result.ItemKey == "" && result.AttachmentKey == "") {
			continue
		}
		if err := retireImportIntent(result.pendingPath); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: cannot remove completed PDF import intent %s: %v\n", result.pendingPath, err)
		}
	}
	return renderErr
}

// importPDFOptions configures behavior beyond bare recognition. The standalone
// `import pdf` command uses Collection and the duplicate handling; import
// apply's manifest-driven "recognize" step uses only SessionCollection — the
// manifest's own review step already decided what to do with each file.
type importPDFOptions struct {
	// Collection is the name of a collection to create and file the new item
	// into through the Web API (--collection-name). Empty disables that step.
	Collection string
	// LagSpent is shared by a run's PDFs: once one item has not reached the
	// Web API in time, the others are not waited for.
	LagSpent *bool
	// SessionCollection is a verified collection key that the recognition's
	// own connector save session files the new item into (updateSession),
	// the way a stored create's session is filed. It is mapped to a desktop
	// target before the PDF is sent, so an unmappable key writes nothing, and
	// it needs no Web API write. Zotero moves the recognized parent, not the
	// PDF that became its child (saveSession.js _updateItems). Empty files
	// nothing.
	SessionCollection string
	// OnDuplicate is skip|attach|create; consulted whenever Duplicate matched
	// an existing item (status "duplicate" or "attach_candidate").
	OnDuplicate string
	// Duplicate is import scan's classification of this file against the
	// synced library, computed once per file before any connector call.
	Duplicate scanResult
	// SameDOIAs is the earlier file of this run that creates the item of the
	// same DOI; this file is then skipped.
	SameDOIAs string
}

// importPDFOp builds a recognition op with none of the standalone command's
// extras. import apply's "recognize" manifest entries call this; destination
// is the entry's collection key, empty for none.
func importPDFOp(cmd *cobra.Command, flags *rootFlags, conn *connector.Client, path, label string, index int, destination string) mutation.Op {
	return importPDFOpWithOptions(cmd, flags, conn, path, label, index, importPDFOptions{OnDuplicate: "create", SessionCollection: destination})
}

func importPDFOpWithOptions(cmd *cobra.Command, flags *rootFlags, conn *connector.Client, path, label string, index int, opts importPDFOptions) mutation.Op {
	kind := importPDFCreateKind
	changes := []mutation.Change{{Field: "pdf", Add: label}}
	if opts.Duplicate.sameFile && opts.OnDuplicate == "attach" {
		opts.OnDuplicate = "skip" // the item has this very file
	}
	if isImportPDFDuplicate(opts.Duplicate) {
		changes = append(changes, mutation.Change{Field: "duplicate", Add: map[string]any{
			"item_key": opts.Duplicate.ItemKey,
			"doi":      opts.Duplicate.DOI,
			"status":   opts.Duplicate.Status,
		}})
		switch opts.OnDuplicate {
		case "skip":
			kind = "import_pdf_duplicate_skip"
		case "attach":
			kind = "import_pdf_duplicate_attach"
		}
	}
	if opts.SameDOIAs != "" {
		return mutation.Op{
			ID: fmt.Sprintf("import.pdf.%03d", index), Key: path, Kind: "import_pdf_duplicate_skip", Changes: changes,
			Apply: func() (string, any, error) {
				return "skipped", importPDFResult{
					File: path, Status: "skipped_duplicate", DOI: opts.Duplicate.DOI,
					DuplicateNote: fmt.Sprintf("DOI %s is also the DOI of %s, which creates the item in this run; attach this file to that item, or use --on-duplicate create", opts.Duplicate.DOI, filepath.Base(opts.SameDOIAs)),
				}, nil
			},
		}
	}
	if opts.Collection != "" {
		changes = append(changes, mutation.Change{Field: "collection", Add: opts.Collection})
	}
	if destination := importPDFSessionDestination(flags, opts); destination != "" {
		changes = append(changes, mutation.Change{Field: "collection", Add: strings.TrimPrefix(destination, "collection ")})
	}
	op := mutation.Op{
		ID:      fmt.Sprintf("import.pdf.%03d", index),
		Key:     path,
		Kind:    kind,
		Changes: changes,
		Apply: func() (string, any, error) {
			if isImportPDFDuplicate(opts.Duplicate) {
				switch opts.OnDuplicate {
				case "skip":
					pdfNote := "does not have a PDF"
					if opts.Duplicate.Status == "duplicate" {
						pdfNote = "already has a PDF"
					}
					result := importPDFResult{
						File:          path,
						Status:        "skipped_duplicate",
						DOI:           opts.Duplicate.DOI,
						DuplicateOf:   opts.Duplicate.ItemKey,
						DuplicateNote: fmt.Sprintf("DOI %s already has an item %s (%s); not creating a duplicate (use --on-duplicate attach or create to override)", opts.Duplicate.DOI, opts.Duplicate.ItemKey, pdfNote),
					}
					if opts.Duplicate.sameFile {
						result.DuplicateNote = fmt.Sprintf("the library already stores this file in item %s; not creating a duplicate (use --on-duplicate create to override)", opts.Duplicate.ItemKey)
					}
					if opts.Collection != "" || opts.SessionCollection != "" {
						result.CollectionNote = "not filed: skipped duplicate, no new item was created"
					}
					return "skipped", result, nil
				case "attach":
					status, reason, err := applyImportPDFAttach(cmd.Context(), flags, path, opts.Duplicate)
					if opts.Collection != "" || opts.SessionCollection != "" {
						if result, ok := reason.(importPDFResult); ok {
							result.CollectionNote = "not filed: the destination only applies to newly created items"
							reason = result
						}
					}
					return status, reason, err
				}
				// case "create" falls through to a normal import below.
			}

			data, err := os.ReadFile(path)
			if err != nil {
				return "failed", nil, fmt.Errorf("reading PDF %q: %w", path, err)
			}
			sessionID, err := connector.NewID()
			if err != nil {
				return "failed", nil, err
			}
			activeConn := conn
			if activeConn == nil {
				activeConn, err = flags.newConnector()
				if err != nil {
					return "failed", nil, err
				}
			}
			// The destination is mapped to a desktop target before the PDF is
			// sent, so a key the desktop cannot address writes nothing.
			sessionTarget := strings.TrimSpace(flags.connectorTarget)
			if sessionTarget == "" && opts.SessionCollection != "" {
				sessionTarget, err = resolveConnectorTarget(cmd.Context(), flags, activeConn, opts.SessionCollection)
			}
			// The PDF goes into the library selected in Zotero's window.
			library := sessionTarget
			if err == nil && library == "" {
				library, err = connectorUnfiledTarget(cmd.Context(), flags, activeConn)
			}
			if err == nil {
				err = refuseMoveBetweenLibraries(cmd.Context(), activeConn, library)
			}
			if err != nil {
				return "failed", nil, err
			}
			// Anchor key resolution to a wall-clock floor captured BEFORE the
			// item exists. Zotero sets dateAdded at import time, so anything
			// older than this cannot be what this op created.
			importedAfter := time.Now().UTC().Add(-importPDFClockSkew)
			// What is there now is not this import's result. Without the list
			// no key is reported.
			prior, priorErr := snapshotRecentParents(cmd.Context(), flags, importedAfter)
			resolveKeys := func(result *importPDFResult) {
				if priorErr != nil {
					result.KeysNote = "keys unresolved: " + priorErr.Error()
					return
				}
				resolveImportPDFKeys(flags, result, filepath.Base(path), importedAfter, prior)
			}
			pendingPath, identity, err := importFilePendingPath(data, "pdf")
			if err != nil {
				return "failed", nil, err
			}
			if prior, err := readImportFilePending(pendingPath); err != nil {
				return "failed", nil, err
			} else if prior != nil {
				return "failed", nil, unconfirmedPDFImportErr(prior, pendingPath)
			}
			if err := writeImportFilePending(pendingPath, newImportFilePending(sessionID, identity, "pdf", 1, sessionTarget)); err != nil {
				return "failed", nil, fmt.Errorf("recording PDF import intent before dispatch: %w", err)
			}
			defer invalidateAfterConnectorWrite(flags)
			canRecognize, err := activeConn.SaveStandaloneAttachment(cmd.Context(), sessionID, filepath.Base(path), localFileURL(path), "application/pdf", data)
			if err != nil {
				if errors.Is(err, connector.ErrCommitted) || errors.Is(err, connector.ErrOutcomeUnknown) {
					// The desktop may have saved the PDF before losing its
					// reply. Keep the guard and journal the unknown outcome.
					result := importPDFResult{File: path, Session: sessionID, Status: "recognition_unknown", ImportedAfter: importedAfter.Format(time.RFC3339)}
					return importPDFCommittedConflict(result, resolveKeys, opts, err, errors.Is(err, connector.ErrCommitted))
				}
				_ = os.Remove(pendingPath) //nolint:gosec // G703: the path is a content hash under the state directory.
				return "failed", nil, err
			}
			result := importPDFResult{File: path, Session: sessionID, Status: "standalone", CanRecognize: canRecognize,
				ImportedAfter: importedAfter.Format(time.RFC3339), pendingPath: pendingPath}
			if canRecognize {
				item, recognized, err := activeConn.GetRecognizedItem(cmd.Context(), sessionID)
				if err != nil {
					// The standalone attachment is already saved. A recognizer
					// error, timeout or Ctrl-C cannot un-save it, so report the
					// committed session instead of a clean failure.
					result.Status = "recognition_unknown"
					return importPDFCommittedConflict(result, resolveKeys, opts, err, true)
				}
				if recognized {
					result.Status = "recognized"
					result.Title = item.Title
					result.ItemType = item.ItemType
				} else {
					result.Status = "unrecognized"
				}
			}
			if isImportPDFDuplicate(opts.Duplicate) && opts.OnDuplicate == "create" {
				result.DOI = opts.Duplicate.DOI
				result.DuplicateOf = opts.Duplicate.ItemKey
				matched := "DOI " + opts.Duplicate.DOI
				if opts.Duplicate.sameFile {
					matched = "this file"
				}
				result.DuplicateNote = fmt.Sprintf("%s matched existing item %s; created a new item because --on-duplicate create was requested", matched, opts.Duplicate.ItemKey)
			}
			// Filed only after getRecognizedItem, which waits for recognition:
			// updating the session earlier would file the PDF, not the parent
			// that recognition is about to create around it.
			var filingErr error
			if sessionTarget != "" {
				if filingErr = activeConn.UpdateSession(cmd.Context(), sessionID, sessionTarget, nil, ""); filingErr != nil {
					result.CollectionNote = "filing " + filingProblem(filingErr)
				} else {
					if strings.TrimSpace(flags.connectorTarget) == "" {
						result.CollectionKey = opts.SessionCollection
					}
					result.CollectionNote = "filed into " + importPDFSessionDestination(flags, opts)
				}
			}
			resolveKeys(&result)
			if filingErr != nil {
				// The item exists but sits wherever the desktop pointed, so
				// this is a committed conflict, never a clean failure that
				// invites a second import.
				collection := ""
				if strings.TrimSpace(flags.connectorTarget) == "" {
					collection = opts.SessionCollection
				}
				return "conflict", importPDFUnfiledDetail(result, sessionTarget, collection, filingErr), filingErr
			}

			if opts.Collection == "" {
				return "applied", result, nil
			}
			if result.ItemKey == "" {
				result.CollectionNote = "not filed: item key could not be resolved (see keys_note)"
				return "conflict", importPDFUnfiledDetail(result, opts.Collection, "", errors.New(result.CollectionNote)), nil
			}
			result.CollectionKey, result.CollectionNote, err = fileImportPDFIntoCollection(cmd.Context(), flags, result.ItemKey, opts)
			if err != nil {
				return "conflict", importPDFUnfiledDetail(result, opts.Collection, result.CollectionKey, err), nil
			}
			return "applied", result, nil
		},
	}
	if info, err := os.Stat(path); err != nil {
		op.InvalidReason = fmt.Sprintf("cannot read PDF %q: %v", path, err)
	} else if info.IsDir() {
		op.InvalidReason = fmt.Sprintf("PDF path %q is a directory; for a folder use `zotio import scan`", path)
	} else if head, err := readFileHead(path, 1024); err != nil {
		op.InvalidReason = fmt.Sprintf("cannot read PDF %q: %v", path, err)
	} else if !bytes.Contains(head, []byte("%PDF-")) {
		// Zotero would save any bytes as application/pdf.
		op.InvalidReason = fmt.Sprintf("%q is not a PDF: it has no %%PDF- header", path)
	}
	return op
}

// importPDFCommittedConflict reports a PDF that Zotero saved or may have saved
// before a failure. It resolves keys where possible and returns a conflict with
// committed evidence, so the journal retains the session for reconciliation.
func importPDFCommittedConflict(result importPDFResult, resolveKeys func(*importPDFResult), opts importPDFOptions, cause error, confirmed bool) (string, any, error) {
	if opts.Collection != "" || opts.SessionCollection != "" {
		result.CollectionNote = "not filed: the PDF save or a later step could not be confirmed"
	}
	resolveKeys(&result)
	detail := importPDFCommittedDetail(result, cause)
	if !confirmed {
		detail["outcome"] = "unknown"
	}
	return "conflict", detail, cause
}

// importPDFCommittedDetail wraps result as a committed-write reason: the
// importPDFResult fields plus the markers recordMutationJournal and journal
// undo read from a map reason.
func importPDFCommittedDetail(result importPDFResult, cause error) map[string]any {
	detail := map[string]any{}
	if raw, err := json.Marshal(result); err == nil {
		_ = json.Unmarshal(raw, &detail)
	}
	if _, ok := detail["title"]; !ok {
		detail["title"] = filepath.Base(result.File)
	}
	detail["via"] = "connector"
	detail["committed"] = true
	detail["message"] = fmt.Sprintf("Zotero saved or may have saved %s (session %s), but the outcome could not be confirmed: %v. Do not import it again; check the library for the saved item.", filepath.Base(result.File), result.Session, cause)
	return detail
}

// importPDFUnfiledDetail is importPDFCommittedDetail for a PDF that Zotero did
// save, and only its filing failed or was not confirmed.
func importPDFUnfiledDetail(result importPDFResult, target, collection string, cause error) map[string]any {
	detail := importPDFCommittedDetail(result, cause)
	addFilingEvidence(detail, target, collection, cause)
	detail["message"] = fmt.Sprintf("Zotero saved %s (session %s), but its filing into %q %s. Do not import it again; file the saved item.", filepath.Base(result.File), result.Session, target, filingProblem(cause))
	return detail
}

func isImportPDFDuplicate(scan scanResult) bool {
	return scan.ItemKey != "" && (scan.Status == "duplicate" || scan.Status == "attach_candidate")
}

// loadImportPDFDuplicateIndex builds the same by-DOI library index 'import
// scan' uses, so import pdf can reuse its duplicate/attach_candidate/new
// classification instead of creating items that 'library health' immediately
// flags as duplicates. Best-effort: an unsynced or unreadable local store
// disables the check (the underlying recognition-only import never depends on
// it) and returns a warning so the gap is visible instead of silent.
func loadImportPDFDuplicateIndex(ctx context.Context) (libraryDOIIndex, string) {
	empty := libraryDOIIndex{byDOI: map[string]libItem{}}
	db, err := openStoreForRead(ctx, "zotio")
	if err != nil {
		return empty, fmt.Sprintf("duplicate detection disabled: opening local store: %v", err)
	}
	if db == nil {
		return empty, "duplicate detection disabled: local store is not synced; run 'zotio sync' to enable --on-duplicate checks"
	}
	defer db.Close()
	if ready, reason, err := importItemsMirrorReady(ctx, db); err != nil {
		return empty, fmt.Sprintf("duplicate detection disabled: %v", err)
	} else if !ready {
		return empty, "duplicate detection disabled: " + reason + "; run 'zotio sync --resources items'"
	}
	idx, err := buildLibraryDOIIndex(ctx, db)
	if err != nil {
		return empty, fmt.Sprintf("duplicate detection disabled: indexing library DOIs: %v", err)
	}
	return idx, ""
}

// applyImportPDFAttach attaches path as a stored child of the library item
// scan already matched, via the same Web API upload protocol as 'attachments
// add' and 'import apply --attach-mode stored' (newStoredUploadRequest +
// applyStoredUpload) — reused rather than reimplemented — instead of minting a
// second top-level item for a PDF zotio already knows about. This routes
// through the Web API (it needs a real item to attach to, which the connector
// cannot target), unlike the rest of import pdf.
func applyImportPDFAttach(ctx context.Context, flags *rootFlags, path string, scan scanResult) (string, any, error) {
	result := importPDFResult{File: path, Status: "attached_duplicate", DOI: scan.DOI, DuplicateOf: scan.ItemKey, ItemKey: scan.ItemKey}
	c, err := flags.newWriteClient()
	if err != nil {
		result.DuplicateNote = err.Error()
		return "failed", result, err
	}
	req, err := newStoredUploadRequest(scan.ItemKey, path, "")
	if err != nil {
		result.DuplicateNote = err.Error()
		return "failed", result, err
	}
	req.Route, req.ExistingParent = storedUploadImportPDFAttach, true
	status, reason, err := applyStoredUpload(ctx, c, req, flags)
	if m, ok := reason.(map[string]any); ok {
		if key, ok := m["item_key"].(string); ok {
			result.AttachmentKey = key
		}
	}
	switch status {
	case "applied":
		result.DuplicateNote = fmt.Sprintf("attached to existing item %s instead of creating a duplicate", scan.ItemKey)
	case "no_op":
		result.DuplicateNote = fmt.Sprintf("identical stored attachment already present on %s", scan.ItemKey)
	default:
		if err != nil {
			result.DuplicateNote = err.Error()
		} else {
			result.DuplicateNote = fmt.Sprintf("%v", reason)
		}
	}
	return status, result, err
}

// importPDFSessionDestination names what the connector session files the item
// into: --connector-target, or a collection key. It is "" for neither.
func importPDFSessionDestination(flags *rootFlags, opts importPDFOptions) string {
	if target := strings.TrimSpace(flags.connectorTarget); target != "" {
		return "connector target " + target
	}
	if opts.SessionCollection != "" {
		return "collection " + opts.SessionCollection
	}
	return ""
}

func readFileHead(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, n))
}

// importPDFNamedCollection returns the key of the collection with this name, or
// "" when it must be created, for which a write client must be available.
func importPDFNamedCollection(flags *rootFlags, name string) (string, error) {
	c, err := flags.newClient()
	if err != nil {
		return "", err
	}
	key, err := topLevelCollectionKey(c, name)
	var ambiguous *ambiguousCollectionNameError
	switch {
	case errors.As(err, &ambiguous):
		return "", usageErr(fmt.Errorf("%w; pass --to KEY instead of --collection-name", err))
	case err != nil:
		return "", classifyAPIError(fmt.Errorf("looking up collection %q: %w", name, err), flags)
	case key != "":
		return key, nil
	}
	c, err = flags.newWriteClient()
	if err == nil && flags.zoteroApply() && c.ResolveWriteBase != nil {
		err = preconditionErr(errMissingWriteKey) // the client defers this refusal
	}
	return "", err
}

// fileImportPDFIntoCollection resolves the name to a key (creating the
// collection when it is absent, like 'items add-to-collection')
// and adds itemKey to it, reusing the same membership writer as 'items move'
// (applyItemCollectionMove) instead of a second PATCH path.
func fileImportPDFIntoCollection(ctx context.Context, flags *rootFlags, itemKey string, opts importPDFOptions) (collectionKey, note string, err error) {
	c, err := flags.newWriteClient()
	if err != nil {
		return "", err.Error(), err
	}
	// Looked up again: an earlier PDF of this run may have created it.
	collectionKey, err = topLevelCollectionKey(c, opts.Collection)
	if err == nil && collectionKey == "" {
		collectionKey, err = createCollectionByName(c, opts.Collection)
	}
	if err != nil {
		return "", err.Error(), err
	}
	itemPath := replacePathParam("/items/{itemKey}", "itemKey", itemKey)
	status, reason, err := applyItemCollectionMove(c, itemPath, "", collectionKey)
	// Zotero has just made the item on this machine; the Web API knows it only
	// after the next sync, some seconds later.
	for deadline := pollDeadline(ctx); err != nil && isNotFoundOrLag(err) && (opts.LagSpent == nil || !*opts.LagSpent); {
		if time.Now().After(deadline) {
			if opts.LagSpent != nil {
				*opts.LagSpent = true
			}
			break
		}
		if sleepErr := sleepWithContext(ctx, connectorReparentPollInterval); sleepErr != nil {
			break
		}
		status, reason, err = applyItemCollectionMove(c, itemPath, "", collectionKey)
	}
	switch {
	case err != nil:
		note = err.Error()
	case status == "no_op":
		note = "already in collection " + collectionKey
		if m, ok := reason.(map[string]any); ok {
			if msg, ok := m["message"].(string); ok {
				note = msg
			}
		}
	case status == "applied":
		note = "filed into collection " + collectionKey
	default:
		err = fmt.Errorf("filing into collection %s: %s", collectionKey, cmp.Or(reasonString(reason), status))
		note = err.Error()
	}
	return collectionKey, note, err
}

// resolveImportPDFKeys fills in the keys Zotero just created. The connector
// cannot supply them: /connector/getRecognizedItem answers with title and
// itemType only (Zotero server_connector.js GetRecognizedItem), so the keys are
// resolved from the library instead. Without this, filing an import costs the
// caller a title search plus a links.up walk to find the parent.
//
// importedAfter is a wall-clock floor captured before the item existed. It is
// load-bearing, not a nicety: a title match alone can land on an OLDER item that
// merely shares the recognized title. That happens for real, because Zotero's
// connector saves into whatever library the desktop pane currently targets
// (server_connector.js SaveStandaloneAttachment calls getSaveTarget(false,false)
// and accepts no library parameter), which need not be the library zotio is
// configured to read. When the new item is not in the library we query, the
// floor makes us report nothing instead of a same-titled stranger's key.
//
// Resolution is best-effort and never fails the import: the write already
// succeeded, so an unresolvable key is reported in keys_note rather than
// turning an applied op into a failure.
func resolveImportPDFKeys(flags *rootFlags, result *importPDFResult, filename string, importedAfter time.Time, prior map[string]bool) {
	wantTitle, wantType := result.Title, result.ItemType
	if result.Status != "recognized" {
		// No parent item was created, so the standalone attachment is itself
		// top-level and still carries the original filename as its title.
		wantTitle, wantType = filename, "attachment"
	}
	if wantTitle == "" || wantType == "" {
		result.KeysNote = "keys unresolved: recognizer returned no title or item type to match on"
		return
	}

	c, err := flags.newClient()
	if err != nil {
		result.KeysNote = "keys unresolved: " + err.Error()
		return
	}
	// The item was created seconds ago by the desktop; a cached list would not
	// contain it.
	c.NoCache = true
	data, err := c.Get("/items/top", map[string]string{
		"sort":      "dateAdded",
		"direction": "desc",
		"limit":     strconv.Itoa(importPDFKeyLookupLimit),
	})
	if err != nil {
		result.KeysNote = "keys unresolved: " + err.Error()
		return
	}
	var top []json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		result.KeysNote = "keys unresolved: parsing /items/top response: " + err.Error()
		return
	}

	var matched json.RawMessage
	found, staleTitleMatches := 0, 0
	for _, entry := range top {
		if !strings.EqualFold(strings.TrimSpace(jsonStringField(entry, "title")), strings.TrimSpace(wantTitle)) {
			continue
		}
		if jsonStringField(entry, "itemType") != wantType {
			continue
		}
		if prior[jsonStringField(entry, "key")] || !addedAfter(entry, importedAfter) {
			staleTitleMatches++
			continue
		}
		found++
		matched = entry
	}
	// Reporting a guessed key is worse than reporting none: the caller would
	// file the wrong item. Only an unambiguous, new-enough match counts.
	if found != 1 {
		result.KeysNote = fmt.Sprintf(
			"keys unresolved: %d of the %d most recently added items match %q and postdate this import (%d older title match(es) ignored)",
			found, len(top), wantTitle, staleTitleMatches)
		return
	}
	key := jsonStringField(matched, "key")
	if key == "" {
		result.KeysNote = "keys unresolved: matched item carries no key"
		return
	}
	result.DOI = jsonStringField(matched, "DOI")
	if wantType == "attachment" {
		result.AttachmentKey = key
		return
	}
	result.ItemKey = key

	var attachmentKey string
	err = eachParentPDFAttachment(c, key, func(child string) (bool, error) {
		attachmentKey = child
		return true, nil
	})
	if err != nil {
		result.KeysNote = "attachment key unresolved: " + err.Error()
		return
	}
	if attachmentKey == "" {
		result.KeysNote = "attachment key unresolved: item has no PDF child"
		return
	}
	result.AttachmentKey = attachmentKey
}

// addedAfter reports whether a Zotero object's dateAdded is at or after floor.
// An unparseable or missing dateAdded fails closed: without a usable timestamp
// we cannot prove the object came from this import, so it is not a candidate.
func addedAfter(entry json.RawMessage, floor time.Time) bool {
	raw := strings.TrimSpace(jsonStringField(entry, "dateAdded"))
	if raw == "" {
		return false
	}
	added, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return false
	}
	return !added.Before(floor)
}

// localFileURL builds an RFC 8089 file URI for a local path.
//
// Zotero stores this value in the attachment item's url field and syncs it, so
// it has to denote the file that was actually read. A relative path is
// resolved against the working directory first: merely prefixing "/" would
// turn "papers/scan.pdf" into file:///papers/scan.pdf, claiming a location at
// the filesystem root that was never read. It also has to be a real URI —
// string-joining "file://" with a Windows path yields file://C:/... , which
// reads C: as an authority, and leaves spaces, #, ? and non-ASCII unescaped.
// url.URL handles the escaping; the leading slash gives the empty authority
// that makes a drive letter part of the path (file:///C:/...).
func localFileURL(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	slashed := filepath.ToSlash(path)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	u := url.URL{Scheme: "file", Path: slashed}
	return u.String()
}
