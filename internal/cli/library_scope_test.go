// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/mutation"
	"zotio/internal/store"
)

func isolateLibraryScope(t *testing.T, baseURL string) string {
	t.Helper()
	isolateAuthHome(t)
	setMutationCLIEndpoint(t, baseURL)
	dataDir := t.TempDir()
	t.Setenv("ZOTERO_DATA_DIR", dataDir)
	setActiveGroupID("")
	return dataDir
}

func seedScopeMirror(t *testing.T, path, kind string, id int) {
	t.Helper()
	db, err := store.OpenWithContext(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	item := fmt.Sprintf(`{"key":"ABCD2345","version":1,"library":{"type":%q,"id":%d},"data":{"key":"ABCD2345","itemType":"book","title":"%s %d"}}`, kind, id, kind, id)
	if err := db.Upsert("items", "ABCD2345", json.RawMessage(item)); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveSyncState("items", "", 1); err != nil {
		t.Fatal(err)
	}
}

func TestBaseURLGroupPrecedence(t *testing.T) {
	const groupBase = "https://api.zotero.org/groups/222"
	for _, tc := range []struct {
		name, envBase, configBase, envGroup, profile string
		args                                         []string
		group, selected, client                      string // selected: the group of a selector
	}{
		{name: "environment", envBase: groupBase, group: "222", client: groupBase},
		{name: "config file", configBase: groupBase, group: "222", client: groupBase},
		{name: "environment base replaces the file's", envBase: "https://api.zotero.org/users/1", configBase: groupBase, client: "https://api.zotero.org/users/1"},
		{name: "desktop base", envBase: "http://localhost:23119/api/groups/222", group: "222", client: "http://localhost:23119/api/groups/222"},
		{name: "trailing slash", envBase: groupBase + "/", group: "222", client: groupBase},
		{name: "proxy path", envBase: "http://127.0.0.1:9/groups/7/api/groups/222", group: "222", client: "http://127.0.0.1:9/groups/7/api/groups/222"},
		{name: "spelling is kept, as for --group", envBase: "https://api.zotero.org/groups/0222", group: "0222", client: "https://api.zotero.org/groups/0222"},
		{name: "flag wins", envBase: groupBase, args: []string{"--group", "333"}, group: "333", selected: "333", client: "https://api.zotero.org/groups/333"},
		{name: "same group by flag", envBase: groupBase, args: []string{"--group", "222"}, group: "222", selected: "222", client: groupBase},
		{name: "ZOTERO_GROUP wins", envBase: groupBase, envGroup: "333", group: "333", selected: "333", client: "https://api.zotero.org/groups/333"},
		{name: "profile wins", envBase: groupBase, profile: "333", group: "333", selected: "333", client: "https://api.zotero.org/groups/333"},
		{name: "empty flag", envBase: groupBase, envGroup: "333", args: []string{"--group="}, group: "222", client: groupBase},
		{name: "escaped slash is no group", envBase: "http://127.0.0.1:9/api/groups%2F222", client: "http://127.0.0.1:9/api/groups%2F222"},
		{name: "personal", envBase: "https://api.zotero.org/users/1", client: "https://api.zotero.org/users/1"},
		{name: "default", client: "http://localhost:23119/api/users/0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := isolateLibraryScope(t, tc.envBase)
			t.Setenv("ZOTERO_GROUP", tc.envGroup)
			if tc.configBase != "" {
				t.Setenv("ZOTERO_CONFIG", testConfigFile(t, tc.configBase))
			}
			if tc.profile != "" {
				if err := saveProfileStore(&profileStore{Profiles: map[string]Profile{"lab": {Name: "lab", Values: map[string]string{"group": tc.profile}}}}); err != nil {
					t.Fatal(err)
				}
				tc.args = append(tc.args, "--profile", "lab")
			}
			flags := &rootFlags{}
			root := newRootCmd(flags)
			root.SilenceErrors, root.SilenceUsage = true, true
			ran := false
			root.AddCommand(&cobra.Command{Use: "probe", RunE: func(*cobra.Command, []string) error {
				ran = true
				db, err := defaultDBPath("zotio")
				if err != nil {
					return err
				}
				journal, err := journalDir()
				if err != nil {
					return err
				}
				wantDB, wantJournal, wantLibrary := "data.db", "journal", "user"
				if tc.group != "" {
					wantDB, wantJournal, wantLibrary = "data-group-"+tc.group+".db", "journal-group-"+tc.group, "group:"+tc.group
				}
				if db != filepath.Join(dataDir, wantDB) || journal != filepath.Join(dataDir, wantJournal) || currentJournalLibrary() != wantLibrary {
					t.Errorf("mirror %s, journal %s, library %s; want %s, %s, %s", db, journal, currentJournalLibrary(), wantDB, wantJournal, wantLibrary)
				}
				c, err := flags.newClient()
				if err != nil {
					return err
				}
				if c.BaseURL != tc.client || flags.group != tc.group || flags.groupFromBase != (tc.group != "" && tc.selected == "") {
					t.Errorf("client %s, group %q, from the base URL %v; want %s, %q, selected %q", c.BaseURL, flags.group, flags.groupFromBase, tc.client, tc.group, tc.selected)
				}
				return nil
			}})
			root.SetArgs(append([]string{"probe"}, tc.args...))
			if err := ExecuteRootInProcess(t.Context(), root); err != nil || !ran {
				t.Fatalf("probe: ran %v, %v", ran, err)
			}
			// The MCP server must choose the same library, --group and --profile aside.
			if len(tc.args) == 0 {
				if library := mustResolveMCPLibrary(t); library.GroupID() != tc.group || filepath.Dir(library.DBPath()) != dataDir {
					t.Errorf("MCP library = %+v, want group %q", library, tc.group)
				}
			}
		})
	}
}

// One command tree can run more than once; a group that only the base URL
// named must not survive a change of that URL.
func TestBaseURLGroupIsResolvedAgainOnReentry(t *testing.T) {
	isolateLibraryScope(t, "https://api.zotero.org/groups/222")
	flags := &rootFlags{}
	root := newRootCmd(flags)
	var groups []string
	root.AddCommand(&cobra.Command{Use: "probe", RunE: func(*cobra.Command, []string) error {
		groups = append(groups, flags.group+"|"+activeGroupIDLocked())
		return nil
	}})
	root.SetArgs([]string{"probe"})
	for _, base := range []string{"https://api.zotero.org/groups/222", "https://api.zotero.org/groups/333", "https://api.zotero.org/users/1"} {
		t.Setenv("ZOTERO_BASE_URL", base)
		if err := ExecuteRootInProcess(t.Context(), root); err != nil {
			t.Fatal(err)
		}
	}
	// A selector on a later run replaces the group of the base URL.
	t.Setenv("ZOTERO_BASE_URL", "https://api.zotero.org/groups/222")
	for _, args := range [][]string{{"probe"}, {"probe", "--group", "333"}} {
		root.SetArgs(args)
		if err := ExecuteRootInProcess(t.Context(), root); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"222|222", "333|333", "|", "222|222", "333|333"}; !slices.Equal(groups, want) {
		t.Fatalf("groups = %q, want %q", groups, want)
	}
}

func TestUnusableBaseURLGroupNeverReadsThePersonalLibrary(t *testing.T) {
	for _, base := range []string{"https://api.zotero.org/groups/team", "https://api.zotero.org/groups/0", "https://api.zotero.org/groups/99999999999999999999999"} {
		t.Run(base, func(t *testing.T) {
			dataDir := isolateLibraryScope(t, base)
			seedScopeMirror(t, filepath.Join(dataDir, "data.db"), "user", 1)
			for _, args := range [][]string{{"library", "stats"}, {"journal", "list"}, {"sync"}} {
				if out, _, err := runJournalIdentityCommand(t, args...); ExitCode(err) != 10 || !strings.Contains(err.Error(), "not a numeric Zotero group ID") {
					t.Errorf("%v: %v (exit %d)\n%s", args, err, ExitCode(err), out)
				}
			}
			if _, err := ResolveMCPLibrary(); ExitCode(err) != 10 {
				t.Errorf("MCP library: %v, want the same refusal", err)
			}
			for _, args := range [][]string{{"version"}, {"profile", "list"}, {"auth", "status"}} {
				if _, _, err := runJournalIdentityCommand(t, args...); err != nil && strings.Contains(err.Error(), "numeric Zotero group ID") {
					t.Errorf("%v needs no library but was refused: %v", args, err)
				}
			}
			out, _, _ := runJournalIdentityCommand(t, "doctor", "--json")
			var report map[string]any
			if err := json.Unmarshal([]byte(out), &report); err != nil {
				t.Fatalf("doctor: %v\n%s", err, out)
			}
			cache, _ := report["cache"].(map[string]any)
			if report["library"] != "unknown" || report["status"] != "error" || cache["db_path"] != nil || !strings.Contains(fmt.Sprint(report["config"]), "numeric Zotero group ID") {
				t.Errorf("doctor = %s", out)
			}
		})
	}
	t.Run("unreadable config", func(t *testing.T) {
		isolateLibraryScope(t, "")
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte("base_url = [\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("ZOTERO_CONFIG", path)
		if _, _, err := runJournalIdentityCommand(t, "journal", "list"); ExitCode(err) != 10 {
			t.Errorf("journal list = %v (exit %d), want 10", err, ExitCode(err))
		}
	})
}

// sync, local reads and doctor use the group's mirror; the personal one, with
// the rows an earlier version put there, stays as it is.
func TestBaseURLGroupSyncReadAndDoctorShareOneMirror(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified-Version", "9")
		w.Header().Set("Total-Results", "0")
		if !strings.HasPrefix(r.URL.Path, "/groups/222/") {
			t.Errorf("request outside the group: %s", r.URL.Path)
		}
		if strings.HasSuffix(r.URL.Path, "/items") {
			w.Header().Set("Total-Results", "1")
			_, _ = io.WriteString(w, `[{"key":"WXYZ2345","version":9,"library":{"type":"group","id":222},"data":{"key":"WXYZ2345","version":9,"itemType":"book","title":"From the group"}}]`)
			return
		}
		_, _ = io.WriteString(w, `[]`)
	}))
	defer srv.Close()
	dataDir := isolateLibraryScope(t, srv.URL+"/groups/222")
	legacy := filepath.Join(dataDir, "data.db")
	seedScopeMirror(t, legacy, "group", 222)
	before, err := os.ReadFile(legacy)
	if err != nil {
		t.Fatal(err)
	}

	out, _, err := runJournalIdentityCommand(t, "doctor", "--json")
	if err != nil || !strings.Contains(out, "sync --group 222") || !strings.Contains(out, "is unchanged but not read for the group") {
		t.Fatalf("doctor does not explain the earlier mirror: %v\n%s", err, out)
	}
	out, stderr, _ := runJournalIdentityCommand(t, "library", "stats", "--json")
	if strings.Contains(out, `"group 222"`) || !strings.Contains(stderr, legacy) || !strings.Contains(stderr, "sync --group 222") {
		t.Fatalf("read before the first group sync: stdout %s\nstderr %s", out, stderr)
	}
	if _, stderr, _ := runJournalIdentityCommand(t, "library", "stats", "--quiet"); strings.Contains(stderr, legacy) {
		t.Errorf("--quiet printed the notice: %s", stderr)
	}

	if out, stderr, err := runJournalIdentityCommand(t, "sync", "--resources", "items"); err != nil {
		t.Fatalf("sync: %v\n%s\n%s", err, out, stderr)
	}
	out, stderr, err = runJournalIdentityCommand(t, "items", "list", "--data-source", "local", "--json")
	if err != nil || !strings.Contains(out, "WXYZ2345") || strings.Contains(out, "ABCD2345") || strings.Contains(stderr, legacy) {
		t.Fatalf("local read = %v\n%s\n%s", err, out, stderr)
	}
	explicit, _, err := runJournalIdentityCommand(t, "items", "list", "--data-source", "local", "--json", "--group", "222")
	if err != nil || explicit != out {
		t.Errorf("--group 222 reads another mirror: %v\n%s", err, explicit)
	}
	out, _, err = runJournalIdentityCommand(t, "doctor", "--json")
	var report struct {
		Library string
		Cache   struct {
			DBPath string `json:"db_path"`
		}
	}
	if err != nil || json.Unmarshal([]byte(out), &report) != nil || report.Library != "group:222" || report.Cache.DBPath != filepath.Join(dataDir, "data-group-222.db") {
		t.Fatalf("doctor = %v\n%s", err, out)
	}
	if after, err := os.ReadFile(legacy); err != nil || !bytes.Equal(before, after) {
		t.Errorf("the earlier mirror changed: %v", err)
	}
}

func TestLegacyGroupMirrorNotice(t *testing.T) {
	dataDir := isolateLibraryScope(t, "")
	legacy := filepath.Join(dataDir, "data.db")
	if got := legacyGroupMirrorNotice("222"); got != "" {
		t.Errorf("no earlier mirror: %s", got)
	}
	seedScopeMirror(t, legacy, "user", 1)
	if got := legacyGroupMirrorNotice("222"); !strings.Contains(got, legacy) || !strings.Contains(got, "zotio sync --group 222") {
		t.Errorf("a personal mirror that may have held the group: %q", got)
	}
	seedScopeMirror(t, filepath.Join(dataDir, "data-group-222.db"), "group", 222)
	if got := legacyGroupMirrorNotice("222"); got != "" {
		t.Errorf("the group has its own mirror: %s", got)
	}
}

// Runs that an earlier version recorded in the personal journal stay listed,
// shown and undoable for the group they wrote to, and for no other library.
func TestBaseURLGroupKeepsEarlierJournalRuns(t *testing.T) {
	var patched []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified-Version", "7")
		switch {
		case r.Method == http.MethodPatch:
			patched = append(patched, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/items/K1"):
			_, _ = io.WriteString(w, `{"key":"K1","version":7,"data":{"key":"K1","version":7,"itemType":"book","tags":[{"tag":"ml"}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	groupBase, personalBase := srv.URL+"/groups/222", srv.URL+"/users/111"
	isolateLibraryScope(t, groupBase)
	installJournalIdentityRecorders(t)

	personalDir, err := journalDirFor("")
	if err != nil {
		t.Fatal(err)
	}
	groupDir, err := journalDirFor("222")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-time.Hour).UTC()
	seed := func(dir, id string, minute int, edit func(*mutation.JournalEntry)) {
		t.Helper()
		entry := journalTestEntry(t, id, "items.tags.add")
		entry.Library = "user"
		entry.Timestamp = start.Add(time.Duration(minute) * time.Minute)
		edit(&entry)
		if err := mutation.WriteEntry(dir, entry); err != nil {
			t.Fatal(err)
		}
	}
	identity := func(id string) func(*mutation.JournalEntry) {
		return func(e *mutation.JournalEntry) { e.LibraryIdentity, e.Ops[0].LibraryIdentity = id, id }
	}
	seed(personalDir, "verified", 1, identity("groups/222"))
	seed(personalDir, "other-group", 2, identity("groups/333"))
	seed(personalDir, "personal", 3, identity("users/111"))
	seed(personalDir, "same-number", 4, identity("users/222"))
	seed(personalDir, "unknown", 5, func(e *mutation.JournalEntry) { e.Library = "" })
	seed(personalDir, "connector", 6, func(e *mutation.JournalEntry) { e.Ops[0].Connector = true })
	seed(personalDir, "undone", 7, func(*mutation.JournalEntry) {})
	seed(personalDir, "undo-of-undone", 8, func(e *mutation.JournalEntry) { e.Undoes = "undone" })
	seed(personalDir, "mixed", 9, func(e *mutation.JournalEntry) {
		e.LibraryIdentityMixed = true
		e.Ops[0].LibraryIdentity = "groups/222"
	})
	seed(personalDir, "half-personal", 10, func(e *mutation.JournalEntry) {
		e.LibraryIdentityMixed = true
		e.Ops[0].LibraryIdentity = "groups/222"
		private := e.Ops[0]
		private.ID, private.Key, private.LibraryIdentity = "o2", "PRIVATE2", "users/111"
		e.Ops = append(e.Ops, private)
		e.Summary = mutation.ResultSummary{Attempted: 2, Applied: 2}
	})
	seed(groupDir, "group-old", 0, func(e *mutation.JournalEntry) { e.Library = "group:222"; identity("groups/222")(e) })
	seed(groupDir, "group-mid", 5, func(e *mutation.JournalEntry) { e.Library = "group:222"; identity("groups/222")(e) })

	personal := false
	list := func(args ...string) ([]string, string) {
		t.Helper()
		out, stderr, err := runJournalIdentityCommand(t, append([]string{"journal", "list", "--json"}, args...)...)
		if err != nil {
			t.Fatalf("list %v: %v\n%s", args, err, stderr)
		}
		var env struct {
			Results []struct {
				RunID string `json:"run_id"`
			}
			Meta struct{ Warnings []string }
		}
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "PRIVATE2") != personal {
			t.Errorf("list %v shows the personal operation of a mixed run: %v, want %v", args, !personal, personal)
		}
		var ids []string
		for _, row := range env.Results {
			ids = append(ids, row.RunID)
		}
		return ids, strings.Join(env.Meta.Warnings, "\n")
	}
	ids, warning := list()
	if want := []string{"half-personal", "mixed", "group-mid", "verified", "group-old"}; !slices.Equal(ids, want) {
		t.Errorf("group list = %v, want %v", ids, want)
	}
	if !strings.Contains(warning, "1 earlier run(s)") || !strings.Contains(warning, ": unknown.") || !strings.Contains(warning, "journal show <run-id>") {
		t.Errorf("warning = %q, want only the run without a library", warning)
	}
	t.Setenv("ZOTERO_BASE_URL", personalBase)
	if ids, warning := list("--group", "222"); !slices.Equal(ids, []string{"half-personal", "mixed", "group-mid", "verified", "group-old"}) || warning != "" {
		t.Errorf("--group on a personal base: %v, %q", ids, warning)
	}
	personal = true
	if ids, warning := list(); len(ids) != 10 || warning != "" {
		t.Errorf("personal list = %v, %q; want the whole personal journal", ids, warning)
	}

	// The advice for a run without a library works: a personal base shows it.
	t.Setenv("ZOTERO_BASE_URL", "http://localhost:23119/api/users/0")
	if _, _, err := runJournalIdentityCommand(t, "journal", "show", "unknown"); err != nil {
		t.Errorf("personal show of the unknown run: %v", err)
	}

	t.Setenv("ZOTERO_BASE_URL", groupBase)
	for _, id := range []string{"verified", "mixed", "group-old"} {
		if _, _, err := runJournalIdentityCommand(t, "journal", "show", id); err != nil {
			t.Errorf("show %s: %v", id, err)
		}
	}
	out, _, err := runJournalIdentityCommand(t, "journal", "show", "half-personal", "--json")
	if err != nil || strings.Contains(out, "PRIVATE2") || !strings.Contains(out, `"applied": 1`) && !strings.Contains(out, `"applied":1`) {
		t.Errorf("show of a mixed run = %v\n%s; want only the group's operation", err, out)
	}
	if _, _, err := runJournalIdentityCommand(t, "journal", "undo", "half-personal", "--yes"); ExitCode(err) != 9 || !strings.Contains(err.Error(), "1 operation(s) wrote to a library other than groups/222") || strings.Contains(err.Error(), "o2") {
		t.Errorf("undo of a mixed run = %v (exit %d), want a refusal without the personal operation", err, ExitCode(err))
	}
	// The current base URL does not prove where an earlier run wrote.
	for _, args := range [][]string{
		{"journal", "show", "unknown"}, {"journal", "undo", "unknown"}, {"journal", "undo", "unknown", "--yes"},
		{"journal", "undo", "unknown", "--yes", "--group", "222"},
	} {
		if _, _, err := runJournalIdentityCommand(t, args...); ExitCode(err) != 2 || !strings.Contains(err.Error(), "records no library") || !strings.Contains(err.Error(), "journal show unknown") {
			t.Errorf("%v = %v (exit %d), want a refusal with advice", args, err, ExitCode(err))
		}
	}
	for _, id := range []string{"personal", "other-group", "same-number", "connector"} {
		if _, _, err := runJournalIdentityCommand(t, "journal", "show", id); ExitCode(err) != 3 {
			t.Errorf("show %s = %v (exit %d), want 3", id, err, ExitCode(err))
		}
		if _, _, err := runJournalIdentityCommand(t, "journal", "undo", id, "--yes"); err == nil || !strings.Contains(err.Error(), "library mismatch") {
			t.Errorf("undo %s = %v, want a library mismatch", id, err)
		}
	}
	if len(patched) != 0 {
		t.Fatalf("a refused undo wrote: %v", patched)
	}
	for _, id := range []string{"verified", "mixed", "group-old"} {
		_, stderr, err := runJournalIdentityCommand(t, "journal", "undo", id, "--yes")
		if err != nil {
			t.Errorf("undo %s: %v\n%s", id, err, stderr)
		}
		if _, _, err := runJournalIdentityCommand(t, "journal", "undo", id, "--yes", "--group", "222"); ExitCode(err) != 9 {
			t.Errorf("second undo of %s = %v (exit %d), want 9", id, err, ExitCode(err))
		}
	}
	if want := slices.Repeat([]string{"/groups/222/items/K1"}, 3); !slices.Equal(patched, want) {
		t.Errorf("undo writes = %v, want %v", patched, want)
	}
	// The new undo runs are the group's, and stay out of the personal journal.
	for dir, want := range map[string]int{personalDir: 1, groupDir: 3} {
		entries, err := mutation.ListEntries(dir)
		undos := 0
		for _, entry := range entries {
			if entry.Undoes != "" {
				undos++
			}
		}
		if err != nil || undos != want {
			t.Errorf("%s holds %d undo runs (%v), want %d", dir, undos, err, want)
		}
	}
}

// A refused operation of the other library is not in the group's report.
func TestGroupUndoReportsOnlyItsOwnRefusals(t *testing.T) {
	isolateLibraryScope(t, "http://127.0.0.1:1/groups/222")
	dir, err := journalDirFor("")
	if err != nil {
		t.Fatal(err)
	}
	entry := journalTestEntry(t, "run", "items.fix")
	entry.LibraryIdentityMixed = true
	entry.Ops[0].LibraryIdentity = "groups/222"
	for id, library := range map[string]string{"GROUPOWN": "groups/222", "PRIVATE2": "users/111"} {
		entry.Ops = append(entry.Ops, mutation.JournalOp{ID: id, Key: id, Kind: "item_delete", Status: "applied", LibraryIdentity: library,
			Changes: []mutation.Change{{Field: "item", Remove: id}}})
	}
	if err := mutation.WriteEntry(dir, entry); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runJournalIdentityCommand(t, "journal", "undo", "run", "--json")
	if strings.Contains(out+stderr, "PRIVATE2") || !strings.Contains(out, "GROUPOWN") {
		t.Errorf("undo preview = %v\n%s\n%s; want only the group's refusal", err, out, stderr)
	}
}

func TestGroupUndoSeesAnUndoUnderAnotherSpelling(t *testing.T) {
	for _, tc := range []struct{ undone, group string }{{"222", "0222"}, {"0222", "222"}} {
		isolateLibraryScope(t, "http://127.0.0.1:1/groups/"+tc.group)
		for group, edit := range map[string]func(*mutation.JournalEntry){
			"":        func(e *mutation.JournalEntry) { e.RunID = "run" },
			tc.undone: func(e *mutation.JournalEntry) { e.RunID, e.Undoes = "earlier-undo", "run" },
		} {
			dir, err := journalDirFor(group)
			if err != nil {
				t.Fatal(err)
			}
			entry := journalTestEntry(t, "", "items.tags.add")
			entry.LibraryIdentity = "groups/222"
			edit(&entry)
			if err := mutation.WriteEntry(dir, entry); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := runJournalIdentityCommand(t, "journal", "undo", "run", "--yes"); ExitCode(err) != 9 || !strings.Contains(err.Error(), "earlier-undo") {
			t.Errorf("undo as %s after one as %s = %v (exit %d), want 9 naming the earlier undo", tc.group, tc.undone, err, ExitCode(err))
		}
		// The refusal says to inspect that undo, so show must find it.
		if out, _, err := runJournalIdentityCommand(t, "journal", "show", "earlier-undo", "--json"); err != nil || !strings.Contains(out, "earlier-undo") {
			t.Errorf("show of the earlier undo as %s = %v\n%s", tc.group, err, out)
		}
		if _, _, err := runJournalIdentityCommand(t, "journal", "show", "absent"); ExitCode(err) != 3 {
			t.Errorf("show of an absent run as %s = %v (exit %d), want 3", tc.group, err, ExitCode(err))
		}
	}
}

// An earlier version recorded the undo of a group's run beside that run.
func TestGroupUndoSeesAnUndoInThePersonalJournal(t *testing.T) {
	isolateLibraryScope(t, "http://127.0.0.1:1/groups/222")
	dir, err := journalDirFor("")
	if err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(*mutation.JournalEntry){
		func(e *mutation.JournalEntry) { e.RunID = "run" },
		func(e *mutation.JournalEntry) { e.RunID, e.Undoes = "earlier-undo", "run" },
	} {
		entry := journalTestEntry(t, "", "items.tags.add")
		entry.LibraryIdentity = "groups/222"
		edit(&entry)
		if err := mutation.WriteEntry(dir, entry); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := runJournalIdentityCommand(t, "journal", "undo", "run", "--yes"); ExitCode(err) != 9 || !strings.Contains(err.Error(), "earlier-undo") {
		t.Errorf("undo = %v (exit %d), want 9 naming the earlier undo", err, ExitCode(err))
	}
}

func TestGroupJournalListReportsAnIncompletePersonalJournal(t *testing.T) {
	isolateLibraryScope(t, "https://api.zotero.org/groups/222")
	dir, err := journalDirFor("")
	if err != nil {
		t.Fatal(err)
	}
	entry := journalTestEntry(t, "verified", "items.tags.add")
	entry.LibraryIdentity = "groups/222"
	if err := mutation.WriteEntry(dir, entry); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, mutation.JournalFileName), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"run_id":`)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if out, _, err := runJournalIdentityCommand(t, "journal", "list", "--json"); ExitCode(err) != 13 || !strings.Contains(out, "verified") {
		t.Errorf("list = %v (exit %d), want 13 with the readable run\n%s", err, ExitCode(err), out)
	}
}

// A step's own --config names its library. The group of the run's base URL is
// no selector, so it must not redirect that step.
func TestWorkflowStepConfigIsNotOverriddenByTheBaseURLGroup(t *testing.T) {
	isolateLibraryScope(t, "")
	groupConfig, personalConfig := testConfigFile(t, "https://api.zotero.org/groups/222"), testConfigFile(t, "https://api.zotero.org/users/111")
	path := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
		{Name: "inherits", Args: []string{"journal", "list", "--json"}},
		{Name: "own", Args: []string{"journal", "list", "--json", "--config", personalConfig}},
	}})
	for group, id := range map[string]string{"": "run-personal", "222": "run-group"} {
		dir, err := journalDirFor(group)
		if err != nil {
			t.Fatal(err)
		}
		if err := mutation.WriteEntry(dir, journalTestEntry(t, id, "items.tags.add")); err != nil {
			t.Fatal(err)
		}
	}
	out, stderr, err := runJournalIdentityCommand(t, "workflow", "run", path, "--config", groupConfig, "--json")
	var report workflowRunReport
	if err != nil || json.Unmarshal([]byte(out), &report) != nil || len(report.Steps) != 2 {
		t.Fatalf("workflow: %v\n%s\n%s", err, out, stderr)
	}
	if got := report.Steps[0].Output; !strings.Contains(got, "run-group") {
		t.Errorf("inheriting step read another library: %s", got)
	}
	if got := report.Steps[1].Output; !strings.Contains(got, "run-personal") || strings.Contains(got, "run-group") {
		t.Errorf("step with its own --config read the run's group: %s", got)
	}
}

// scopeFeed serves one group with one item, for sync and tail.
func scopeFeed(t *testing.T, group string, requests *[]string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests != nil {
			*requests = append(*requests, r.URL.Path)
		}
		w.Header().Set("Last-Modified-Version", "5")
		switch r.URL.Path {
		case "/groups/" + group + "/items":
			w.Header().Set("Total-Results", "1")
			_, _ = io.WriteString(w, `[{"key":"WXYZ2345","version":5,"data":{"key":"WXYZ2345","version":5,"itemType":"book","title":"New"}}]`)
		case "/groups/" + group + "/deleted":
			_, _ = io.WriteString(w, `{"items":[],"collections":[],"searches":[],"tags":[],"settings":[]}`)
		default:
			w.Header().Set("Total-Results", "0")
			_, _ = io.WriteString(w, `[]`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

var failingScopeStep = workflowRunStepSpec{Name: "fails", Args: []string{"library", "helth"}}

// However the group was chosen, one interrupted run has one checkpoint, so a
// second start cannot repeat its writes.
func TestWorkflowCheckpointIsSharedByBaseURLAndFlag(t *testing.T) {
	for _, source := range []string{"workflow run", "watch", "tail"} {
		for _, selector := range [][]string{nil, {"--group", "222"}} {
			t.Run(fmt.Sprintf("%s %v", source, selector), func(t *testing.T) {
				isolateLibraryScope(t, "")
				t.Setenv("ZOTERO_BASE_URL", scopeFeed(t, "222", nil)+"/groups/222")
				spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{failingScopeStep}})
				args := map[string][]string{
					"workflow run": {"workflow", "run", spec, "--yes"},
					"watch":        {"watch", "items", "--once", "--workflow", spec, "--yes"},
					"tail":         {"tail", "items", "--follow=false", "--workflow", spec, "--yes"},
				}[source]
				_, stderr, err := runJournalIdentityCommand(t, append(args, selector...)...)
				if err == nil {
					t.Fatalf("the failing workflow did not run: %s", stderr)
				}
				checkpoint, readErr := readWorkflowRunCheckpoint(spec + ".group-222.checkpoint.json")
				if readErr != nil {
					t.Fatalf("%v; run error %v; %s", readErr, err, stderr)
				}
				if checkpoint.Group != "222" || checkpoint.Library != "groups/222" || checkpoint.GroupFromBase != (selector == nil) {
					t.Errorf("checkpoint = %+v", checkpoint)
				}
				for _, other := range [][]string{nil, {"--group", "222"}} {
					if _, _, err := runJournalIdentityCommand(t, append([]string{"workflow", "run", spec, "--yes"}, other...)...); err == nil || !strings.Contains(err.Error(), "--resume") {
						t.Errorf("second start with %v = %v, want a refusal", other, err)
					}
				}
			})
		}
	}
}

// Earlier versions kept the checkpoint of a base URL's group in the personal
// file. Both ways to name the group resume that run without repeating a step.
func TestWorkflowResumesAnEarlierBaseURLGroupCheckpoint(t *testing.T) {
	for _, selector := range [][]string{nil, {"--group", "222"}} {
		t.Run(fmt.Sprint(selector), func(t *testing.T) {
			isolateLibraryScope(t, "https://api.zotero.org/groups/222")
			if err := saveProfileStore(&profileStore{Profiles: map[string]Profile{"plain": {Name: "plain", Values: map[string]string{"compact": "true"}}}}); err != nil {
				t.Fatal(err)
			}
			spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{
				{Name: "ran", Args: []string{"library", "helth", "--profile", "plain"}},
				{Name: "left", Args: []string{"version"}},
			}})
			raw, err := os.ReadFile(spec)
			if err != nil {
				t.Fatal(err)
			}
			if err := writeWorkflowRunCheckpoint(workflowRunCheckpointPath(spec), workflowRunCheckpoint{
				SchemaVersion: 6, RunID: "earlier", SpecSHA256: workflowRunSpecSHA256(raw), Library: "groups/222",
				Completed: []workflowRunCheckpointStep{{Index: 1, Name: "ran", Status: "ok", Target: &workflowRunStepTarget{Library: "groups/222", Profile: "plain"}}},
			}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := runJournalIdentityCommand(t, append([]string{"workflow", "run", spec, "--yes"}, selector...)...); err == nil || !strings.Contains(err.Error(), "--resume") {
				t.Fatalf("a new start beside the earlier run = %v, want a refusal", err)
			}
			out, _, err := runJournalIdentityCommand(t, append([]string{"workflow", "run", spec, "--yes", "--resume", "--json"}, selector...)...)
			if err != nil || !strings.Contains(out, "earlier") {
				t.Fatalf("resume = %v\n%s", err, out)
			}
		})
	}
}

// Before version 7 a checkpoint without group and library can be a group's. It
// stops every run of a group, however the group is spelled now. A version 7
// checkpoint is a personal run's, and stops none.
func TestWorkflowUnidentifiedCheckpointAndGroups(t *testing.T) {
	const host = "https://api.zotero.org"
	for _, tc := range []struct {
		name, base string
		args       []string
		version    int
		refused    bool
	}{
		{"version 4", host + "/groups/222", nil, 4, true},
		{"version 5", host + "/groups/222", nil, 5, true},
		{"version 6, left by a padded URL", host + "/groups/222", nil, 6, true},
		{"version 6, padded URL", host + "/groups/0222", nil, 6, true},
		{"version 6, flag on a personal base", "http://localhost:23119/api/users/0", []string{"--group", "222"}, 6, true},
		{"version 7", host + "/groups/222", nil, 7, false},
		{"version 7, padded URL", host + "/groups/0222", nil, 7, false},
		{"version 7, flag on a personal base", "http://localhost:23119/api/users/0", []string{"--group", "222"}, 7, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateLibraryScope(t, tc.base)
			spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
			raw, err := os.ReadFile(spec)
			if err != nil {
				t.Fatal(err)
			}
			shared := workflowRunCheckpointPath(spec)
			if err := writeWorkflowRunCheckpoint(shared, workflowRunCheckpoint{SchemaVersion: tc.version, RunID: "earlier", SpecSHA256: workflowRunSpecSHA256(raw)}); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(shared)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = runJournalIdentityCommand(t, append([]string{"workflow", "run", spec, "--yes"}, tc.args...)...)
			if tc.refused != (ExitCode(err) == 9 && strings.Contains(err.Error(), shared)) || (!tc.refused && err != nil) {
				t.Errorf("run = %v, want refused %v", err, tc.refused)
			}
			if after, err := os.ReadFile(shared); err != nil || !bytes.Equal(before, after) {
				t.Errorf("the shared checkpoint changed: %v", err)
			}
		})
	}
}

// A personal run of the previous schema still resumes; a newer one is refused.
func TestWorkflowCheckpointSchemaCompatibility(t *testing.T) {
	for version, ok := range map[int]bool{4: true, 5: true, 6: true, workflowRunCheckpointSchemaVersion: true, workflowRunCheckpointSchemaVersion + 1: false} {
		isolateLibraryScope(t, "https://api.zotero.org/users/1")
		spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"library", "helth"}}, {Args: []string{"version"}}}})
		raw, err := os.ReadFile(spec)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeWorkflowRunCheckpoint(workflowRunCheckpointPath(spec), workflowRunCheckpoint{
			SchemaVersion: version, RunID: "earlier", SpecSHA256: workflowRunSpecSHA256(raw),
			Completed: []workflowRunCheckpointStep{{Index: 1, Status: "ok"}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := runJournalIdentityCommand(t, "workflow", "run", spec, "--yes", "--resume"); (err == nil) != ok {
			t.Errorf("resume of version %d = %v, want success %v", version, err, ok)
		}
	}
	// A run that only an older version can have started gets the version that
	// makes such a zotio refuse it, once it records how its group was chosen.
	path := filepath.Join(t.TempDir(), "checkpoint.json")
	if err := writeWorkflowRunCheckpoint(path, workflowRunCheckpoint{SchemaVersion: 6, RunID: "earlier", Library: "groups/222"}); err != nil {
		t.Fatal(err)
	}
	if checkpoint, err := readWorkflowRunCheckpoint(path); err != nil || checkpoint.SchemaVersion != workflowRunCheckpointSchemaVersion || !checkpoint.GroupFromBase || checkpoint.Group != "222" {
		t.Errorf("checkpoint = %+v, %v", checkpoint, err)
	}
}

// The steps of a run stay with its group when the base URL changes meanwhile.
func TestWorkflowStepsArePinnedToTheBaseURLGroup(t *testing.T) {
	isolateLibraryScope(t, "")
	// The configuration changed since the run got its group.
	t.Setenv("ZOTERO_CONFIG", testConfigFile(t, "https://api.zotero.org/users/1"))
	changed := testConfigFile(t, "https://api.zotero.org/groups/333")
	personal := testConfigFile(t, "https://api.zotero.org/users/111")
	for _, tc := range []struct {
		name     string
		fromBase bool
		args     []string
		want     string
	}{
		{"base URL", true, nil, "222"},
		{"selector", false, nil, "222"},
		{"base URL, step config", true, []string{"--config", personal}, ""},
		{"base URL, empty step config", true, []string{"--config="}, ""},
		{"selector, step config", false, []string{"--config", personal}, "222"},
		{"step group", true, []string{"--group", "444"}, "444"},
	} {
		got := "unset"
		newRoot := func() *cobra.Command {
			flags := &rootFlags{}
			root := newRootCmd(flags)
			root.AddCommand(&cobra.Command{Use: "probe", RunE: func(*cobra.Command, []string) error {
				got = flags.group
				return nil
			}})
			return root
		}
		spec := workflowRunSpec{Steps: []workflowRunStepSpec{{Args: append([]string{"probe"}, tc.args...)}}}
		report, err := executeWorkflowRunSpecWithRootFactory(t.Context(), spec, workflowRunExecution{Mode: workflowRunModePreview, Config: changed, Group: "222", GroupFromBase: tc.fromBase}, newRoot)
		if err != nil || !report.OK || got != tc.want {
			t.Errorf("%s: step group %q, want %q (%+v, %v)", tc.name, got, tc.want, report, err)
		}
	}
}

// Only the command's flag definitions tell its --config from another flag's value.
func TestWorkflowStepSetsConfigParsesLikeTheCommand(t *testing.T) {
	isolateLibraryScope(t, "")
	savedNoColor := noColor
	noColor = true
	defer func() { noColor = savedNoColor }()
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"journal", "list", "--config", "a.toml"}, true},
		{[]string{"journal", "list", "--config=a.toml"}, true},
		{[]string{"journal", "list", "--config="}, true},
		{[]string{"journal", "list", "--config", ""}, true},
		{[]string{"--config=a.toml", "journal", "list"}, true},
		{[]string{"journal", "list"}, false},
		{[]string{"collections", "create", "--name", "--config=notes"}, false},
		{[]string{"collections", "create", "--name", "--config=notes", "--config", "a.toml"}, true},
		{[]string{"items", "get", "ABCD2345", "--", "--config=a.toml"}, false},
		{[]string{"journal", "list", "--no-such-flag", "--config=a.toml"}, false},
	} {
		if got := workflowRunStepSetsConfig(RootCmd, tc.args); got != tc.want {
			t.Errorf("%q sets a config: %v, want %v", tc.args, got, tc.want)
		}
	}
	if !noColor {
		t.Error("reading a step's flags changed the options of the run")
	}
}

func TestGroupTailRefusesToLoseEarlierProgress(t *testing.T) {
	var requests []string
	host := scopeFeed(t, "222", &requests)
	source := host + "/groups/222"
	seedCursor := func(t *testing.T, path, source string) {
		t.Helper()
		db, err := store.OpenWithContext(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.SaveLibraryVersion("tail:items", source, 3); err != nil {
			t.Fatal(err)
		}
	}
	tail := func(args ...string) error {
		_, _, err := runJournalIdentityCommand(t, append([]string{"tail", "items", "--follow=false"}, args...)...)
		return err
	}
	t.Run("position", func(t *testing.T) {
		dataDir := isolateLibraryScope(t, source)
		legacy, own := filepath.Join(dataDir, "data.db"), filepath.Join(dataDir, "data-group-222.db")
		seedCursor(t, legacy, source)
		requests = nil
		for _, selector := range [][]string{nil, {"--group", "222"}} {
			if err := tail(selector...); ExitCode(err) != 9 || !strings.Contains(err.Error(), legacy) || !strings.Contains(err.Error(), own) {
				t.Errorf("tail %v = %v (exit %d), want 9 with both choices", selector, err, ExitCode(err))
			}
		}
		if len(requests) != 0 {
			t.Errorf("a refused tail polled: %v", requests)
		}
		if err := tail("--db", legacy); err != nil {
			t.Errorf("continue in the personal mirror: %v", err)
		}
		if err := tail("--db", own); err != nil {
			t.Errorf("start again in the group's mirror: %v", err)
		}
		if err := tail(); err != nil {
			t.Errorf("tail after the choice: %v", err)
		}
	})
	t.Run("group mirror of an earlier schema", func(t *testing.T) {
		dataDir := isolateLibraryScope(t, source)
		legacy, own := filepath.Join(dataDir, "data.db"), filepath.Join(dataDir, "data-group-222.db")
		seedCursor(t, legacy, source)
		seedScopeMirror(t, own, "group", 222)
		db, err := store.OpenWithContext(t.Context(), own)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB().Exec(`PRAGMA user_version = 1`); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if err := tail(); ExitCode(err) != 9 || !strings.Contains(err.Error(), legacy) {
			t.Errorf("tail = %v (exit %d), want 9: the mirror has no position yet", err, ExitCode(err))
		}
		if err := tail("--db", own); err != nil {
			t.Fatalf("start again in the group's mirror: %v", err)
		}
		if err := tail(); err != nil {
			t.Errorf("tail after the choice: %v", err)
		}
	})
	t.Run("unreadable personal mirror", func(t *testing.T) {
		dataDir := isolateLibraryScope(t, source)
		if err := os.WriteFile(filepath.Join(dataDir, "data.db"), []byte("not a database, but long enough to be read as one"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := tail(); ExitCode(err) != 9 || !strings.Contains(err.Error(), "cannot tell") {
			t.Errorf("tail = %v (exit %d), want 9", err, ExitCode(err))
		}
	})
	t.Run("position, with the flag on a personal base", func(t *testing.T) {
		dataDir := isolateLibraryScope(t, host+"/users/1")
		seedCursor(t, filepath.Join(dataDir, "data.db"), source)
		if err := tail("--group", "222"); ExitCode(err) != 9 {
			t.Errorf("tail = %v (exit %d), want 9: the API source is the same", err, ExitCode(err))
		}
	})
	t.Run("position of another library", func(t *testing.T) {
		dataDir := isolateLibraryScope(t, source)
		seedCursor(t, filepath.Join(dataDir, "data.db"), host+"/users/1")
		if err := tail(); err != nil {
			t.Errorf("tail = %v, want no refusal", err)
		}
	})
	t.Run("owed workflow", func(t *testing.T) {
		dataDir := isolateLibraryScope(t, source)
		spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
		legacy := filepath.Join(dataDir, "data.db")
		hook, err := newTailTriggerHook(legacy, spec, nil)
		if err != nil {
			t.Fatal(err)
		}
		pending := hook.pendingPath("items", source)
		if err := saveTailPendingTrigger(pending, tailChangeBatch{Events: []workflowRunTriggerEvent{{Event: "delete", Resource: "items", Key: "GNE22345"}}}); err != nil {
			t.Fatal(err)
		}
		seedCursor(t, filepath.Join(dataDir, "data-group-222.db"), source) // an earlier --group tail
		if err := tail("--workflow", spec); ExitCode(err) != 9 || !strings.Contains(err.Error(), pending) || !strings.Contains(err.Error(), legacy) {
			t.Fatalf("tail = %v (exit %d), want 9 naming the record", err, ExitCode(err))
		}
		if err := tail(); err != nil {
			t.Errorf("tail without the workflow: %v", err)
		}
		if err := tail("--workflow", spec, "--db", legacy, "--yes"); err != nil {
			t.Fatalf("finishing the owed run: %v", err)
		}
		if err := tail("--workflow", spec, "--yes"); err != nil {
			t.Errorf("tail after the owed run: %v", err)
		}
	})
}

func TestGroupWatchRefusesToLoseAnEarlierOwedRun(t *testing.T) {
	host := scopeFeed(t, "222", nil)
	setup := func(t *testing.T, owed watchWorkflowOwed) (spec, marker string, watch func() error) {
		t.Helper()
		isolateLibraryScope(t, host+"/groups/222")
		spec = writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
		marker, err := watchWorkflowOwedPathFor("", spec)
		if err != nil {
			t.Fatal(err)
		}
		if err := saveWatchWorkflowOwed(&cobra.Command{}, &rootFlags{}, marker, owed, false); err != nil {
			t.Fatal(err)
		}
		return spec, marker, func() error {
			_, _, err := runJournalIdentityCommand(t, "watch", "items", "--once", "--workflow", spec, "--workflow-on-change", "--yes")
			return err
		}
	}
	seen := map[string]string{"items": "1"}
	t.Run("nothing owed", func(t *testing.T) {
		if _, _, watch := setup(t, watchWorkflowOwed{Seen: seen}); watch() != nil {
			t.Error("a marker that owes nothing stopped the watch")
		}
	})
	t.Run("unknown library", func(t *testing.T) {
		_, marker, watch := setup(t, watchWorkflowOwed{Upserted: 1, Seen: seen})
		if err := watch(); ExitCode(err) != 9 || !strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), "--group 222") {
			t.Fatalf("watch = %v (exit %d), want 9 with advice", err, ExitCode(err))
		}
		if _, err := os.Stat(marker); err != nil {
			t.Errorf("the marker was moved: %v", err)
		}
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		if err := watch(); err != nil {
			t.Errorf("watch after the advice: %v", err)
		}
		// Later personal changes are not the group's concern.
		if err := saveWatchWorkflowOwed(&cobra.Command{}, &rootFlags{}, marker, watchWorkflowOwed{Upserted: 1, Seen: seen}, false); err != nil {
			t.Fatal(err)
		}
		if err := watch(); err != nil {
			t.Errorf("a later personal marker stopped the group's watch: %v", err)
		}
	})
	for library, refused := range map[string]bool{"groups/222": true, "users/1": false, "groups/333": false} {
		t.Run("interrupted run of "+library, func(t *testing.T) {
			spec, _, watch := setup(t, watchWorkflowOwed{Upserted: 1, RunID: "earlier", Seen: seen})
			raw, err := os.ReadFile(spec)
			if err != nil {
				t.Fatal(err)
			}
			if err := writeWorkflowRunCheckpoint(workflowRunCheckpointPath(spec), workflowRunCheckpoint{
				SchemaVersion: workflowRunCheckpointSchemaVersion, RunID: "earlier", SpecSHA256: workflowRunSpecSHA256(raw), Library: library, OwnerKind: "watch",
			}); err != nil {
				t.Fatal(err)
			}
			if refused {
				// A marker of the group's own mirror does not hide the run.
				own, err := watchWorkflowOwedPathFor("222", spec)
				if err != nil {
					t.Fatal(err)
				}
				if err := saveWatchWorkflowOwed(&cobra.Command{}, &rootFlags{}, own, watchWorkflowOwed{Seen: seen}, false); err != nil {
					t.Fatal(err)
				}
			}
			err = watch()
			if !refused {
				if err != nil {
					t.Errorf("another library's run stopped the watch: %v", err)
				}
				return
			}
			if ExitCode(err) != 9 || !strings.Contains(err.Error(), "--resume") {
				t.Fatalf("watch = %v (exit %d), want 9 with the resume command", err, ExitCode(err))
			}
			if _, _, err := runJournalIdentityCommand(t, "workflow", "run", spec, "--yes", "--group", "222", "--resume"); err != nil {
				t.Fatalf("the advised resume: %v", err)
			}
			if err := watch(); err != nil {
				t.Errorf("watch after the resume: %v", err)
			}
		})
	}
}
