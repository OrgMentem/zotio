// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zotio/internal/config"
	"zotio/internal/mutation"
	"zotio/internal/store"

	"github.com/spf13/cobra"
)

// A field list for item rows matches nothing in the result of a change. The
// change is made, so its result must print and the exit code must stay 0.
func TestSelectNeverHidesTheResultOfAChange(t *testing.T) {
	isolateAuthHome(t)
	spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"version"}}}})
	for want, args := range map[string][]string{
		`"values"`: {"profile", "save", "brief", "--json", "--select", "key,title"},
		`"run_id"`: {"workflow", "run", spec, "--yes", "--json", "--select", "key,title"},
	} {
		if out, err := executeRootForTest(t, args...); err != nil || !strings.Contains(out, want) {
			t.Errorf("%v = %v, output %s; want success and %s", args, err, out, want)
		}
	}
	out, err := executeRootForTest(t, "workflow", "run", spec, "--yes", "--json", "--select", "ok")
	if err != nil || strings.Contains(out, "steps") {
		t.Errorf("matching --select = %s, %v; want only the field", out, err)
	}
}

func TestExplicitFormatBeatsTheFormatOfAProfile(t *testing.T) {
	for name, tc := range map[string]struct {
		stored    map[string]string
		args      []string
		json, csv bool
	}{
		"csv over stored json":     {stored: map[string]string{"json": "true"}, args: []string{"--csv"}, csv: true},
		"csv over stored agent":    {stored: map[string]string{"agent": "true"}, args: []string{"--csv"}, csv: true},
		"json over stored csv":     {stored: map[string]string{"csv": "true"}, args: []string{"--json"}, json: true},
		"agent over stored csv":    {stored: map[string]string{"csv": "true"}, args: []string{"--agent"}, json: true},
		"stored csv is applied":    {stored: map[string]string{"csv": "true"}, csv: true},
		"disabled agent keeps csv": {stored: map[string]string{"csv": "true"}, args: []string{"--agent=false"}, csv: true},
		"disabled csv keeps json":  {stored: map[string]string{"json": "true"}, args: []string{"--csv=false"}, json: true},
		"disabled csv beats csv":   {stored: map[string]string{"csv": "true"}, args: []string{"--csv=false"}},
		"stored agent sets json":   {stored: map[string]string{"agent": "true"}, json: true},
	} {
		t.Run(name, func(t *testing.T) {
			isolateAuthHome(t)
			if err := saveProfileStore(&profileStore{Profiles: map[string]Profile{"p": {Name: "p", Values: tc.stored}}}); err != nil {
				t.Fatal(err)
			}
			flags := &rootFlags{}
			root := newRootCmd(flags)
			root.SilenceErrors, root.SilenceUsage = true, true
			root.SetOut(&strings.Builder{})
			root.SetErr(&strings.Builder{})
			root.SetArgs(append([]string{"version", "--profile", "p"}, tc.args...))
			if err := root.ExecuteContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			if flags.asJSON != tc.json || flags.csv != tc.csv {
				t.Fatalf("json = %v, csv = %v; want %v, %v", flags.asJSON, flags.csv, tc.json, tc.csv)
			}
		})
	}
}

// `desktop wait --timeout` limits the wait; the stored request timeout must not.
func TestProfileTimeoutStaysTheRequestTimeout(t *testing.T) {
	flags := &rootFlags{}
	root := newRootCmd(flags)
	wait, _, err := root.Find([]string{"desktop", "wait"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ApplyProfileToFlags(wait, &Profile{Name: "p", Values: map[string]string{"timeout": "10s"}}); err != nil {
		t.Fatal(err)
	}
	if got := wait.LocalNonPersistentFlags().Lookup("timeout").Value.String(); got != "0s" || flags.timeout != 10*time.Second {
		t.Fatalf("wait limit = %s, request timeout = %s; want 0s and 10s", got, flags.timeout)
	}
}

// A --group all report that names a failed library is complete.
func TestPartialGroupExportIsDelivered(t *testing.T) {
	target := filepath.Join(t.TempDir(), "notes.json")
	spool, err := newDeliverSpool(DeliverSink{Scheme: "file", Target: target})
	if err != nil {
		t.Fatal(err)
	}
	defer spool.cleanup()
	if _, err := spool.Write([]byte("report")); err != nil {
		t.Fatal(err)
	}
	flags := &rootFlags{deliverSink: DeliverSink{Scheme: "file", Target: target}, deliverSpool: spool, deliverExport: true, groupFanout: true}
	if err := deliverCapturedOutput(degradedErr(os.ErrPermission), t.Context(), flags); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "report" {
		t.Fatalf("delivered = %q, %v; want the report", data, err)
	}
}

// A refused items read copies nothing, so init must not report a finished setup.
func TestInitFailsWhenEveryReadIsRefused(t *testing.T) {
	isolateAuthHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "Forbidden", http.StatusForbidden)
	}))
	defer server.Close()
	t.Setenv("ZOTERO_BASE_URL", server.URL+"/api/users/0")
	t.Setenv("ZOTERO_API_KEY", "test-key")
	out, err := executeRootForTest(t, "init", "--yes", "--json")
	if err == nil || strings.Contains(out, `"synced"`) || !strings.Contains(out, "forbidden") {
		t.Fatalf("init = %v, output %s; want a failed first sync that names the refusal", err, out)
	}
}

func TestImportSnapshotReportSurvivesAnUnmatchedSelect(t *testing.T) {
	var out strings.Builder
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	runErr := degradedErr(os.ErrPermission)
	summary := snapshotImportSummary{Skips: []snapshotImportSkip{{Resource: "items", Key: "ABCD2345", Reason: "conflict"}}}
	err := renderImportSnapshot(cmd, &rootFlags{asJSON: true, selectFields: "title"}, mutation.Envelope{}, summary, runErr)
	if ExitCode(err) != 13 || !strings.Contains(out.String(), "ABCD2345") {
		t.Fatalf("exit %d, output %q; want 13 and the report", ExitCode(err), out.String())
	}
}

// With "Allow other applications" turned off Zotero answers 403 to everything:
// not a reachable API, and nothing that an API key repairs.
func TestDisabledLocalAPIIsNamedAsSuch(t *testing.T) {
	isolateAuthHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "Local API is not enabled", http.StatusForbidden)
	}))
	defer server.Close()
	t.Setenv("ZOTERO_BASE_URL", server.URL+"/api/users/0")
	if out, err := executeRootForTest(t, "doctor", "--ensure-live"); ExitCode(err) != 9 {
		t.Errorf("doctor --ensure-live = %v, %q; want exit 9", err, out)
	}
	_, err := executeRootForTest(t, "items", "list", "--data-source", "live")
	if err == nil || !strings.Contains(err.Error(), "Allow other applications") || strings.Contains(err.Error(), "ZOTERO_API_KEY") {
		t.Errorf("items list = %v; want the Zotero setting, not a key", err)
	}
}

func TestEnsureLiveRefusesAWebBaseURL(t *testing.T) {
	isolateAuthHome(t)
	t.Setenv("ZOTERO_BASE_URL", "https://api.zotero.org/users/1")
	if out, err := executeRootForTest(t, "doctor", "--ensure-live", "--timeout", "1ms"); ExitCode(err) != 9 || !strings.Contains(err.Error(), "Web API") {
		t.Fatalf("doctor --ensure-live = %v, %q; want a refusal that names the Web API", err, out)
	}
}

func TestNotFoundHintStaysInTheLibrary(t *testing.T) {
	flags := &rootFlags{group: "123"}
	if got := notFoundHint("GET /items/ABCD2345 returned HTTP 404", flags); !strings.Contains(got, "123") {
		t.Errorf("hint = %q, want the item list of the group", got)
	}
	if got := notFoundHint("GET /items returned HTTP 404", flags); !strings.Contains(got, "library") || strings.Contains(got, "item does not") {
		t.Errorf("hint = %q, want the missing library", got)
	}
}

func TestDeliverFileExpandsTheHomeDirectory(t *testing.T) {
	isolateAuthHome(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(t.TempDir())
	if out, err := executeRootForTest(t, "which", "citation", "--deliver", "file:~/reports/which.txt"); err != nil {
		t.Fatalf("which = %v, %s", err, out)
	}
	if data, err := os.ReadFile(filepath.Join(home, "reports", "which.txt")); err != nil || len(data) == 0 {
		t.Fatalf("delivered = %q, %v; want the file below the home directory", data, err)
	}
}

func TestSaveProfileStoreKeepsASymlink(t *testing.T) {
	isolateAuthHome(t)
	path, err := profileStorePath()
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "profiles.json")
	if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("creating a symlink: %v", err)
	}
	if err := saveProfileStore(&profileStore{Profiles: map[string]Profile{"linked": {Name: "linked"}}}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(target); err != nil || !strings.Contains(string(data), "linked") {
		t.Fatalf("linked store = %q, %v; want the saved profile", data, err)
	}
}

func TestPrintTableHonorsTheMachineFormats(t *testing.T) {
	long := strings.Repeat("long group name ", 5)
	for want, flags := range map[string]*rootFlags{
		"id,name\n1,\"a, b\"\n2," + long + "\n": {csv: true},
		"id\tname\n1\ta, b\n2\t" + long + "\n":  {plain: true},
	} {
		var out strings.Builder
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		if err := flags.printTable(cmd, []string{"id", "name"}, [][]string{{"1", "a, b"}, {"2", long}}); err != nil || out.String() != want {
			t.Errorf("output = %q, %v; want %q", out.String(), err, want)
		}
	}
}

// A list that starts with a note must still show the title of an article.
func TestCardsShowTheFieldsOfEachItem(t *testing.T) {
	var out strings.Builder
	if err := printAutoCards(&out, []map[string]any{
		{"key": "NOTE2345", "itemType": "note"},
		{"key": "ABCD2345", "itemType": "book", "title": "A Title", "DOI": "10.1/x"},
		{"key": "ONLY2345"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"A Title", "10.1/x", "ONLY2345"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("cards miss %q:\n%s", want, out.String())
		}
	}
}

func TestInitJSONKeepsQuestionsOffStdout(t *testing.T) {
	isolateAuthHome(t)
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0")
	fastRetryBackoff(t)
	var out, errOut strings.Builder
	root := RootCmd()
	root.SilenceErrors, root.SilenceUsage = true, true
	root.SetIn(strings.NewReader(""))
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs([]string{"init", "--json"})
	_ = ExecuteRootInProcess(t.Context(), root)
	if !json.Valid([]byte(out.String())) || !strings.Contains(errOut.String(), "[Y/n]") {
		t.Fatalf("stdout = %q, stderr = %q; want one JSON document and the questions on stderr", out.String(), errOut.String())
	}
}

func TestSetTokenDropsAByteOrderMark(t *testing.T) {
	isolateAuthHome(t)
	root := RootCmd()
	root.SilenceErrors, root.SilenceUsage = true, true
	root.SetIn(strings.NewReader("\ufefftest-token\r\n"))
	root.SetOut(&strings.Builder{})
	root.SetErr(&strings.Builder{})
	root.SetArgs([]string{"auth", "set-token", "--stdin"})
	if err := ExecuteRootInProcess(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load("")
	if err != nil || cfg.ZoteroApiKey != "test-token" {
		t.Fatalf("stored key = %q, %v; want test-token", cfg.ZoteroApiKey, err)
	}
}

func TestDoctorRefusesAGateThatEnsureLiveWouldSkip(t *testing.T) {
	isolateAuthHome(t)
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0")
	if _, err := executeRootForTest(t, "doctor", "--ensure-live", "--fail-on", "stale"); ExitCode(err) != 2 {
		t.Fatalf("doctor = %v, want a usage error", err)
	}
}

// Falling back to the desktop would file the personal library under group 55.
// The test stops at the client: a command that got past it would contact a
// Zotero that runs on this machine.
func TestUnusableBaseURLIsRefused(t *testing.T) {
	isolateAuthHome(t)
	t.Setenv("ZOTERO_API_KEY", "test-key")
	t.Setenv("ZOTERO_BASE_URL", "http://api.zotero.org/users/123")
	flags := &rootFlags{group: "55"}
	_, readErr := flags.newClient()
	_, webErr := flags.newWebReadClient(t.Context())
	for name, err := range map[string]error{"newClient": readErr, "newWebReadClient": webErr} {
		if ExitCode(err) != 10 || !strings.Contains(err.Error(), "base URL") {
			t.Errorf("%s = %v, want a configuration error that names the base URL", name, err)
		}
	}
}

// A webhook receiver cannot tell the first page of an export from the export.
func TestTornExportIsNotPosted(t *testing.T) {
	spool, err := newDeliverSpool(DeliverSink{Scheme: "webhook"})
	if err != nil {
		t.Fatal(err)
	}
	defer spool.cleanup()
	if _, err := spool.Write([]byte("page one\n")); err != nil {
		t.Fatal(err)
	}
	// A delivery attempt fails: the target is a refused address.
	flags := &rootFlags{deliverSink: DeliverSink{Scheme: "webhook", Target: "http://127.0.0.1:1/hook"}, deliverSpool: spool, deliverExport: true}
	if err := deliverCapturedOutput(apiErr(errors.New("page two failed")), t.Context(), flags); err != nil {
		t.Fatalf("torn export was posted: %v", err)
	}
	if err := deliverCapturedOutput(emitPreconditionUnmetWithRemediation(io.Discard, &rootFlags{}, "export", preconditionLiveLocalAPI, "Zotero stopped", nil), t.Context(), flags); err != nil {
		t.Fatalf("export that refused after page one was posted: %v", err)
	}
	flags.deliverExport = false
	if err := deliverCapturedOutput(apiErr(errors.New("failed report")), t.Context(), flags); err == nil {
		t.Fatal("a failed report was not posted, so this test proves nothing")
	}
}

// A key without access to the library still mirrors the schema.
func TestSchemaRowsAreNoSyncedLibrary(t *testing.T) {
	isolateAuthHome(t)
	path, err := defaultDBPath("zotio")
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenWithContext(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := errors.Join(
		db.Upsert("schema", "book", json.RawMessage(`{"itemType":"book"}`)),
		db.SaveSyncState("schema", "", 1),
	); err != nil {
		t.Fatal(err)
	}
	ok, detail, err := checkSyncedStorePrecondition(t.Context(), &rootFlags{}, nil, capabilityEntry{})
	if err != nil || ok {
		t.Fatalf("synced store = %v (%s), %v; want it unmet", ok, detail, err)
	}
	// An empty library has a completed items pass and nothing else.
	if err := db.SaveSyncState("items", "", 0); err != nil {
		t.Fatal(err)
	}
	if ok, detail, err := checkSyncedStorePrecondition(t.Context(), &rootFlags{}, nil, capabilityEntry{}); err != nil || !ok {
		t.Fatalf("empty synced library = %v (%s), %v; want it met", ok, detail, err)
	}
}

func TestProfileSaveCreatesTheAmbientProfile(t *testing.T) {
	isolateAuthHome(t)
	t.Setenv("ZOTERO_PROFILE", "daily")
	if _, err := executeRootForTest(t, "version"); err == nil || !strings.Contains(err.Error(), "ZOTERO_PROFILE") {
		t.Fatalf("version = %v, want an error that names the variable", err)
	}
	if out, err := executeRootForTest(t, "profile", "save", "daily", "--agent"); err != nil {
		t.Fatalf("profile save = %v, %s", err, out)
	}
	if _, err := executeRootForTest(t, "version"); err != nil {
		t.Fatalf("version with the saved profile = %v", err)
	}
}
