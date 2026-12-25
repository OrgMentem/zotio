// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build !windows

package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	exitRuleArgsEnv = "ZOTIO_TEST_EXIT_RULE_ARGS"
	exitRuleHomeEnv = "ZOTIO_TEST_EXIT_RULE_HOME"
	exitRuleBaseEnv = "ZOTIO_TEST_EXIT_RULE_BASE"
	exitRuleDemoEnv = "ZOTIO_TEST_EXIT_RULE_DEMO"
)

// TestExitRuleProcess is the child of TestInterruptExitsOneCode: zotio's own
// main, in a process that can be signalled. It is skipped as a normal test.
func TestExitRuleProcess(t *testing.T) {
	raw := os.Getenv(exitRuleArgsEnv)
	if raw == "" {
		t.Skip("child process of TestInterruptExitsOneCode")
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatal(err)
	}
	base := os.Getenv(exitRuleBaseEnv)
	for _, provider := range []*string{
		&enrichCrossRefBase, &enrichOpenAlexBase, &importPubMedBase, &importArxivBase, &importOpenLibraryBase, &crossrefRetractionBaseURL,
	} {
		withBase(t, provider, base)
	}
	t.Setenv("HOME", os.Getenv(exitRuleHomeEnv))
	if os.Getenv(exitRuleDemoEnv) != "" {
		t.Setenv(demoEnvVar, "1")
	} else {
		t.Setenv("ZOTERO_BASE_URL", base+"/users/1")
		t.Setenv("ZOTERO_API_KEY", "synthetic-key-for-tests")
	}
	os.Args = append([]string{"zotio"}, args...)
	err := Execute()
	if err == nil {
		os.Exit(0)
	}
	os.Exit(ReportError(os.Stdout, os.Stderr, err))
}

// One table over the command tree: a signal that arrives while a server holds
// the request open gives the same exit code everywhere.
func TestInterruptExitsOneCode(t *testing.T) {
	dir := t.TempDir()
	demoHome := t.TempDir()
	t.Setenv("HOME", demoHome)
	runDemoCmd(t)
	spec := filepath.Join(dir, "wf.json")
	writeExitRuleFile(t, spec, `{"steps":[{"args":["items","list"]}]}`)
	ris := filepath.Join(dir, "one.ris")
	writeExitRuleFile(t, ris, "TY  - BOOK\nTI  - x\nER  - \n")

	type row struct {
		args []string
		demo bool
		sig  syscall.Signal
		want int
	}
	var rows []row
	add := func(demo bool, want int, lines ...string) {
		for _, line := range lines {
			rows = append(rows, row{args: strings.Fields(line), demo: demo, sig: syscall.SIGINT, want: want})
		}
	}
	add(false, exitInterrupted,
		"items list", "items get ABCD2345", "items cite ABCD2345", "items update ABCD2345 --title x --yes",
		"items list --group all --json",
		"export items", "export snapshot --output "+filepath.Join(dir, "snap.jsonl"),
		"schema drift", "collections export ABCD2345", "collections create --name x --yes",
		"import file "+ris+" --yes",
		"sync", "tail items --follow=false", "watch items --once", "workflow run "+spec+" --yes",
		"doctor", "doctor --json", "doctor --fail-on error", "doctor --ensure-live", "capabilities drift")
	add(true, exitInterrupted,
		"import doi 10.1234/abc", "import pmid 31452104", "import arxiv 2101.00001", "import isbn 9780306406157",
		"import url https://doi.org/10.1234/abc",
		"import monitor --query x --since 2020-01-01 --output "+filepath.Join(dir, "m.json"),
		"items retract-check --data-source local",
		"library health --check-retractions --data-source local")
	// A follower that is told to stop did its work.
	add(false, 0, "tail items", "watch items")
	rows = append(rows, row{args: []string{"items", "list"}, sig: syscall.SIGTERM, want: exitInterrupted})

	for _, tc := range rows {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			t.Parallel()
			home := demoHome
			if !tc.demo {
				home = t.TempDir()
			}
			code, stdout, stderr := signalZotio(t, home, tc.demo, tc.sig, tc.args)
			if code != tc.want {
				t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", code, tc.want, stdout, stderr)
			}
			var obj struct {
				Kind string `json:"kind"`
				Code int    `json:"code"`
			}
			if json.Unmarshal([]byte(stdout), &obj) == nil && obj.Kind != "" && (obj.Kind != "interrupted" || obj.Code != exitInterrupted) {
				t.Errorf("JSON error = %s, want kind interrupted and code 130", stdout)
			}
		})
	}
}

func writeExitRuleFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// signalZotio runs zotio against a server that never answers and signals it
// once its first request has arrived.
func signalZotio(t *testing.T, home string, demo bool, sig syscall.Signal, args []string) (code int, stdout, stderr string) {
	t.Helper()
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)

	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestExitRuleProcess$") //nolint:gosec // G204: the test binary itself.
	cmd.Env = append(os.Environ(), exitRuleArgsEnv+"="+string(rawArgs), exitRuleHomeEnv+"="+home, exitRuleBaseEnv+"="+srv.URL)
	if demo {
		cmd.Env = append(cmd.Env, exitRuleDemoEnv+"=1")
	}
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-arrived:
	case <-done:
		t.Fatalf("%v ended before its first request: exit %d\n%s%s", args, cmd.ProcessState.ExitCode(), out.String(), errOut.String())
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("%v never sent a request\n%s", args, errOut.String())
	}
	if err := cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("%v did not stop\n%s", args, errOut.String())
	}
	return cmd.ProcessState.ExitCode(), out.String(), errOut.String()
}
