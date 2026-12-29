// Copyright 2026 OrgMentem and contributors. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/cliutil"
)

// verify OS dispatch stays pure and stable.
func TestLaunchCommand(t *testing.T) {
	uri := "zotero://select/library"
	tests := []struct {
		goos string
		name string
		args []string
	}{
		{goos: "darwin", name: "open", args: []string{uri}},
		{goos: "linux", name: "xdg-open", args: []string{uri}},
		{goos: "windows", name: "rundll32", args: []string{"url.dll,FileProtocolHandler", uri}},
	}

	for _, tt := range tests {
		t.Run(tt.goos, func(t *testing.T) {
			name, args := launchCommand(tt.goos, uri)
			if name != tt.name {
				t.Fatalf("name = %q, want %q", name, tt.name)
			}
			if !reflect.DeepEqual(args, tt.args) {
				t.Fatalf("args = %#v, want %#v", args, tt.args)
			}
		})
	}
}

// verify-mode launch must not invoke desktop handlers.
func TestLaunchURIVerifyEnv(t *testing.T) {
	t.Setenv(cliutil.VerifyEnvVar, "1")

	if err := launchURI(context.Background(), "zotero://select/library"); err != nil {
		t.Fatalf("launchURI returned error under verify env: %v", err)
	}
}

// TestLocalAPIReachableIgnoresTheResponseCache pins the probe to the live
// transport. Get reads through the response cache, which serves any GET younger
// than 5 minutes off disk with no network contact, so a probe that had just
// succeeded kept answering "reachable" after Zotero exited: doctor --ensure-live
// and init never offered the --launch remediation, and the live_local_api
// precondition passed for a plane nothing could reach.
func TestLocalAPIReachableIgnoresTheResponseCache(t *testing.T) {
	// A real cache directory, so a cached answer is actually possible.
	t.Setenv("HOME", t.TempDir())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Non-empty: writeCacheAtGeneration deliberately never caches an empty list.
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))

	flags := &rootFlags{configPath: testConfigFile(t, srv.URL+"/users/0")}
	c, err := flags.newClient()
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	if !localAPIReachable(c) {
		t.Fatal("probe reported unreachable while the server was up")
	}

	// The desktop exits. Anything the earlier probe left in the cache is stale.
	srv.Close()
	if localAPIReachable(c) {
		t.Fatal("probe reported reachable after the server stopped; it answered from the response cache")
	}
}

// Reachability is classified by TRANSPORT success, not HTTP status: the Zotero
// local API answers 404 for paths it does not implement, and a desktop that
// answers at all is running. ProbeGet must not narrow that.
func TestLocalAPIReachableTreatsHTTPErrorsAsReachable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "No endpoint found", http.StatusNotFound)
	}))
	defer srv.Close()

	flags := &rootFlags{configPath: testConfigFile(t, srv.URL+"/users/0")}
	c, err := flags.newClient()
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	if !localAPIReachable(c) {
		t.Fatal("a 404 from a running desktop must still count as reachable")
	}
}

func runEnsureLiveTest(t *testing.T, baseURL string, flags *rootFlags, launch bool) (string, error) {
	t.Helper()
	t.Setenv("ZOTIO_DEMO", "")
	t.Setenv("ZOTERO_BASE_URL", "")
	flags.configPath = testConfigFile(t, baseURL)
	cmd := &cobra.Command{Use: "doctor"}
	cmd.SetContext(context.Background())
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := ensureLive(cmd, flags, launch)
	return out.String(), err
}

// ensureLive is the remediation primitive behind `doctor --ensure-live` and the
// live_local_api precondition, so its reachable branch must render on the Cobra
// writer in both shapes doctor can be asked for.
func TestEnsureLiveReportsAReachableDesktop(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	tests := []struct {
		name  string
		flags *rootFlags
	}{
		{name: "text", flags: &rootFlags{}},
		{name: "json", flags: &rootFlags{asJSON: true}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runEnsureLiveTest(t, srv.URL+"/users/0", tt.flags, false)
			if err != nil {
				t.Fatalf("ensureLive against a reachable server: %v", err)
			}
			if !tt.flags.asJSON {
				if want := "Zotero local API: reachable\n"; out != want {
					t.Fatalf("output = %q, want %q", out, want)
				}
				return
			}
			// Assert the decoded status, not the byte layout: printOutputWithFlags
			// owns indentation, and the contract agents read is the field.
			var got struct {
				Status string `json:"status"`
			}
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("JSON output %q: %v", out, err)
			}
			if got.Status != "reachable" {
				t.Fatalf("status = %q, want reachable", got.Status)
			}
		})
	}
}

func TestEnsureLiveInitialProbeUsesCommandContext(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTIO_DEMO", "")
	t.Setenv("ZOTERO_BASE_URL", "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cancel()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	flags := &rootFlags{configPath: testConfigFile(t, srv.URL+"/api/users/0"), asJSON: true}
	cmd := &cobra.Command{Use: "doctor"}
	cmd.SetContext(ctx)
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := ensureLive(cmd, flags, false); !errors.Is(err, context.Canceled) || out.Len() != 0 {
		t.Fatalf("probe = %v with output %q, want cancellation without a verdict", err, out.String())
	}
}

// Without --launch, an unreachable desktop must be a PRECONDITION (exit 9), not a
// generic error: exit 9 is the code that tells a caller the remedy is to start
// Zotero, and the message must name the --launch remediation doctor advertises.
func TestEnsureLiveWithoutLaunchIsAPrecondition(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Cleanup(client.SetRetryBackoffBaseForTest(time.Millisecond))

	// Port zero is not a usable destination, so another test cannot reuse this
	// address and make the probe succeed.
	baseURL := "http://127.0.0.1:0/users/0"

	_, err := runEnsureLiveTest(t, baseURL, &rootFlags{}, false)
	if err == nil {
		t.Fatal("ensureLive against a dead server = nil error, want a precondition error")
	}
	if got := ExitCode(err); got != 9 {
		t.Fatalf("exit code = %d, want 9 (precondition); err=%v", got, err)
	}
	if !strings.Contains(err.Error(), "--launch") {
		t.Fatalf("error = %q, want it to name the --launch remediation", err.Error())
	}
}

// The verify pipeline runs every command for real, so ensureLive --launch must
// return before it ever asks the OS to open zotero://, even though the local API
// is unreachable in that environment.
func TestEnsureLiveUnderVerifyEnvNeverLaunches(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(cliutil.VerifyEnvVar, "1")
	t.Cleanup(client.SetRetryBackoffBaseForTest(time.Millisecond))

	// Port zero is not a usable destination, so another test cannot reuse this
	// address and make the probe succeed.
	baseURL := "http://127.0.0.1:0/users/0"

	var err error
	stdout := captureEnsureLiveStdout(t, func() {
		_, err = runEnsureLiveTest(t, baseURL, &rootFlags{}, true)
	})
	if err != nil {
		t.Fatalf("ensureLive --launch under verify env: %v", err)
	}
	if strings.Contains(stdout, "would open:") {
		t.Fatalf("ensureLive --launch under verify env emitted a launch request: %q", stdout)
	}
}

// --dry-run launches nothing, even with --launch, and must not claim that the
// desktop is reachable.
func TestEnsureLiveDryRunDoesNotLaunch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	oldReadiness := ensureLiveReadiness
	ensureLiveReadiness = 3 * time.Second
	t.Cleanup(func() { ensureLiveReadiness = oldReadiness })
	t.Cleanup(client.SetRetryBackoffBaseForTest(time.Millisecond))

	name, _ := launchCommand(runtime.GOOS, "zotero://select/library")
	dir := t.TempDir()
	marker := dir + "/launched"
	if err := os.WriteFile(dir+"/"+name, []byte("#!/bin/sh\n: > '"+marker+"'\n"), 0o755); err != nil {
		t.Fatalf("write fake launcher: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Port zero is not a usable destination, so the probe always fails.
	baseURL := "http://127.0.0.1:0/users/0"

	out, err := runEnsureLiveTest(t, baseURL, &rootFlags{dryRun: true}, true)
	if err != nil {
		t.Errorf("text dry run returned error: %v", err)
	}
	if want := "would open: zotero://select/library\n"; out != want {
		t.Errorf("text output = %q, want %q", out, want)
	}

	out, err = runEnsureLiveTest(t, baseURL, &rootFlags{dryRun: true, asJSON: true}, true)
	if err != nil {
		t.Errorf("JSON dry run returned error: %v", err)
	}
	var got struct {
		Status   string `json:"status"`
		URI      string `json:"uri"`
		Launched *bool  `json:"launched"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Errorf("JSON output %q: %v", out, err)
	} else if got.Status != "unreachable" || got.URI != "zotero://select/library" || got.Launched == nil || *got.Launched {
		t.Errorf("JSON output = %s, want status unreachable, the library URI and launched false", out)
	}

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("dry run launched the desktop handler (stat err = %v)", err)
	}
}

func captureEnsureLiveStdout(t *testing.T, fn func()) string {
	t.Helper()
	oldStdout := os.Stdout
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		t.Fatalf("open stdout pipe: %v", err)
	}
	os.Stdout = stdoutW
	t.Cleanup(func() {
		os.Stdout = oldStdout
		_ = stdoutR.Close()
		_ = stdoutW.Close()
	})

	fn()
	if err := stdoutW.Close(); err != nil {
		t.Fatalf("close stdout pipe: %v", err)
	}
	os.Stdout = oldStdout
	stdout, err := io.ReadAll(stdoutR)
	if err != nil {
		t.Fatalf("read stdout pipe: %v", err)
	}
	return string(stdout)
}

// A stalled OS URI handler must not hang the launch: the command context
// bounds the child and kills it on cancellation.
func TestLaunchURIHonorsContextCancellation(t *testing.T) {
	name, _ := launchCommand(runtime.GOOS, "zotero://select/library")
	dir := t.TempDir()
	stub := "#!/bin/sh\nsleep 30\n"
	path := dir + "/" + name
	if err := os.WriteFile(path, []byte(stub), 0o755); err != nil {
		t.Fatalf("write fake launcher: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := launchURI(ctx, "zotero://select/library")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("launchURI with stalled handler returned nil, want cancellation error")
	}
	if elapsed > 10*time.Second {
		t.Fatalf("launchURI blocked %v, want prompt cancellation", elapsed)
	}
}

// ensureLive must start its readiness deadline before invoking the launcher
// so a stalled handler cannot hang forever. The command context carries no
// deadline, as in production, so ensureLive's own bound is the only thing
// that can stop the stalled launcher.
func TestEnsureLiveLaunchHonorsReadinessDeadline(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	oldReadiness := ensureLiveReadiness
	ensureLiveReadiness = 300 * time.Millisecond
	t.Cleanup(func() { ensureLiveReadiness = oldReadiness })
	// Make the unreachable-desktop probes fail fast, so elapsed time measures
	// the stalled launcher and nothing else.
	t.Cleanup(client.SetRetryBackoffBaseForTest(time.Millisecond))
	name, _ := launchCommand(runtime.GOOS, "zotero://select/library")
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/"+name, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatalf("write fake launcher: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	baseURL := "http://127.0.0.1:0/users/0"
	flags := &rootFlags{}
	flags.configPath = testConfigFile(t, baseURL)
	cmd := &cobra.Command{Use: "doctor"}
	cmd.SetContext(context.Background())
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	start := time.Now()
	err := ensureLive(cmd, flags, true)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "did not become reachable within") {
		t.Fatalf("ensureLive with stalled launcher = %v, want readiness-deadline precondition error", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("ensureLive blocked %v on a stalled launcher, want return at its readiness deadline", elapsed)
	}
}

// The readiness deadline must bind the HTTP probes, not only the launcher and
// the select loop: a desktop that accepts the connection and then stalls past
// the deadline is a precondition failure, never a late "reachable".
func TestEnsureLiveReadinessProbeHonorsDeadline(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	oldReadiness := ensureLiveReadiness
	// Long enough for a loaded machine to run the launcher and send one probe.
	ensureLiveReadiness = 3 * time.Second
	t.Cleanup(func() { ensureLiveReadiness = oldReadiness })
	t.Cleanup(client.SetRetryBackoffBaseForTest(time.Millisecond))

	dir := t.TempDir()
	marker := dir + "/launched"
	name, _ := launchCommand(runtime.GOOS, "zotero://select/library")
	if err := os.WriteFile(dir+"/"+name, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755); err != nil {
		t.Fatalf("write fake launcher: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Before the launch the desktop is down (connection dropped); after it, the
	// desktop accepts the connection and stalls well past the readiness
	// deadline, then answers.
	const stall = 10 * time.Second
	var stalledCanceled atomic.Bool
	var stalledSince atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := os.Stat(marker); err != nil {
			if conn, _, hijackErr := w.(http.Hijacker).Hijack(); hijackErr == nil {
				_ = conn.Close()
			}
			return
		}
		stalledSince.CompareAndSwap(0, time.Now().UnixNano())
		select {
		case <-r.Context().Done():
			stalledCanceled.Store(true)
		case <-time.After(stall):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()

	// --timeout is longer than the readiness deadline, so only the deadline can
	// cut the stalled probe short.
	flags := &rootFlags{configPath: testConfigFile(t, srv.URL+"/users/0"), timeout: 20 * time.Second}
	out, err := runEnsureLiveTest(t, srv.URL+"/users/0", flags, true)
	if stalledSince.Load() == 0 {
		t.Fatalf("the readiness probe never reached the stalled desktop; err = %v", err)
	}
	elapsed := time.Since(time.Unix(0, stalledSince.Load()))
	if err == nil {
		t.Fatalf("ensureLive reported success after the readiness deadline; output %q", out)
	}
	if !strings.Contains(err.Error(), "did not become reachable") {
		t.Fatalf("err = %v, want the readiness precondition timeout", err)
	}
	if elapsed >= 6*time.Second {
		t.Fatalf("ensureLive returned %v after the probe stalled; it outlived the %v readiness deadline", elapsed, ensureLiveReadiness)
	}
	if !stalledCanceled.Load() {
		// The handler observes the cancellation asynchronously; give it a moment.
		time.Sleep(200 * time.Millisecond)
		if !stalledCanceled.Load() {
			t.Fatal("the in-flight probe was not cancelled")
		}
	}
}
