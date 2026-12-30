// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Durable intent record for connector file imports.

package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"zotio/internal/cliutil"
)

// importFilePending is written before a connector import is dispatched and
// removed only after a confirmed outcome reaches the caller's safe completion
// point. File and PDF imports retain it through journal publication and
// rendering, and keep it after interrupted or uncertain outcomes. The connector
// cannot reliably answer "did session X commit?", so a surviving record prevents a
// blind replay of bytes that an earlier run may already have imported.
type importFilePending struct {
	Session       string `json:"session"`
	StartedAt     string `json:"started_at"`
	Format        string `json:"format"`
	Records       int    `json:"records"`
	Target        string `json:"target,omitempty"`
	ContentSHA256 string `json:"content_sha256"`
}

// importFilePendingPath places the record beside the library's journal, keyed
// by the file's content so a renamed copy of the same file is still caught.
func importFilePendingPath(content []byte, format string) (path, identity string, err error) {
	dir, err := journalDir()
	if err != nil {
		return "", "", err
	}
	path, identity = importFilePendingPathIn(dir, content, format)
	return path, identity, nil
}

func importFilePendingPathIn(dir string, content []byte, format string) (path, identity string) {
	sum := sha256.New()
	sum.Write([]byte(format))
	sum.Write([]byte{0})
	sum.Write(content)
	identity = hex.EncodeToString(sum.Sum(nil))
	return filepath.Join(dir+".import-pending", identity[:32]+".json"), identity
}

// readImportFilePending returns the unreconciled record at path, or nil.
func readImportFilePending(path string) (*importFilePending, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // G703: the path is a content hash under the state directory.
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading import intent record %s: %w", path, err)
	}
	var rec importFilePending
	if err := json.Unmarshal(raw, &rec); err != nil {
		// An unreadable record still proves a run was dispatched; refuse
		// rather than treat it as absent.
		return &importFilePending{Session: "unknown"}, nil
	}
	return &rec, nil
}

func writeImportFilePending(path string, rec importFilePending) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return cliutil.AtomicWriteDurableFile(path, raw, 0o600, 0o700)
}

func newImportFilePending(session, identity, format string, records int, target string) importFilePending {
	return importFilePending{
		Session: session, StartedAt: time.Now().UTC().Format(time.RFC3339),
		Format: format, Records: records, Target: target, ContentSHA256: identity,
	}
}

// retireImportIntent removes a completed run's replay guard and syncs the
// directory so a power loss cannot restore it. A process killed before this
// call still leaves the guard; that is the deliberate fail-closed state, since
// the connector cannot report whether a session committed.
func retireImportIntent(path string) error {
	if err := os.Remove(path); err != nil { //nolint:gosec // G703: the path is a content hash under the state directory.
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

// importIntentsExist lets other routes skip hashing only when the directory
// is absent or empty. On a probe error, check the exact record instead:
// a directory can allow lookup by name even when listing it fails.
func importIntentsExist() bool {
	dir, err := journalDir()
	if err != nil {
		return true
	}
	f, err := os.Open(dir + ".import-pending")
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	return !errors.Is(err, io.EOF)
}

// refuseUnconfirmedPDFImport refuses a stored create for a PDF that import pdf
// sent to Zotero desktop without a confirmed outcome.
func refuseUnconfirmedPDFImport(path string) error {
	if !importIntentsExist() {
		return nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil // the modes that need the file refuse on their own
	}
	if err != nil {
		return err
	}
	pendingPath, _, err := importFilePendingPath(data, "pdf")
	if err != nil {
		return err
	}
	prior, err := readImportFilePending(pendingPath)
	if err != nil || prior == nil {
		return err
	}
	return unconfirmedPDFImportErr(prior, pendingPath)
}

func unconfirmedPDFImportErr(prior *importFilePending, path string) error {
	return preconditionErr(fmt.Errorf("an earlier save of this exact PDF (session %s, started %s) may already have committed; check the library and reconcile that session before removing %s and retrying", prior.Session, prior.StartedAt, path))
}
