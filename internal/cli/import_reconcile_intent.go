// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

const storedEntryIntentFormat = "import.apply.stored.entry"

// Unlike the replay guard, reconciliation needs positive evidence. An old or
// damaged record still blocks replay but cannot identify a parent and child.
func readReconcileIntent(dir string, entry *importApplyStoredEntry) (*importApplyPending, error) {
	path, identity := importFilePendingPathIn(dir, []byte(entry.source), storedEntryIntentFormat)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("checking stored import intent: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("stored import intent %s is not a regular file", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading stored import intent: %w", err)
	}
	var rec importApplyPending
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil || dec.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("invalid stored import intent JSON at %s", path)
	}
	// Entry numbers can change when the user edits another manifest row.
	// The full digest includes the copy number of this exact record.
	if rec.Format != storedEntryIntentFormat || rec.ContentSHA256 != identity || rec.Records != 1 || rec.EntryNumber < 1 {
		return nil, fmt.Errorf("stored import intent does not identify this manifest entry")
	}
	if !intentHexID(rec.Session) || len(rec.ConnectorKeys) != 1 || !intentHexID(rec.ConnectorKeys[0]) || !intentHexID(rec.FileMD5) {
		return nil, fmt.Errorf("invalid stored import session, connector key or file MD5")
	}
	if len(rec.Target) < 2 || (rec.Target[0] != 'C' && rec.Target[0] != 'L') || !intentNumericID(rec.Target[1:]) {
		return nil, fmt.Errorf("invalid stored import connector target")
	}
	// An empty desktop can supply no ID. Only a receipt from this session
	// can identify the library in that case, never a pending search.
	if rec.Library != "" && (!strings.HasPrefix(rec.Library, "users/") || !intentNumericID(strings.TrimPrefix(rec.Library, "users/"))) {
		return nil, fmt.Errorf("invalid stored import personal library identity")
	}
	started, err := time.Parse(time.RFC3339, rec.StartedAt)
	// StartedAt has second precision. The snapshot starts before dispatch.
	if err != nil || started.IsZero() || started.After(time.Now()) || rec.CreatedAfter.IsZero() || !rec.CreatedAfter.Before(started.Add(time.Second)) {
		return nil, fmt.Errorf("invalid stored import intent time window")
	}
	if rec.PriorParents == nil {
		return nil, fmt.Errorf("stored import intent lacks the before-save snapshot")
	}
	for key, present := range rec.PriorParents {
		if !present || !isZoteroObjectKey(key) {
			return nil, fmt.Errorf("invalid parent key in stored import snapshot")
		}
	}
	source, err := entry.connectorSourceURL()
	if err != nil || rec.SourceURL != source {
		return nil, fmt.Errorf("stored import source URL does not match this manifest entry")
	}
	return &rec, nil
}

func intentHexID(value string) bool {
	return len(value) == 32 && strings.Trim(value, "0123456789abcdef") == ""
}

func intentNumericID(value string) bool {
	id, err := strconv.ParseInt(value, 10, 64)
	return err == nil && id > 0 && value[0] >= '1' && value[0] <= '9'
}
