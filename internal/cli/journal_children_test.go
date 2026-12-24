// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zotio/internal/mutation"
)

func TestJournalUndoCreateChecksLiveChildOwnership(t *testing.T) {
	const parent = "ABCD2345"
	const other = "BCDE2345"
	const child = "CDEF2345"
	const prefix = "/users/111/items/"
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	end := start.Add(4 * time.Minute)
	for _, tc := range []struct {
		name, childType string
		added           time.Time
		known, later    bool
		paged, blocked  bool
		stop            bool
	}{
		{name: "connector fetch while the run is active", childType: "attachment", added: start.Add(time.Minute)},
		{name: "known attachment key", childType: "attachment", added: start.Add(-time.Hour), known: true},
		{name: "existing note moved under parent", childType: "note", added: start.Add(-time.Hour), blocked: true},
		{name: "note added in the connector window", childType: "note", added: end.Add(time.Minute), blocked: true},
		{name: "attachment attached ten minutes later on page two", childType: "attachment", added: end.Add(10 * time.Minute), paged: true, blocked: true},
		{name: "ordinary conflict stops unless continue-on-error is set", childType: "note", added: end, blocked: true, stop: true},
		{name: "child appears after a clean preview", childType: "note", added: end.Add(10 * time.Minute), later: true, blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setMutationCLIEndpoint(t, "")
			installJournalIdentityRecorders(t)
			var parentTrashed, otherTrashed, applying, removed atomic.Bool
			var childReads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET " + prefix + parent:
					_, _ = w.Write([]byte(`{"version":17,"data":{"itemType":"book"}}`))
				case "GET " + prefix + other:
					_, _ = w.Write([]byte(`{"version":17,"data":{"itemType":"note"}}`))
				case "GET " + prefix + parent + "/children":
					childReads.Add(1)
					if removed.Load() || (tc.later && !applying.Load()) {
						w.Header().Set("Total-Results", "0")
						_, _ = w.Write([]byte(`[]`))
						return
					}
					total := "1"
					if tc.paged {
						total = "101"
					}
					w.Header().Set("Total-Results", total)
					if tc.paged && r.URL.Query().Get("start") == "0" {
						const alphabet = "23456789ABCDEFGHIJKLMNPQRSTUVWXYZ"
						rows := make([]map[string]any, 100)
						for i := range rows {
							key := fmt.Sprintf("TRSHZZ%c%c", alphabet[i/len(alphabet)], alphabet[i%len(alphabet)])
							rows[i] = map[string]any{"key": key, "data": map[string]any{"deleted": 1}}
						}
						_ = json.NewEncoder(w).Encode(rows)
						return
					}
					_, _ = fmt.Fprintf(w, `[{"key":%q,"data":{"itemType":%q,"contentType":"application/pdf","dateAdded":%q}}]`, child, tc.childType, tc.added.Format(time.RFC3339))
				case "GET " + prefix + child + "/children":
					w.Header().Set("Total-Results", "0")
					_, _ = w.Write([]byte(`[]`))
				case "PATCH " + prefix + parent, "PATCH " + prefix + other:
					if !applying.Load() || r.Header.Get("If-Unmodified-Since-Version") != "17" {
						t.Errorf("unexpected or unguarded patch: %s", r.URL.Path)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if r.URL.Path == prefix+parent {
						parentTrashed.Store(true)
					} else {
						otherTrashed.Store(true)
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			configPath := testConfigFile(t, server.URL+"/users/111")
			dir, err := journalDirFor("")
			if err != nil {
				t.Fatal(err)
			}
			changes := []mutation.Change{{Field: "item", Add: "created"}}
			entry := mutation.JournalEntry{
				RunID: "created", Library: "user", Timestamp: end, StartedAt: &start,
				Ops: []mutation.JournalOp{
					{ID: "parent", Key: parent, Kind: "import_create", Status: "applied", Changes: changes, Connector: true},
					{ID: "other", Key: other, Kind: "item_create", Status: "applied", Changes: changes},
				},
			}
			if tc.known {
				entry.Ops[0].CreatedChild = child
			}
			if err := mutation.WriteEntry(dir, entry); err != nil {
				t.Fatal(err)
			}
			journalPath := filepath.Join(dir, mutation.JournalFileName)
			before, err := os.ReadFile(journalPath)
			if err != nil {
				t.Fatal(err)
			}
			args := []string{"--config", configPath, "journal", "undo", entry.RunID, "--json"}
			out, _, err := runJournalIdentityCommand(t, args...)
			if tc.blocked && !tc.later {
				if ExitCode(err) != 1 || !strings.Contains(out, `"foreign_children"`) || !strings.Contains(out, child) {
					t.Fatalf("preview should identify the foreign child: stdout=%s err=%v", out, err)
				}
				if !strings.Contains(out, "created items have children this run did not create: "+parent+" (children "+child+")") || strings.Contains(out, "cannot verify") {
					t.Fatalf("preview that verified a foreign child must name it, not claim it cannot verify: %s", out)
				}
			} else if err != nil {
				t.Fatalf("unexpected preview denial: stdout=%s err=%v", out, err)
			}
			if entries, err := mutation.ListEntries(dir); err != nil || len(entries) != 1 {
				t.Fatalf("preview reserved an undo: entries=%+v err=%v", entries, err)
			}
			applying.Store(true)
			applyArgs := append(args, "--yes")
			if !tc.stop {
				applyArgs = append(applyArgs, "--continue-on-error")
			}
			out, _, err = runJournalIdentityCommand(t, applyArgs...)
			if tc.blocked {
				if ExitCode(err) != 1 || !strings.Contains(out, `"status": "conflict"`) || !strings.Contains(out, child) {
					t.Fatalf("apply should name the child and report a conflict: stdout=%s err=%v", out, err)
				}
			} else if err != nil {
				t.Fatalf("unexpected apply denial: stdout=%s err=%v", out, err)
			}
			if parentTrashed.Load() == tc.blocked || otherTrashed.Load() == tc.stop {
				t.Fatalf("unexpected parent/other trash: %t/%t", parentTrashed.Load(), otherTrashed.Load())
			}
			wantReads := int32(2)
			if tc.paged {
				wantReads = 4
			}
			if got := childReads.Load(); got != wantReads {
				t.Fatalf("child reads = %d, want %d (check again at apply and do not check the note)", got, wantReads)
			}
			if tc.stop {
				after, err := os.ReadFile(journalPath)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatalf("a refusal without a write changed the journal: %v", err)
				}
				removed.Store(true)
				if _, _, err := runJournalIdentityCommand(t, applyArgs...); err != nil || !parentTrashed.Load() || !otherTrashed.Load() {
					t.Fatalf("retry after removing child did not undo both creates: %v", err)
				}
			}
		})
	}
}

func TestJournalUndoIdentifiedMembershipDryRunDoesNotSendOrReserve(t *testing.T) {
	setMutationCLIEndpoint(t, "")
	installJournalIdentityRecorders(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("dry run sent %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	configPath := testConfigFile(t, server.URL+"/users/111")
	dir, err := journalDirFor("")
	if err != nil {
		t.Fatal(err)
	}
	entry := journalTestEntry(t, "identified", "items.tags.add")
	entry.LibraryIdentity = "users/111"
	if err := mutation.WriteEntry(dir, entry); err != nil {
		t.Fatal(err)
	}
	out, _, err := runJournalIdentityCommand(t, "--config", configPath, "journal", "undo", entry.RunID, "--yes", "--dry-run", "--json")
	var env mutation.Envelope
	if err != nil || json.Unmarshal([]byte(out), &env) != nil || env.Mode != "preview" || len(env.Plan.Operations) != 1 {
		t.Fatalf("dry run = %s; err=%v", out, err)
	}
	if entries, err := mutation.ListEntries(dir); err != nil || len(entries) != 1 || entries[0].RunID != entry.RunID {
		t.Fatalf("dry run changed the journal: %+v, %v", entries, err)
	}
}
