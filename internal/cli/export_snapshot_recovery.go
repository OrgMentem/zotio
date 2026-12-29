// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
)

// A crash after both renames can leave a completed cursor but no staging
// file. Check the published pair before treating the cursor as stale.
func completedSnapshotManifest(ctx context.Context, flags *rootFlags, output, checkpoint string, r snapshotRequest, cp *exportCheckpoint) (*exportLockfile, error) {
	if cp == nil || !cp.Done {
		return nil, nil
	}
	if _, err := os.Lstat(snapshotPartialPath(output)); !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// A translator cursor can finish before its rendered file reaches
	// staging. If the published pair does not match, let the translator
	// rebuild from the committed records in its companion file.
	canRebuild := checkpointFormat(*cp) != "jsonl" && checkpointFormat(*cp) == r.format
	manifest := snapshotManifestPath(output)
	for _, path := range []string{output, manifest} {
		exists, err := checkAtomicOutputTarget(path)
		if err != nil {
			return nil, err
		}
		if !exists {
			if canRebuild {
				return nil, nil
			}
			return nil, preconditionErr(fmt.Errorf("completed snapshot checkpoint has no published %s; rerun without --resume", path))
		}
	}
	lf, err := readExportLockfile(manifest)
	if err != nil {
		if canRebuild {
			return nil, nil
		}
		return nil, err
	}
	if lf.Scope != r.scope || lf.Format != r.format || lf.Count != cp.Fetched ||
		(lf.SchemaVersion < 3 && !legacyV2SnapshotCheckpoint(cp)) {
		if canRebuild {
			return nil, nil
		}
		return nil, preconditionErr(fmt.Errorf("published snapshot does not match the completed checkpoint; rerun without --resume"))
	}
	if err := validateCompletedSnapshotPair(output, checkpoint, lf, cp); err != nil {
		if canRebuild {
			return nil, nil
		}
		return nil, preconditionErr(fmt.Errorf("cannot clear the completed checkpoint: %w", err))
	}
	if err := checkPendingSnapshotTarget(ctx, flags, r, lf, cp); err != nil {
		return nil, err
	}
	return &lf, nil
}

// errLegacyRISOutput reports a RIS file that matches its companion records but
// was rendered before every record ended with a newline. The verified records
// can render it again.
var errLegacyRISOutput = errors.New("published RIS lacks a line break after a record; rerun without --resume")

// validateCompletedSnapshotPair returns errLegacyRISOutput only after every
// other check of the pair passed.
func validateCompletedSnapshotPair(output, checkpoint string, lf exportLockfile, cp *exportCheckpoint) error {
	var items []json.RawMessage
	var err, legacy error
	if lf.Format == "jsonl" {
		if cp != nil && cp.DataBytes != nil {
			info, err := os.Stat(output)
			if err != nil {
				return err
			}
			if info.Size() != *cp.DataBytes {
				return fmt.Errorf("published snapshot size does not match the completed checkpoint")
			}
		}
		items, err = readJSONLItems(output)
	} else {
		// A rendered snapshot cannot reproduce its item hashes. Its companion
		// file survives the final rename and is removed after the checkpoint.
		items, err = readJSONLItems(checkpoint + ".items.jsonl")
		if err == nil {
			if err := validateCompletedTranslatorOutput(output, lf.Format, items); errors.Is(err, errLegacyRISOutput) {
				legacy = err
			} else if err != nil {
				return err
			}
		}
	}
	if err != nil {
		return err
	}
	actual, err := buildExportLockfile(lf.Scope, lf.Format, items)
	if err != nil {
		return err
	}
	if actual.Count != lf.Count || actual.ContentSHA256 != lf.ContentSHA256 || !slices.Equal(actual.Items, lf.Items) {
		return fmt.Errorf("published snapshot data does not match its manifest")
	}
	if lf.Source != nil {
		if cp != nil && cp.LibraryVersion != "" && snapshotReportedVersion(cp.LibraryVersion) != lf.Source.LibraryVersion {
			return fmt.Errorf("published snapshot library version does not match the completed checkpoint")
		}
		library := lf.Source.Library
		if err := observeSnapshotLibrary(&library, items); err != nil {
			return err
		}
	}
	if lf.Resources != nil {
		for _, section := range []*snapshotResourceSection{lf.Resources.Collections, lf.Resources.Searches} {
			if completeVerifySection(section) {
				actual, err := buildExportLockfile("", "", section.Objects)
				if err != nil {
					return err
				}
				if actual.ContentSHA256 != section.SHA256 {
					return fmt.Errorf("published snapshot resource digest does not match its objects")
				}
			}
		}
	}
	return legacy
}

// rebuildLegacyRIS replaces the staged data of a pair that passed every check
// except the record separators.
func rebuildLegacyRIS(output, checkpoint string) error {
	items, err := readJSONLItems(checkpoint + ".items.jsonl")
	if err != nil {
		return err
	}
	rendered, _, _, err := snapshotPageBytes(items, "ris", nil)
	if err != nil {
		return err
	}
	return withAtomicOutputFile(snapshotPartialPath(output), exportOutputFileMode, func(w io.Writer) error {
		_, err := w.Write(rendered)
		return err
	})
}

// isLegacyRIS reports whether data is the plain concatenation of the records
// in items, without the line break that rendering now adds.
func isLegacyRIS(data []byte, items []json.RawMessage) bool {
	for _, item := range items {
		_, entries, _, err := snapshotPageBytes([]json.RawMessage{item}, "ris", nil)
		if err != nil {
			return false
		}
		if entries == 0 {
			continue
		}
		var record struct {
			RIS string `json:"ris"`
		}
		if json.Unmarshal(item, &record) != nil {
			return false
		}
		rest, ok := bytes.CutPrefix(data, []byte(record.RIS))
		if !ok {
			return false
		}
		data = rest
	}
	return len(data) == 0
}

func validateCompletedTranslatorOutput(output, format string, items []json.RawMessage) error {
	rendered, _, _, err := snapshotPageBytes(items, format, make(map[string]bool))
	if err != nil {
		return err
	}
	data, err := os.ReadFile(output)
	if err != nil {
		return err
	}
	if format == "csljson" {
		if len(data) < 2 || data[0] != '[' || data[len(data)-1] != ']' {
			return fmt.Errorf("published CSL-JSON is not an array")
		}
		data = data[1 : len(data)-1]
	}
	if !bytes.Equal(data, rendered) {
		if format == "ris" && isLegacyRIS(data, items) {
			return errLegacyRISOutput
		}
		return fmt.Errorf("published %s does not match the completed checkpoint", format)
	}
	return nil
}
