// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReconcileStoredIntentEvidence(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "journal")
	item := map[string]any{"itemType": "book", "title": "Same book"}
	copies := make(map[string]int)
	_, first := storedEntryIdentity(item, copies)
	_, second := storedEntryIdentity(item, copies)
	entry := &importApplyStoredEntry{
		number: 2, source: second, path: filepath.Join(t.TempDir(), "file name.pdf"),
		priorParents: map[string]bool{"EARLIERX": true},
	}
	batch := []*importApplyStoredEntry{entry}
	if err := checkStoredImportIntents(dir, batch, false); err != nil {
		t.Fatal(err)
	}
	floor := time.Now().UTC().Add(-recentItemClockSkew)
	result := itemCreateResult{Session: strings.Repeat("a", 32), ConnKey: strings.Repeat("b", 32), CreatedAfter: floor}
	req := storedUploadRequest{MD5: strings.Repeat("c", 32)}
	s := importApplyConnectorSession{cmd: newImportApplyCmd(&rootFlags{})}
	s.parents.library = "users/42"
	if err := s.recordIntent(batch, []storedUploadRequest{req}, []itemCreateResult{result}, "L1"); err != nil {
		t.Fatal(err)
	}
	if got, err := readReconcileIntent(dir, &importApplyStoredEntry{source: first}); got != nil || err != nil {
		t.Fatalf("first copy: got %+v, %v; want absent", got, err)
	}
	entry.number = 4 // An unrelated manifest edit must not lose the intent.
	got, err := readReconcileIntent(dir, entry)
	if err != nil || got == nil || !got.CreatedAfter.Equal(floor) || got.Library != "users/42" || !got.PriorParents["EARLIERX"] || got.SourceURL != localFileURL(entry.path) || got.FileMD5 != req.MD5 || got.Session != result.Session {
		t.Fatalf("dispatch evidence = %+v, %v", got, err)
	}
	write := func(t *testing.T, raw []byte) {
		t.Helper()
		if err := os.WriteFile(entry.intentPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, change := range map[string]func(*importApplyPending){
		"foreign identity": func(r *importApplyPending) { r.ContentSHA256 = strings.Repeat("0", 64) },
		"wrong format":     func(r *importApplyPending) { r.Format = "ris" },
		"no snapshot":      func(r *importApplyPending) { r.PriorParents = nil },
		"bad key":          func(r *importApplyPending) { r.PriorParents = map[string]bool{"BAD": true} },
		"false exclusion":  func(r *importApplyPending) { r.PriorParents = map[string]bool{"EARLIERX": false} },
		"group":            func(r *importApplyPending) { r.Library = "groups/42" },
		"alias":            func(r *importApplyPending) { r.Library = "users/0" },
		"bad session":      func(r *importApplyPending) { r.Session = "unknown" },
		"bad digest":       func(r *importApplyPending) { r.FileMD5 = strings.Repeat("x", 32) },
		"no connector key": func(r *importApplyPending) { r.ConnectorKeys = nil },
		"bad timestamp":    func(r *importApplyPending) { r.StartedAt = "yesterday" },
		"missing floor":    func(r *importApplyPending) { r.CreatedAfter = time.Time{} },
		"inverted window":  func(r *importApplyPending) { r.CreatedAfter = time.Now().Add(time.Hour) },
		"changed source":   func(r *importApplyPending) { r.SourceURL = "https://example.org/other.pdf" },
	} {
		t.Run(name, func(t *testing.T) {
			rec := *got
			change(&rec)
			raw, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			write(t, raw)
			if rec, err := readReconcileIntent(dir, entry); err == nil || rec != nil {
				t.Fatalf("accepted incomplete evidence: %+v, %v", rec, err)
			}
		})
	}
	got.Library = ""
	got.PriorParents = map[string]bool{}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	write(t, raw)
	if rec, err := readReconcileIntent(dir, entry); err != nil || rec == nil || rec.Library != "" || rec.PriorParents == nil {
		t.Fatalf("empty desktop evidence = %+v, %v", rec, err)
	}
	write(t, append(raw, '{'))
	if rec, err := readReconcileIntent(dir, entry); err == nil || rec != nil {
		t.Fatalf("accepted corrupt intent: %+v, %v", rec, err)
	}
}
