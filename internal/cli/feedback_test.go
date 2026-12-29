// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFeedbackListDoesNotCreateStateDirectory(t *testing.T) {
	home := useWriterLockTestHome(t)
	cmd := newFeedbackListCmd(&rootFlags{asJSON: true})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err != nil || strings.TrimSpace(out.String()) != "[]" {
		t.Fatalf("empty feedback list = %q, %v", out.String(), err)
	}
	if _, err := os.Stat(filepath.Join(home, ".zotio")); !os.IsNotExist(err) {
		t.Fatalf("listing feedback created state: %v", err)
	}
}

func TestFeedbackDryRunWithoutEndpointStaysLocal(t *testing.T) {
	useWriterLockTestHome(t)
	t.Setenv("ZOTERO_FEEDBACK_AUTO_SEND", "true")
	t.Setenv("ZOTERO_FEEDBACK_ENDPOINT", "")
	out, _, err := fbRunFeedback(t, "--json", "--dry-run", "hello")
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(out), &result); err != nil || result["would_send"] != false {
		t.Fatalf("dry run without an endpoint = %s, want would_send false", out)
	}
}

func TestFeedbackDiscoveryStopsOnAgentContextCancellation(t *testing.T) {
	useWriterLockTestHome(t)
	t.Setenv("ZOTERO_FEEDBACK_ENDPOINT", "https://feedback.example.test/hook")
	old := publicOutboundIPLookup
	t.Cleanup(func() { publicOutboundIPLookup = old })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	publicOutboundIPLookup = func(context.Context, string) ([]string, error) {
		cancel()
		return []string{"93.184.216.34"}, nil
	}
	root := RootCmd()
	root.SetContext(ctx)
	if buildAgentContext(root).FeedbackEndpointConfigured || ctx.Err() == nil {
		t.Fatal("agent-context did not stop the feedback lookup on cancellation")
	}
}

func TestFeedbackCancellationStopsUpstreamSend(t *testing.T) {
	recv := fbNewFeedbackReceiver(t, http.StatusOK)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := postFeedback(ctx, recv.srv.URL, FeedbackEntry{Text: "do not send"})
	if !errors.Is(err, context.Canceled) || len(recv.received()) != 0 {
		t.Fatalf("cancelled send = %v, received %d requests", err, len(recv.received()))
	}
}

func feedbackTestLedger(t *testing.T) string {
	t.Helper()
	path, err := feedbackFilePath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFeedbackListReportsCorruptJournalLines(t *testing.T) {
	useWriterLockTestHome(t)
	path := feedbackTestLedger(t)
	valid := FeedbackEntry{
		Text:      "useful feedback",
		CLI:       "zotio",
		Version:   "test",
		Timestamp: time.Date(2026, time.July, 20, 0, 0, 0, 0, time.UTC),
	}
	encoded, err := json.Marshal(valid)
	if err != nil {
		t.Fatalf("marshal feedback: %v", err)
	}
	if err := os.WriteFile(path, append(append(encoded, '\n'), []byte(`{"text":`)...), 0o600); err != nil {
		t.Fatalf("write feedback ledger: %v", err)
	}

	cmd := newFeedbackListCmd(&rootFlags{asJSON: true})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	err = cmd.Execute()
	if code := ExitCode(err); code != 13 {
		t.Fatalf("feedback list exit = %d, want 13 (degraded); err = %v", code, err)
	}

	var result feedbackListResult
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode feedback list %q: %v", out.String(), err)
	}
	if len(result.Entries) != 1 || result.Entries[0].Text != valid.Text {
		t.Errorf("entries = %#v, want only valid journal entry", result.Entries)
	}
	if result.SkippedCorruptLines != 1 {
		t.Errorf("skipped_corrupt_lines = %d, want 1", result.SkippedCorruptLines)
	}
	if got := errOut.String(); got != "warning: skipped 1 corrupt feedback journal line(s)\n" {
		t.Errorf("stderr = %q, want corrupt-journal warning", got)
	}
}

// redirectStatusCase is one upstream status for requireRefusedRedirects.
type redirectStatusCase struct {
	name    string
	status  int
	wantErr string
}

// requireRefusedRedirects is the shared harness for outbound POST helpers that
// install http.ErrUseLastResponse so a trusted endpoint cannot redirect a body
// into an internal target. net/http then hands back the 3xx itself; the send
// never happened, so only a 2xx may be reported as success and the redirect
// target must never be requested. post receives the endpoint URL and the test
// server (for TLS transport setup); tls selects an https test server.
func requireRefusedRedirects(t *testing.T, tls bool, hookPath string, cases []redirectStatusCase, post func(t *testing.T, srv *httptest.Server, url string) error) {
	t.Helper()
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			var paths []string
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				if r.URL.Path == hookPath {
					w.Header().Set("Location", "/moved")
					w.WriteHeader(tt.status)
					return
				}
				w.WriteHeader(http.StatusOK)
			})
			var srv *httptest.Server
			if tls {
				srv = httptest.NewTLSServer(handler)
			} else {
				srv = httptest.NewServer(handler)
			}
			t.Cleanup(srv.Close)

			err := post(t, srv, srv.URL+hookPath)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("post(%d) = %v, want success", tt.status, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("post reported %d as sent, want an error naming the status", tt.status)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("post error = %v, want it to contain %q", err, tt.wantErr)
			}
			if len(paths) != 1 || paths[0] != hookPath {
				t.Fatalf("request paths = %v, want the refused redirect not to be followed", paths)
			}
		})
	}
}

// A refused 3xx from the feedback endpoint is a send that never happened and
// must not be reported as delivered.
func TestPostFeedbackStatusHandling(t *testing.T) {
	requireRefusedRedirects(t, true, "/feedback", []redirectStatusCase{
		{name: "moved permanently", status: http.StatusMovedPermanently, wantErr: "feedback endpoint returned 301"},
		{name: "temporary redirect", status: http.StatusTemporaryRedirect, wantErr: "feedback endpoint returned 307"},
		{name: "ok", status: http.StatusOK},
		{name: "no content", status: http.StatusNoContent},
	}, func(t *testing.T, srv *httptest.Server, url string) error {
		// postFeedback requires https and builds its own client, so the
		// test server's certificate has to be trusted through the default
		// transport that externalFetchHTTPClient clones.
		oldTransport := http.DefaultTransport
		http.DefaultTransport = srv.Client().Transport
		t.Cleanup(func() { http.DefaultTransport = oldTransport })
		return postFeedback(t.Context(), url, FeedbackEntry{Text: "hello"})
	})
}

// Truncation must land on a rune boundary: a byte slice through a multi-byte
// rune stores and posts U+FFFD in place of its last character.
func TestFeedbackTruncationKeepsRunesWhole(t *testing.T) {
	// 3-byte runes: 4096 is not a multiple of 3, so byte 4096 falls inside one.
	text := strings.Repeat("語", feedbackMaxTextLen)
	cmd := newFeedbackCmd(&rootFlags{asJSON: true, dryRun: true})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader(text))
	cmd.SetArgs([]string{"--stdin"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("feedback: %v", err)
	}
	var result struct {
		Truncated bool          `json:"truncated"`
		Entry     FeedbackEntry `json:"entry"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	if !result.Truncated {
		t.Fatal("over-long text not reported as truncated")
	}
	if strings.ContainsRune(result.Entry.Text, '\uFFFD') {
		t.Fatalf("truncated text ends in a corrupted rune: %q", result.Entry.Text[len(result.Entry.Text)-6:])
	}
	if want := feedbackMaxTextLen / 3 * 3; len(result.Entry.Text) != want {
		t.Fatalf("truncated text is %d bytes, want %d (the last whole rune within the cap)", len(result.Entry.Text), want)
	}
	if got, kept := truncateFeedbackText(strings.Repeat("a", feedbackMaxTextLen)); kept || len(got) != feedbackMaxTextLen {
		t.Fatalf("text at the cap was changed: truncated=%v len=%d", kept, len(got))
	}
}

func TestAppendFeedbackQuarantinesTornTail(t *testing.T) {
	useWriterLockTestHome(t)
	path := feedbackTestLedger(t)
	first, err := json.Marshal(FeedbackEntry{Text: "first", CLI: "zotio", Version: "test"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// A kill mid-append leaves a fragment with no trailing newline.
	if err := os.WriteFile(path, append(append(first, '\n'), []byte(`{"text":"torn`)...), 0o600); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	if err := appendFeedback(FeedbackEntry{Text: "second", CLI: "zotio", Version: "test"}); err != nil {
		t.Fatalf("appendFeedback: %v", err)
	}

	cmd := newFeedbackListCmd(&rootFlags{asJSON: true})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("feedback list: %v", err)
	}
	// A clean ledger lists as a bare array; a skipped corrupt line would make
	// the command fail as degraded instead.
	var entries []FeedbackEntry
	if err := json.Unmarshal(out.Bytes(), &entries); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	var texts []string
	for _, e := range entries {
		texts = append(texts, e.Text)
	}
	if strings.Join(texts, ",") != "first,second" && strings.Join(texts, ",") != "second,first" {
		t.Errorf("entries = %v, want first and second", texts)
	}
}

func TestAppendFeedbackTerminatesCompleteFinalLine(t *testing.T) {
	useWriterLockTestHome(t)
	path := feedbackTestLedger(t)
	first, err := json.Marshal(FeedbackEntry{Text: "first", CLI: "zotio", Version: "test"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// The kill landed after the record but before its newline.
	if err := os.WriteFile(path, first, 0o600); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	if err := appendFeedback(FeedbackEntry{Text: "second", CLI: "zotio", Version: "test"}); err != nil {
		t.Fatalf("appendFeedback: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 2 || lines[0] != string(first) || !strings.Contains(lines[1], `"second"`) {
		t.Fatalf("ledger = %q, want the kept first entry then second", data)
	}
	if torn, _ := filepath.Glob(path + ".torn-*"); len(torn) != 0 {
		t.Errorf("sidecars = %v, want none for a complete entry", torn)
	}
}

func TestAppendFeedbackSyncsSidecarDirBeforeTruncating(t *testing.T) {
	useWriterLockTestHome(t)
	path := feedbackTestLedger(t)
	const fragment = `{"text":"torn`
	if err := os.WriteFile(path, []byte(fragment), 0o600); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	synced := false
	orig := tornSidecarSyncDir
	t.Cleanup(func() { tornSidecarSyncDir = orig })
	tornSidecarSyncDir = func(dir string) error {
		synced = true
		data, err := os.ReadFile(path)
		if err != nil || string(data) != fragment {
			t.Errorf("ledger at sidecar dir sync = %q (%v), want fragment still in place", data, err)
		}
		return orig(dir)
	}
	if err := appendFeedback(FeedbackEntry{Text: "second", CLI: "zotio", Version: "test"}); err != nil {
		t.Fatalf("appendFeedback: %v", err)
	}
	if !synced {
		t.Error("sidecar directory was not synced")
	}
}

func TestAppendFeedbackSyncsDirAfterEveryAppend(t *testing.T) {
	useWriterLockTestHome(t)
	calls := 0
	orig := feedbackSyncDir
	t.Cleanup(func() { feedbackSyncDir = orig })
	feedbackSyncDir = func(dir string) error { calls++; return orig(dir) }
	for _, text := range []string{"first", "second"} {
		if err := appendFeedback(FeedbackEntry{Text: text, CLI: "zotio", Version: "test"}); err != nil {
			t.Fatalf("appendFeedback(%s): %v", text, err)
		}
	}
	if calls != 2 {
		t.Errorf("directory syncs = %d, want 2 (one per append)", calls)
	}
	feedbackSyncDir = func(string) error { return errors.New("disk gone") }
	if err := appendFeedback(FeedbackEntry{Text: "third", CLI: "zotio", Version: "test"}); err == nil {
		t.Error("appendFeedback succeeded although the directory sync failed")
	}
}
