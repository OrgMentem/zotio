// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"zotio/internal/connector"
	"zotio/internal/mutation"
)

func TestJournalIdentityUsesDispatchedClientAfterConfigReplacement(t *testing.T) {
	setMutationCLIEndpoint(t, "")
	installJournalIdentityRecorders(t)
	var configPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/zotero/users/111/items" {
			t.Errorf("unexpected create request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		updated := fmt.Sprintf("base_url = %q\n", "http://"+r.Host+"/zotero/users/333")
		if err := os.WriteFile(configPath, []byte(updated), 0o600); err != nil {
			t.Errorf("replace config during create: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprintf(w, `{"success":{"0":%q},"successful":{},"unchanged":{},"failed":{}}`, journalIdentityKey)
	}))
	defer server.Close()
	configPath = testConfigFile(t, server.URL+"/zotero/users/111")
	env, err := runMutationCLI(t, "", "--config", configPath, "items", "create", "--items", `{"itemType":"book","title":"Old target"}`, "--yes", "--json")
	if err != nil {
		t.Fatal(err)
	}
	runID := journalIdentityRunID(t, env)
	assertJournalIdentityRecords(t, "", runID, "user", "users/111")
	if _, _, err := runJournalIdentityCommand(t, "--config", configPath, "journal", "undo", runID, "--yes", "--json"); ExitCode(err) != 2 {
		t.Fatalf("undo against changed config: %v (exit %d)", err, ExitCode(err))
	}
}

func TestJournalIdentityMixedWritesRejectUnverifiedInverses(t *testing.T) {
	for _, tc := range []struct{ name, otherRoute, message string }{
		{name: "Web and connector", otherRoute: "/connector/saveItems", message: "without a verified library: other"},
		{name: "two Web libraries", otherRoute: "/users/333/items/ABCD5678", message: "other (users/333)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setMutationCLIEndpoint(t, "")
			installJournalIdentityRecorders(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPatch && (r.URL.Path == "/users/111/items/"+journalIdentityKey || r.URL.Path == tc.otherRoute):
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodPost && r.URL.Path == tc.otherRoute:
					w.WriteHeader(http.StatusCreated)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			base := testConfigFile(t, server.URL+"/users/111")
			otherBase := testConfigFile(t, server.URL+"/users/333")
			flags := &rootFlags{yes: true, configPath: base, maxChanges: -1}
			known, err := flags.newClient()
			if err != nil {
				t.Fatal(err)
			}
			flags.configPath = otherBase
			other, err := flags.newClient()
			if err != nil {
				t.Fatal(err)
			}
			flags.configPath = base
			conn := connector.New(server.URL+"/connector", time.Second)
			flags.observeJournalConnectorWrites(conn)
			changes := []mutation.Change{{Field: "tags", Add: "example"}}
			ops := []mutation.Op{
				{ID: "known", Key: journalIdentityKey, Kind: "tag_add", Changes: changes, Apply: func() (string, any, error) {
					_, _, err := known.PatchWithHeaders("/items/"+journalIdentityKey, map[string]any{"tags": []string{"example"}}, nil)
					return "applied", nil, err
				}},
				{ID: "other", Key: "ABCD5678", Kind: "tag_add", Changes: changes, Apply: func() (string, any, error) {
					if tc.otherRoute == "/connector/saveItems" {
						return "applied", nil, conn.SaveItems(t.Context(), "test-session", "https://example.test/", []map[string]any{{"id": "test-item", "itemType": "book", "title": "Journal test"}})
					}
					_, _, err := other.PatchWithHeaders("/items/ABCD5678", map[string]any{"tags": []string{"example"}}, nil)
					return "applied", nil, err
				}},
			}
			env, err := runMutation(t.Context(), flags, "items.tags.add", ops)
			if err != nil {
				t.Fatal(err)
			}
			runID := env.Journal.(map[string]any)["run_id"].(string)
			dir, err := journalDirFor("")
			if err != nil {
				t.Fatal(err)
			}
			entry, err := mutation.ReadEntry(dir, runID)
			if err != nil || !entry.LibraryIdentityMixed || entry.LibraryIdentity != "" || entry.Ops[0].LibraryIdentity != "users/111" {
				t.Fatalf("mixed journal = %+v, %v", entry, err)
			}
			_, stderr, err := runJournalIdentityCommand(t, "--config", base, "journal", "undo", runID, "--yes", "--json")
			if ExitCode(err) != 9 || !strings.Contains(err.Error(), tc.message) || strings.Contains(stderr, "predates") {
				t.Fatalf("mixed undo: err=%v, stderr=%s", err, stderr)
			}
		})
	}
}

func TestJournalIdentityDuplicatePDFAttachUsesWebTarget(t *testing.T) {
	const parent = "PHMIJWH3"
	setMutationCLIEndpoint(t, "")
	fu := newFakeZoteroUpload(t, parent)
	setUploadTestEnv(t, fu)
	installJournalIdentityRecorders(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tail, ok := strings.CutPrefix(r.URL.Path, "/users/111/"); ok {
			r = r.Clone(r.Context())
			r.URL.Path = "/users/0/" + tail
		}
		fu.handle(w, r)
	}))
	defer server.Close()
	t.Setenv("ZOTERO_BASE_URL", server.URL+"/users/111")
	flags := &rootFlags{yes: true, maxChanges: -1, timeout: time.Second}
	c, err := flags.newClient()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.HTTPClient.Transport.(*http.Transport); !ok {
		t.Fatal("write tracing changed the transport type and disabled the external dial guard")
	}
	cmd := newImportPDFCmd(flags)
	cmd.SetContext(t.Context())
	pdf := writeUploadFixture(t, "duplicate.pdf", []byte(uploadFixturePDF))
	op := importPDFOpWithOptions(cmd, flags, nil, pdf, "duplicate.pdf", 1, importPDFOptions{
		OnDuplicate: "attach", Duplicate: scanResult{Status: "duplicate", ItemKey: parent, DOI: "10.1037/0021-9010.87.4.611"},
	})
	env, err := runMutation(t.Context(), flags, "import.pdf", []mutation.Op{op})
	if err != nil {
		t.Fatal(err)
	}
	assertJournalIdentityRecords(t, "", journalIdentityRunID(t, env), "user", "users/111")
}

func TestJournalUndoQuietSuppressesLegacyWarning(t *testing.T) {
	setMutationCLIEndpoint(t, "")
	installJournalIdentityRecorders(t)
	dir, err := journalDirFor("")
	if err != nil {
		t.Fatal(err)
	}
	entry := journalTestEntry(t, "legacy", "items.tags.add")
	if err := mutation.WriteEntry(dir, entry); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := runJournalIdentityCommand(t, "journal", "undo", entry.RunID, "--quiet"); err != nil || stderr != "" {
		t.Fatalf("quiet legacy preview: stderr=%q err=%v", stderr, err)
	}
}
