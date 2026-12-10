// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"zotio/internal/mutation"
)

func writeJournalUndoCreateFixture(t *testing.T, identity string, keys ...string) string {
	t.Helper()
	dir, err := journalDirFor("")
	if err != nil {
		t.Fatal(err)
	}
	entry := mutation.JournalEntry{RunID: "original", Library: "user", LibraryIdentity: identity}
	for _, key := range keys {
		entry.Ops = append(entry.Ops, mutation.JournalOp{
			ID: key, Key: key, Kind: "item_create", Status: "applied",
			Changes: []mutation.Change{{Field: "item", Add: "created"}},
		})
	}
	if err := mutation.WriteEntry(dir, entry); err != nil {
		t.Fatal(err)
	}
	return entry.RunID
}

func TestJournalUndoRefusesCrossLibraryRedirect(t *testing.T) {
	setMutationCLIEndpoint(t, "")
	installJournalIdentityRecorders(t)
	const from = "/zotero/users/111/items/ABCD2345"
	const to = "/zotero/users/333/items/ABCD2345"
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.Method + " " + req.URL.Path {
		case "GET " + from:
			_, _ = w.Write([]byte(`{"version":7,"meta":{"numChildren":0},"data":{"itemType":"book"}}`))
		case "PATCH " + from:
			writes.Add(1)
			w.Header().Set("Location", to)
			w.WriteHeader(http.StatusTemporaryRedirect)
		default:
			t.Errorf("unexpected inverse request: %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	cfg := testConfigFile(t, server.URL+"/zotero/users/111")
	run := writeJournalUndoCreateFixture(t, "users/111", journalIdentityKey)
	out, _, err := runJournalIdentityCommand(t, "--config", cfg, "journal", "undo", run, "--yes", "--json")
	if ExitCode(err) != 5 || writes.Load() != 1 || !strings.Contains(out, "users/333") || strings.Contains(out, "unknown") {
		t.Fatalf("redirected undo: stdout=%s, exit=%d, err=%v, writes=%d", out, ExitCode(err), err, writes.Load())
	}
}

func TestJournalUndoChildScanRequiresTotalCoverage(t *testing.T) {
	for _, tc := range []struct{ name, total string }{{"truncated page", "1"}, {"missing total", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			setMutationCLIEndpoint(t, "")
			installJournalIdentityRecorders(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.Method + " " + req.URL.Path {
				case "GET /users/111/items/ABCD2345":
					_, _ = w.Write([]byte(`{"version":7,"meta":{"numChildren":1},"data":{"itemType":"book"}}`))
				case "GET /users/111/items/ABCD2345/children":
					if tc.total != "" {
						w.Header().Set("Total-Results", tc.total)
					}
					_, _ = w.Write([]byte(`[]`))
				default:
					t.Errorf("incomplete scan allowed %s %s", req.Method, req.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			cfg := testConfigFile(t, server.URL+"/users/111")
			run := writeJournalUndoCreateFixture(t, "users/111", journalIdentityKey)
			out, _, err := runJournalIdentityCommand(t, "--config", cfg, "journal", "undo", run, "--yes", "--json")
			if ExitCode(err) != 1 || !strings.Contains(out, `"status": "conflict"`) || !strings.Contains(out, `"children_incomplete"`) {
				t.Fatalf("incomplete children scan: stdout=%s, err=%v", out, err)
			}
		})
	}
}

func TestJournalUndoChildlessCreatesSkipChildrenRequests(t *testing.T) {
	setMutationCLIEndpoint(t, "")
	installJournalIdentityRecorders(t)
	var parents, writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/users/111/items/ABCD2345" && req.URL.Path != "/users/111/items/BCDE2345" {
			t.Errorf("unexpected request for childless item: %s %s", req.Method, req.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case http.MethodGet:
			parents.Add(1)
			_, _ = w.Write([]byte(`{"version":7,"meta":{"numChildren":0},"data":{"itemType":"book"}}`))
		case http.MethodPatch:
			writes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected method: %s", req.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	cfg := testConfigFile(t, server.URL+"/users/111")
	run := writeJournalUndoCreateFixture(t, "users/111", "ABCD2345", "BCDE2345")
	args := []string{"--config", cfg, "journal", "undo", run, "--json"}
	if _, _, err := runJournalIdentityCommand(t, args...); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runJournalIdentityCommand(t, append(args, "--yes")...); err != nil {
		t.Fatal(err)
	}
	if parents.Load() != 4 || writes.Load() != 2 {
		t.Fatalf("requests: %d parent reads and %d writes", parents.Load(), writes.Load())
	}
}

func TestJournalUndoPreviewWhenChildrenAreUnavailable(t *testing.T) {
	for _, name := range []string{"keyless desktop", "Web read failure"} {
		t.Run(name, func(t *testing.T) {
			setMutationCLIEndpoint(t, "")
			installJournalIdentityRecorders(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if name == "Web read failure" && req.Method == http.MethodGet {
					if !strings.HasSuffix(req.URL.Path, "/children") {
						_, _ = w.Write([]byte(`{"version":7,"meta":{"numChildren":1},"data":{"itemType":"book"}}`))
						return
					}
					w.WriteHeader(http.StatusForbidden)
					return
				}
				t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
			}))
			defer server.Close()
			base, id := server.URL+"/users/111", "users/111"
			if name == "keyless desktop" {
				base, id = "http://127.0.0.1:23119/api/users/0", ""
				t.Setenv("ZOTERO_API_KEY", "")
				redirectConnectorDialsToFixture(t, server)
			}
			cfg := testConfigFile(t, base)
			run := writeJournalUndoCreateFixture(t, id, "ABCD2345", "BCDE2345")
			args := []string{"--config", cfg, "journal", "undo", run, "--json"}
			out, stderr, err := runJournalIdentityCommand(t, args...)
			if err != nil || !strings.Contains(out, `"children_not_checked"`) || !strings.Contains(out, "ABCD2345") || !strings.Contains(out, "BCDE2345") || strings.Count(stderr, "cannot check children in this preview") != 1 {
				t.Fatalf("preview without child check: stdout=%s stderr=%s err=%v", out, stderr, err)
			}
			if out, _, err := runJournalIdentityCommand(t, append(args, "--yes")...); err == nil || (name == "Web read failure" && (ExitCode(err) != 1 || !strings.Contains(out, `"children_incomplete"`))) {
				t.Fatal("apply accepted an unchecked create")
			}
		})
	}
}
