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
	"slices"
	"strings"
	"sync"
	"testing"

	"zotio/internal/config"
	"zotio/internal/mutation"
)

const journalIdentityKey = "ABCD2345"

func installJournalIdentityRecorders(t *testing.T) {
	t.Helper()
	t.Setenv("ZOTERO_DATA_DIR", t.TempDir())
	prevRun, prevOp := mutationJournalRecorder, mutationOutcomeRecorder
	mutationJournalRecorder, mutationOutcomeRecorder = recordMutationJournal, recordMutationOutcome
	t.Cleanup(func() { mutationJournalRecorder, mutationOutcomeRecorder = prevRun, prevOp })
}

func runJournalIdentityCommand(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var flags rootFlags
	root := newRootCmd(&flags)
	root.SilenceErrors, root.SilenceUsage = true, true
	root.SetArgs(args)
	var out, stderr bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&stderr)
	err := ExecuteRootInProcess(t.Context(), root)
	if err != nil && out.Len() == 0 && effectiveOutputMode(root, &flags).json {
		PrintErrorJSON(&out, err)
	}
	return out.String(), stderr.String(), err
}

func journalIdentityRunID(t *testing.T, env mutation.Envelope) string {
	t.Helper()
	journal, _ := env.Journal.(map[string]any)
	runID, _ := journal["run_id"].(string)
	if runID == "" || env.Result == nil || env.Result.Summary.Applied != 1 {
		t.Fatalf("expected one journaled apply: %+v", env)
	}
	return runID
}

// Check the physical records as well as the folded entry. A stopped run may
// leave only the checkpoint, which must carry the same account check.
func assertJournalIdentityRecords(t *testing.T, group, runID, library, identity string) {
	t.Helper()
	dir, err := journalDirFor(group)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, mutation.JournalFileName))
	if err != nil {
		t.Fatal(err)
	}
	var partial, final bool
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte{'\n'}) {
		var entry mutation.JournalEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatal(err)
		}
		if entry.RunID != runID {
			continue
		}
		if entry.Library != library || entry.LibraryIdentity != identity || (identity == "" && bytes.Contains(line, []byte(`"library_identity"`))) {
			t.Fatalf("recorded library = %s, want %s and identity %q", line, library, identity)
		}
		partial = partial || entry.Partial
		final = final || !entry.Partial
	}
	if !partial || !final {
		t.Fatalf("missing checkpoint or final record for %s: %s", runID, raw)
	}
}

func TestJournalIdentityGuardsWebUndo(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	items := map[string]bool{"/users/333/items/" + journalIdentityKey: false}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch r.Method {
		case http.MethodPost:
			if r.URL.Path != "/users/111/items" && r.URL.Path != "/groups/222/items" {
				t.Errorf("unexpected create: %s", r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			items[r.URL.Path+"/"+journalIdentityKey] = false
			_, _ = fmt.Fprintf(w, `{"success":{"0":%q},"successful":{},"unchanged":{},"failed":{}}`, journalIdentityKey)
		case http.MethodGet:
			if strings.HasSuffix(r.URL.Path, "/children") {
				if trashed, exists := items[strings.TrimSuffix(r.URL.Path, "/children")]; !exists || trashed {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Total-Results", "0")
				_, _ = w.Write([]byte(`[]`))
				return
			}
			if trashed, exists := items[r.URL.Path]; !exists || trashed {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Last-Modified-Version", "7")
			_, _ = fmt.Fprintf(w, `{"key":%q,"version":7}`, journalIdentityKey)
		case http.MethodPatch:
			var data struct{ Deleted int }
			if err := json.NewDecoder(r.Body).Decode(&data); err != nil || data.Deleted != 1 || r.Header.Get("If-Unmodified-Since-Version") != "7" {
				t.Errorf("unexpected trash request: %+v, guard %q, error %v", data, r.Header.Get("If-Unmodified-Since-Version"), err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			items[r.URL.Path] = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected HTTP method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()
	setMutationCLIEndpoint(t, "")
	// A direct Web client takes its actual account from the base, not this
	// hybrid-route override. Explicit --config may change the direct base.
	t.Setenv("ZOTERO_USER_ID", "555")
	installJournalIdentityRecorders(t)
	configA := testConfigFile(t, server.URL+"/users/111")
	configB := testConfigFile(t, server.URL+"/users/333")
	create := func(args ...string) string {
		t.Helper()
		env, err := runMutationCLI(t, "", append(args, "--config", configA, "items", "create", "--items", `{"itemType":"book","title":"Example"}`, "--yes", "--json")...)
		if err != nil {
			t.Fatal(err)
		}
		return journalIdentityRunID(t, env)
	}
	personalRun := create()
	assertJournalIdentityRecords(t, "", personalRun, "user", "users/111")
	assertJournalIdentityRecords(t, "222", create("--group", "222"), "group:222", "groups/222")
	mu.Lock()
	if !slices.Equal(requests, []string{"POST /users/111/items", "POST /groups/222/items"}) {
		t.Errorf("create requests = %v", requests)
	}
	requests = nil
	mu.Unlock()

	_, _, err := runJournalIdentityCommand(t, "--config", configB, "journal", "undo", personalRun, "--yes", "--json")
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "users/111") || !strings.Contains(err.Error(), "users/333") || !strings.Contains(err.Error(), "run the undo against the library the run wrote to") {
		t.Fatalf("mismatched undo error = %v (exit %d)", err, ExitCode(err))
	}
	mu.Lock()
	if len(requests) != 0 || items["/users/333/items/"+journalIdentityKey] {
		t.Errorf("mismatched undo contacted or changed the other library: %v", requests)
	}
	mu.Unlock()

	unknown := testConfigFile(t, server.URL+"/users/0")
	_, _, err = runJournalIdentityCommand(t, "--config", unknown, "journal", "undo", personalRun, "--yes", "--json")
	if ExitCode(err) != 9 || !strings.Contains(err.Error(), "cannot resolve the current write target") {
		t.Fatalf("unresolved undo error = %v (exit %d)", err, ExitCode(err))
	}
	out, _, err := runJournalIdentityCommand(t, "--config", configA, "--group", "222", "journal", "undo", personalRun, "--agent", "--yes")
	var fault map[string]any
	if ExitCode(err) != 2 || json.Unmarshal([]byte(out), &fault) != nil || len(fault) != 3 ||
		fault["kind"] != "usage" || fault["code"] != float64(2) ||
		!strings.Contains(fmt.Sprint(fault["message"]), "users/111") || !strings.Contains(fmt.Sprint(fault["message"]), "groups/222") {
		t.Fatalf("group mismatch: stdout=%s err=%v", out, err)
	}
	out, _, err = runJournalIdentityCommand(t, "--config", configA, "journal", "undo", personalRun, "--yes", "--dry-run", "--json")
	var preview mutation.Envelope
	if err != nil || json.Unmarshal([]byte(out), &preview) != nil || preview.Mode != "preview" || len(preview.Plan.Operations) != 1 {
		t.Fatalf("identified dry run: stdout=%s err=%v", out, err)
	}
	dir, err := journalDirFor("")
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := mutation.ListEntries(dir); err != nil || len(entries) != 1 || entries[0].RunID != personalRun {
		t.Fatalf("preview changed the journal: %+v, %v", entries, err)
	}
	out, stderr, err := runJournalIdentityCommand(t, "--config", configA, "journal", "undo", personalRun, "--yes", "--json")
	if err != nil || strings.Contains(stderr, "warning:") {
		t.Fatalf("matching undo failed or warned: %v\n%s\n%s", err, out, stderr)
	}
	mu.Lock()
	parentPath := "/users/111/items/" + journalIdentityKey
	want := []string{"GET " + parentPath, "GET " + parentPath + "/children", "GET " + parentPath, "GET " + parentPath + "/children", "PATCH " + parentPath}
	if !slices.Equal(requests, want) || !items["/users/111/items/"+journalIdentityKey] {
		t.Errorf("matching undo requests = %v; want %v and the created item trashed", requests, want)
	}
	mu.Unlock()

	groupBase := testConfigFile(t, server.URL+"/groups/222")
	env, err := runMutationCLI(t, "", "--config", groupBase, "items", "create", "--items", `{"itemType":"book","title":"Group copy"}`, "--yes", "--json")
	if err != nil {
		t.Fatal(err)
	}
	groupRun := journalIdentityRunID(t, env)
	assertJournalIdentityRecords(t, "222", groupRun, "group:222", "groups/222")
	if entries, err := mutation.ListEntries(dir); err != nil || len(entries) != 2 {
		t.Fatalf("a run of the base URL's group entered the personal journal: %+v, %v", entries, err)
	}
	if _, _, err := runJournalIdentityCommand(t, "--config", groupBase, "journal", "undo", groupRun, "--yes", "--json"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runJournalIdentityCommand(t, "--config", configA, "--group", "222", "journal", "undo", groupRun, "--yes", "--json"); ExitCode(err) != 9 || !strings.Contains(err.Error(), "already has recorded undo") {
		t.Fatalf("replay across scopes = %v; want already-undone refusal", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want = append(want, "POST /groups/222/items", "GET /groups/222/items/"+journalIdentityKey, "GET /groups/222/items/"+journalIdentityKey+"/children", "PATCH /groups/222/items/"+journalIdentityKey)
	if !slices.Equal(requests, want) {
		t.Errorf("unexpected preview or replay traffic: got %v, want %v", requests, want)
	}
}

func TestJournalIdentityRecordsHybridWebAccount(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch r.Method + " " + r.URL.Path {
		case "GET /keys/current":
			_, _ = w.Write([]byte(`{"userID":111,"access":{"user":{"library":true,"notes":true,"write":true}}}`))
		case "POST /users/111/items":
			_, _ = fmt.Fprintf(w, `{"success":{"0":%q},"successful":{},"unchanged":{},"failed":{}}`, journalIdentityKey)
		case "GET /users/111/items/" + journalIdentityKey:
			_, _ = w.Write([]byte(`{"version":7,"data":{"itemType":"book"}}`))
		case "GET /users/111/items/" + journalIdentityKey + "/children":
			w.Header().Set("Total-Results", "0")
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Errorf("unexpected hybrid route: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	oldBase := zoteroWebAPIBase
	zoteroWebAPIBase = server.URL
	t.Cleanup(func() { zoteroWebAPIBase = oldBase })
	oldAllowPrivate := allowPrivateOutboundForTests.Swap(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivate) })
	setMutationCLIEndpoint(t, "")
	t.Setenv("ZOTERO_USER_ID", "")
	installJournalIdentityRecorders(t)
	configPath := testConfigFile(t, "http://127.0.0.1:23119/api/users/0")
	env, err := runMutationCLI(t, "", "--config", configPath, "items", "create", "--via", "web", "--items", `{"itemType":"book","title":"Example"}`, "--yes", "--json")
	if err != nil {
		t.Fatal(err)
	}
	runID := journalIdentityRunID(t, env)
	assertJournalIdentityRecords(t, "", runID, "user", "users/111")
	if _, _, err := runJournalIdentityCommand(t, "--config", configPath, "journal", "undo", runID, "--json"); err != nil {
		t.Fatalf("matching hybrid preview: %v", err)
	}
	t.Setenv("ZOTERO_USER_ID", "333")
	if _, _, err := runJournalIdentityCommand(t, "--config", configPath, "journal", "undo", runID, "--yes", "--json"); ExitCode(err) != 2 {
		t.Fatalf("mismatched hybrid undo: %v (exit %d)", err, ExitCode(err))
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(requests, []string{"GET /keys/current", "POST /users/111/items", "GET /keys/current", "GET /users/111/items/" + journalIdentityKey, "GET /users/111/items/" + journalIdentityKey + "/children"}) {
		t.Errorf("hybrid requests = %v", requests)
	}
}

func TestJournalIdentityConnectorDoesNotInheritTheWebAccount(t *testing.T) {
	for _, tc := range []struct{ name, key, override string }{
		{name: "keyless", override: "333"},
		{name: "unbound override", key: "connector-key", override: "333"},
		{name: "key-bound ID", key: "connector-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setMutationCLIEndpoint(t, "")
			isolateItemsCreateConnectorEnv(t)
			t.Setenv("ZOTERO_USER_ID", tc.override)
			installJournalIdentityRecorders(t)
			fixture := newItemsCreateConnectorFixture(t, []itemsCreateFixtureItem{{key: journalIdentityKey, title: "Connected"}}, 0)
			configPath := filepath.Join(t.TempDir(), "config.toml")
			cfg := config.Config{ZoteroApiKey: tc.key}
			body := fmt.Sprintf("base_url = %q\napi_key = %q\nuser_id = %q\nuser_id_key_fingerprint = %q\n", "http://127.0.0.1:23119/api/users/0", tc.key, "111", cfg.APIKeyFingerprint())
			if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			env, err := runMutationCLI(t, "", "--config", configPath, "items", "create", "--via", "connector", "--items", `{"itemType":"journalArticle","title":"Connected"}`, "--yes", "--json")
			if err != nil || fixture.saveItems != 1 {
				t.Fatalf("connector create: %v, %d saveItems requests", err, fixture.saveItems)
			}
			runID := journalIdentityRunID(t, env)
			assertJournalIdentityRecords(t, "", runID, "user", "")
			dir, err := journalDirFor("")
			if err != nil {
				t.Fatal(err)
			}
			entry, err := mutation.ReadEntry(dir, runID)
			if err != nil || len(entry.Ops) != 1 || !entry.Ops[0].Connector || entry.StartedAt == nil {
				t.Fatalf("connector provenance for child ownership: %+v, %v", entry, err)
			}
		})
	}
}
