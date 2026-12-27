// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A replacement must not discard evidence that this version does not decode.
const priorApplyIntent = `{ "session": "earlier", "connector_keys": ["first"], "future": {"id": 1234567890123456789} }` + "\n"

func TestImportApplyReimportFailedSave(t *testing.T) {
	for _, tc := range []struct {
		name       string
		saveStatus int
		wantSaves  int
		wantStatus string
	}{
		{"preflight", 0, 0, "failed"},
		{"rejected", http.StatusBadRequest, 1, "failed"},
		{"uncertain", http.StatusInternalServerError, 1, "conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateItemsCreateConnectorEnv(t)
			importfileJournal(t)
			fixture := newItemsCreateConnectorFixture(t, nil, 0)
			fixture.saveStatus = tc.saveStatus
			if tc.saveStatus == 0 {
				old := snapshotRecentParents
				t.Cleanup(func() { snapshotRecentParents = old })
				snapshotRecentParents = func(context.Context, *rootFlags, time.Time) (map[string]bool, error) {
					return nil, errors.New("snapshot unavailable")
				}
			}
			item := map[string]any{"itemType": "book", "title": "Earlier import"}
			pdf := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))
			manifest := writeImportApplyTestManifest(t, importManifest{
				SchemaVersion: importManifestSchemaVersion, Dir: filepath.Dir(pdf),
				Entries: []importManifestEntry{{Action: "create", Status: "resolved", Path: pdf, Item: item}},
			})
			path, _, err := importFilePendingPath([]byte(createBatchWriteToken("", "", item)+":1"), "import.apply.stored.entry")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(priorApplyIntent), 0o600); err != nil {
				t.Fatal(err)
			}

			env, _, err := runImportApplyTestCmdWithFlags(t, importApplyConnectorTestFlags(t), []string{"--attach-mode", "stored", "--reimport", manifest})
			if err == nil || env.Result == nil || len(env.Result.Items) != 1 || env.Result.Items[0].Status != tc.wantStatus {
				t.Fatalf("reimport: result=%+v err=%v, want one %s entry", env.Result, err, tc.wantStatus)
			}
			if fixture.saveItems != tc.wantSaves || len(fixture.savedIDs) != tc.wantSaves {
				t.Fatalf("reimport saved %d times with IDs %v, want %d saves", fixture.saveItems, fixture.savedIDs, tc.wantSaves)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.saveStatus == http.StatusInternalServerError {
				var pending importApplyPending
				if err := json.Unmarshal(raw, &pending); err != nil {
					t.Fatal(err)
				}
				if pending.Session != fixture.saveSession || len(pending.ConnectorKeys) != 1 || pending.ConnectorKeys[0] != fixture.savedIDs[0] {
					t.Fatalf("guard %s does not identify the uncertain save %s/%v", raw, fixture.saveSession, fixture.savedIDs)
				}
			} else if string(raw) != priorApplyIntent {
				t.Fatalf("reimport changed the earlier guard to %s without committing", raw)
			}

			_, _, err = runImportApplyTestCmdWithFlags(t, importApplyConnectorTestFlags(t), []string{"--attach-mode", "stored", manifest})
			if ExitCode(err) != 9 || fixture.saveItems != tc.wantSaves {
				t.Fatalf("automatic replay: err=%v saves=%d, want refusal without another save", err, fixture.saveItems)
			}
		})
	}
}

func TestImportApplyReimportPartialPublication(t *testing.T) {
	dir := t.TempDir()
	prior := filepath.Join(dir, "prior.json")
	fresh := filepath.Join(dir, "fresh.json")
	if err := os.WriteFile(prior, []byte(priorApplyIntent), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := newImportApplyCmd(&rootFlags{})
	if err := cmd.Flags().Set("reimport", "true"); err != nil {
		t.Fatal(err)
	}
	s := importApplyConnectorSession{cmd: cmd}
	// The reserved suffix forces the third publication to fail on every OS.
	batch := []*importApplyStoredEntry{
		{number: 1, intentPath: prior},
		{number: 2, intentPath: fresh},
		{number: 3, intentPath: filepath.Join(dir, "blocked.lock")},
	}
	if err := s.recordIntent(batch, make([]storedUploadRequest, len(batch)), make([]itemCreateResult, len(batch)), "L1"); err == nil {
		t.Fatal("published a batch with an invalid intent path")
	}
	if raw, err := os.ReadFile(prior); err != nil || string(raw) != priorApplyIntent {
		t.Fatalf("prior guard = %q, err=%v; want the original record", raw, err)
	}
	if _, err := os.Stat(fresh); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("new guard after failed publication: %v, want absent", err)
	}
}
