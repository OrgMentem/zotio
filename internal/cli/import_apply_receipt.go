// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/cliutil"
)

// A receipt locates one journaled create. Only the live desktop can confirm
// that the recorded pair still exists. An unsigned desktop has no numeric ID.
type storedImportReceipt struct {
	RunID         string `json:"run_id"`
	Session       string `json:"session,omitempty"`
	Library       string `json:"library,omitempty"`
	ParentKey     string `json:"parent_key"`
	AttachmentKey string `json:"attachment_key"`
	FileMD5       string `json:"file_md5"`
}

// Keep all copies: deleting the newest intentional reimport does not remove
// the original. The index uses the same manifest fingerprint as the pending
// guard, without its copy number or any dependence on the source filename.
type storedImportHistory struct {
	Fingerprint string                `json:"fingerprint"`
	Receipts    []storedImportReceipt `json:"receipts"`
	path        string
	pending     []string
	unresolved  bool
}

func readStoredImportHistory(dir, fingerprint string) (*storedImportHistory, error) {
	path := filepath.Join(dir+".import-completed", fingerprint+".json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &storedImportHistory{Fingerprint: fingerprint, path: path}, nil
	}
	if err != nil {
		return nil, err
	}
	h := &storedImportHistory{path: path}
	if err := json.Unmarshal(raw, h); err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	if h.Fingerprint != fingerprint || len(h.Receipts) == 0 {
		return nil, fmt.Errorf("missing or mismatched stored import records in %s", path)
	}
	for _, r := range h.Receipts {
		_, digestErr := hex.DecodeString(r.FileMD5)
		if r.RunID == "" || !isZoteroObjectKey(r.ParentKey) || !isZoteroObjectKey(r.AttachmentKey) ||
			len(r.FileMD5) != 32 || digestErr != nil || (r.Library != "" && !snapshotLibraryPattern.MatchString(r.Library)) {
			return nil, fmt.Errorf("invalid stored import receipt in %s", path)
		}
	}
	return h, nil
}

func storedImportReplayErr(err error) error {
	return &cliError{code: 9, err: err, fields: map[string]any{
		"precondition": "stored_import_replay",
		"hint":         "Check the original manifest with zotio import reconcile <manifest> --agent before considering another create.",
	}}
}

// preflight runs before any op, including earlier entries in another session.
// A new payload costs one keyed receipt lookup, no journal or library scan.
func (s *importApplyIntentScope) preflight(cmd *cobra.Command, flags *rootFlags, reimport bool) error {
	if len(s.entries) == 0 {
		return nil
	}
	dir, err := journalDir()
	if err != nil {
		return err
	}
	if err := checkStoredImportIntents(dir, s.entries, reimport); err != nil {
		return err
	}
	if flags.via == "web" || flags.group != "" {
		return nil
	}
	s.history = make(map[string]*storedImportHistory, len(s.entries))
	var local *client.Client
	var checked map[storedImportReceipt]bool
	for _, entry := range s.entries {
		h := s.history[entry.fingerprint]
		if h == nil {
			h, err = readStoredImportHistory(dir, entry.fingerprint)
			if err != nil {
				return preconditionErr(fmt.Errorf("checking earlier stored imports: %w", err))
			}
			s.history[entry.fingerprint] = h
		}
		if reimport || len(h.Receipts) == 0 {
			continue
		}
		if local == nil {
			local, err = localClientForRoute(cmd.Context(), flags)
			if err != nil {
				return err
			}
			if !isLocalZoteroAPI(local.BaseURL) {
				return nil // a Web base cannot select the desktop connector
			}
			local.NoCache = true
			checked = make(map[storedImportReceipt]bool)
		}
		// Reuse the digest for the actual upload. Opening the source again
		// still verifies that it has not changed since this check.
		req, err := prepareStoredCreate(entry.number, entry.path)
		if err != nil {
			return err
		}
		entry.request = &req
		for i := len(h.Receipts) - 1; i >= 0; i-- {
			r := h.Receipts[i]
			if !strings.EqualFold(r.FileMD5, req.MD5) || checked[r] {
				continue
			}
			present, err := storedReplayPresent(local, r.Library, r.ParentKey, r.AttachmentKey, r.FileMD5)
			if err != nil {
				return preconditionErr(fmt.Errorf("cannot confirm earlier stored import %s (item %s, attachment %s); reconcile before retrying: %w", r.RunID, r.ParentKey, r.AttachmentKey, err))
			}
			if present {
				return storedImportReplayErr(fmt.Errorf("manifest entry %d: run %s already created item %s with attachment %s for this PDF; check the library and use --reimport only if you intend another copy", entry.number, r.RunID, r.ParentKey, r.AttachmentKey))
			}
			checked[r] = true
		}
	}
	return nil
}

func (e *importApplyStoredEntry) prepare() (storedUploadRequest, error) {
	if e.request != nil {
		return *e.request, nil
	}
	return prepareStoredCreate(e.number, e.path)
}

// The installation writer lock spans preflight through completion. Publish
// each payload's receipts durably before retiring any of its pending intents.
// A failed publication leaves the stricter interrupted-run guard in place.
func (s *importApplyIntentScope) publishReceipts(runID string, retire bool) error {
	for _, entry := range s.entries {
		if !entry.dispatched {
			continue
		}
		h := s.history[entry.fingerprint]
		if entry.status != "applied" {
			// Reconciliation matches a pending copy by session and digest.
			// Never let a sibling's receipt stand in for an uncertain copy.
			h.unresolved = true
			continue
		}
		entry.receipt.RunID = runID
		h.Receipts = append(h.Receipts, entry.receipt)
		h.pending = append(h.pending, entry.intentPath)
	}
	var errs []error
	for _, h := range s.history {
		if len(h.pending) == 0 || h.unresolved {
			continue
		}
		raw, err := json.Marshal(h)
		if err == nil {
			err = cliutil.AtomicWriteDurableFile(h.path, raw, 0o600, 0o700)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("saving %s; keeping pending intents: %w", h.path, err))
			continue
		}
		if !retire {
			continue
		}
		for _, path := range h.pending {
			if err := retireImportIntent(path); err != nil {
				errs = append(errs, fmt.Errorf("removing completed import intent %s: %w", path, err))
			}
		}
	}
	return errors.Join(errs...)
}
