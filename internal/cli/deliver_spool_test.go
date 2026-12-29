// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zotio/internal/cliutil"
)

// A file sink spools to a unique tmp file beside the target. The rename costs
// no second full copy and stays on the target filesystem.
func TestDeliverFileSpoolsBesideTheTargetAndRenamesIntoPlace(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "nested", "out.json")
	spool, err := newDeliverSpool(DeliverSink{Scheme: "file", Target: target})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(spool.cleanup)

	payload := strings.Repeat("payload\n", 4096)
	if _, err := io.WriteString(spool, payload); err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(spool.path) != filepath.Dir(target) {
		t.Errorf("spool path = %q, want a sibling of %q", spool.path, target)
	}
	if !strings.HasPrefix(filepath.Base(spool.path), "."+filepath.Base(target)+"-") {
		t.Errorf("spool path = %q, want a target-specific unique tmp name", spool.path)
	}
	// Nothing is visible at the target until the command succeeds.
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Error("target exists before delivery; a partial file was observable")
	}

	if err := Deliver(context.Background(), DeliverSink{Scheme: "file", Target: target}, spool, false); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != payload {
		t.Errorf("delivered %d bytes, want %d", len(got), len(payload))
	}
	if _, err := os.Stat(spool.path); !os.IsNotExist(err) {
		t.Error("tmp file survived delivery")
	}
	spool.cleanup()
	spool.cleanup()
	if _, err := os.Stat(target); err != nil {
		t.Errorf("cleanup after commit removed delivered file: %v", err)
	}
}

func TestDeliverFileHandlesLongBasename(t *testing.T) {
	target := filepath.Join(t.TempDir(), strings.Repeat("n", 250))
	sink := DeliverSink{Scheme: "file", Target: target}
	spool, err := newDeliverSpool(sink)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.cleanup()
	if _, err := io.WriteString(spool, "report"); err != nil {
		t.Fatal(err)
	}
	if err := Deliver(t.Context(), sink, spool, false); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "report" {
		t.Fatalf("delivered = %q, %v", got, err)
	}
}

// A file sink writes a user-named path, so it joins the output collision
// namespace (ADR-0005). Delivery is secondary: a busy target is reported to the
// caller, whose warn-only channel skips the delivery without touching the
// artifact the active writer is publishing.
func TestDeliverFileSkipsWhenTargetLockBusy(t *testing.T) {
	target := filepath.Join(t.TempDir(), "out.json")
	sink := DeliverSink{Scheme: "file", Target: target}
	spool, err := newDeliverSpool(sink)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(spool.cleanup)
	const payload = "delivered payload\n"
	if _, err := io.WriteString(spool, payload); err != nil {
		t.Fatal(err)
	}

	lockPath, _, err := outputWriterLockPath(target)
	if err != nil {
		t.Fatalf("deriving output lock path: %v", err)
	}
	lock, err := cliutil.AcquireWriterLock(lockPath, "test holder")
	if err != nil {
		t.Fatalf("holding output lock: %v", err)
	}

	err = Deliver(context.Background(), sink, spool, false)
	var busy *cliutil.WriterLockBusyError
	if !errors.As(err, &busy) {
		t.Fatalf("Deliver error = %v, want a writer-lock busy error", err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("busy delivery published to the target: %v", statErr)
	}

	if err := lock.Release(); err != nil {
		t.Fatalf("releasing holder lock: %v", err)
	}
	if err := Deliver(context.Background(), sink, spool, false); err != nil {
		t.Fatalf("Deliver after release: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != payload {
		t.Fatalf("delivered %q, want %q", got, payload)
	}
}

// The webhook body is streamed off disk with an explicit length. Without the
// length net/http would fall back to chunked encoding, which webhook receivers
// commonly reject. GetBody lets net/http use the seekable spool without
// retaining a second copy in memory.
func TestDeliverWebhookStreamsTheSpoolWithADeclaredLength(t *testing.T) {
	payload := strings.Repeat("event\n", 8192)
	var gotBody []byte
	var gotLength int64
	var gotEncoding []string
	var gotType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		gotBody, gotLength, gotEncoding = body, r.ContentLength, r.TransferEncoding
		gotType = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	sink := DeliverSink{Scheme: "webhook", Target: srv.URL + "/hook"}
	spool, err := newDeliverSpool(sink)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(spool.cleanup)
	if _, err := io.WriteString(spool, payload); err != nil {
		t.Fatal(err)
	}

	if err := Deliver(context.Background(), sink, spool, true); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if string(gotBody) != payload {
		t.Errorf("posted %d bytes, want %d", len(gotBody), len(payload))
	}
	if gotLength != int64(len(payload)) {
		t.Errorf("Content-Length = %d, want %d", gotLength, len(payload))
	}
	if len(gotEncoding) != 0 {
		t.Errorf("Transfer-Encoding = %v, want none", gotEncoding)
	}
	if gotType != "application/x-ndjson" {
		t.Errorf("Content-Type = %q, want application/x-ndjson under --compact", gotType)
	}
}

// TestDeliverSpoolReaderTakesTheSameStreamPathAsARetry pins the first
// attempt and the retry onto one code path. net/http selects a zero-copy
// sendfile only when the body IS an *os.File; postDeliverWebhook's GetBody
// hands back an io.NopCloser, so a retry never took that path. The first
// attempt must not either, or the two attempts differ by a syscall under a
// sandbox that permits loopback but denies sendfile.
func TestDeliverSpoolReaderTakesTheSameStreamPathAsARetry(t *testing.T) {
	spool, err := newDeliverSpool(DeliverSink{Scheme: "webhook", Target: "https://example.com/hook"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(spool.cleanup)
	const payload = "one\ntwo\n"
	if _, err := io.WriteString(spool, payload); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	body, err := spool.reader(ctx)
	if err != nil {
		t.Fatalf("reader: %v", err)
	}
	if _, isFile := body.(*os.File); isFile {
		t.Fatal("reader() returned an *os.File: net/http would sendfile on the first attempt and stream on the retry")
	}

	// Hiding the file must not cost the two properties the caller relies on:
	// the full body reads back, and GetBody can rewind it for a retry.
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read spool: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("read %q, want %q", got, payload)
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("rewind for retry: %v", err)
	}
	again, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("reread spool: %v", err)
	}
	if string(again) != payload {
		t.Fatalf("reread %q, want %q", again, payload)
	}
	cancel()
	if _, err := webhookIdempotencyKey(body); !errors.Is(err, context.Canceled) {
		t.Fatalf("hashing a cancelled delivery = %v, want context.Canceled", err)
	}
}

// stdout is the primary output. A spool that cannot write -- full disk, revoked
// permissions -- must not truncate it, so Write always reports success and the
// failure surfaces at delivery instead.
func TestDeliverSpoolWriteFailureDoesNotTruncateStdout(t *testing.T) {
	target := filepath.Join(t.TempDir(), "out.json")
	spool, err := newDeliverSpool(DeliverSink{Scheme: "file", Target: target})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(spool.cleanup)
	// Close underneath the spool so every subsequent write fails.
	if err := spool.file.Close(); err != nil {
		t.Fatal(err)
	}

	n, err := io.WriteString(spool, "output the user still needs to see")
	if err != nil {
		t.Errorf("Write returned %v; a spool failure must not fail the stdout writer", err)
	}
	if n != len("output the user still needs to see") {
		t.Errorf("Write reported %d bytes; a short count would truncate the MultiWriter", n)
	}
	if derr := Deliver(context.Background(), DeliverSink{Scheme: "file", Target: target}, spool, false); derr == nil {
		t.Error("Deliver reported success after the spool failed to write")
	}
}

func TestDeliverFileSpoolsUseIndependentTempsForTheSameTarget(t *testing.T) {
	target := filepath.Join(t.TempDir(), "out.json")
	first, err := newDeliverSpool(DeliverSink{Scheme: "file", Target: target})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(first.cleanup)
	second, err := newDeliverSpool(DeliverSink{Scheme: "file", Target: target})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.cleanup)

	if first.path == second.path {
		t.Fatalf("spool paths match: %q", first.path)
	}
	firstOutput := "first run begins\nfirst run ends\n"
	secondOutput := "second run begins\nsecond run ends\n"
	for _, write := range []struct {
		spool *deliverSpool
		text  string
	}{
		{first, "first run begins\n"},
		{second, "second run begins\n"},
		{first, "first run ends\n"},
		{second, "second run ends\n"},
	} {
		if _, err := io.WriteString(write.spool, write.text); err != nil {
			t.Fatal(err)
		}
	}

	if err := first.commitFile(); err != nil {
		t.Fatalf("commit first spool: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != firstOutput {
		t.Fatalf("first committed output = %q, want %q", got, firstOutput)
	}

	if err := second.commitFile(); err != nil {
		got, readErr := os.ReadFile(target)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if string(got) != firstOutput {
			t.Fatalf("failed second commit changed target to %q, want %q", got, firstOutput)
		}
		return
	}
	got, err = os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != secondOutput {
		t.Errorf("second committed output = %q, want %q", got, secondOutput)
	}
}

func TestDeliverSpoolZeroByteWriteFailureWarns(t *testing.T) {
	target := filepath.Join(t.TempDir(), "out.json")
	spool, err := newDeliverSpool(DeliverSink{Scheme: "file", Target: target})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(spool.cleanup)
	if err := spool.file.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := io.WriteString(spool, "stdout must continue"); err != nil || n != len("stdout must continue") {
		t.Fatalf("Write = (%d, %v), want (%d, nil)", n, err, len("stdout must continue"))
	}
	if spool.Len() != 0 {
		t.Fatalf("captured length = %d, want zero after failed first write", spool.Len())
	}

	derr := deliverCapturedOutput(nil, context.Background(), &rootFlags{deliverSink: DeliverSink{Scheme: "file", Target: target}, deliverSpool: spool})
	if derr == nil || !strings.Contains(derr.Error(), "deliver to file:"+target+" failed:") {
		t.Fatalf("deliverCapturedOutput error = %v, want delivery failure", derr)
	}
}

func TestDeliverRejectsMultiFileOutputMembersBeforeWork(t *testing.T) {
	useUnreachableAPI(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_DATA_DIR", t.TempDir())
	for _, tc := range []struct {
		name            string
		args            []string
		out             string
		sink            string
		alias           bool
		parentTraversal bool
	}{
		{
			name: "snapshot manifest",
			args: []string{"export", "snapshot", "--output"},
			out:  "snapshot.jsonl",
			sink: "snapshot.jsonl.manifest.json",
		},
		{
			name:            "snapshot manifest through symlink followed by parent traversal",
			args:            []string{"export", "snapshot", "--output"},
			out:             "snapshot.jsonl",
			sink:            "snapshot.jsonl.manifest.json",
			parentTraversal: true,
		},
		{
			name: "bundle member",
			args: []string{"collections", "bundle", "ABCD2345", "--output-dir"},
			out:  "bundle",
			sink: filepath.Join("bundle", "synthesis.md"),
		},
		{
			name:  "bundle completion record through directory alias",
			args:  []string{"collections", "bundle", "ABCD2345", "--output-dir"},
			out:   "bundle",
			sink:  filepath.Join("bundle", "zotio-bundle.json"),
			alias: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "absent")
			deliveryDir := dir
			if tc.alias {
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(parent, link); err != nil {
					t.Skipf("creating a directory symlink: %v", err)
				}
				deliveryDir = filepath.Join(link, "absent")
			}
			delivery := filepath.Join(deliveryDir, tc.sink)
			if tc.parentTraversal {
				// The symlink's parent already exists, but the output's
				// parent does not. Keep ".." in the argument to Cobra.
				child := filepath.Join(parent, "child")
				if err := os.Mkdir(child, 0o700); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(child, link); err != nil {
					t.Skipf("creating a directory symlink: %v", err)
				}
				delivery = strings.Join([]string{link, "..", "absent", tc.sink}, string(filepath.Separator))
			}
			args := append(tc.args, filepath.Join(dir, tc.out), "--deliver", "file:"+delivery)
			root := RootCmd()
			root.SetArgs(args)
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			err := ExecuteRootInProcess(context.Background(), root)
			if ExitCode(err) != 2 || !strings.Contains(err.Error(), "must name different files") {
				t.Fatalf("error = %v (exit %d), want an overlapping output usage error", err, ExitCode(err))
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("refused command created the directory for staging or locking: %v", err)
			}
		})
	}
}

func TestDeliverFileUsesResolvedParentForLockAndPublication(t *testing.T) {
	useUnreachableAPI(t)
	parent := t.TempDir()
	child := filepath.Join(parent, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	aliasDir := t.TempDir()
	link := filepath.Join(aliasDir, "link")
	if err := os.Symlink(child, link); err != nil {
		t.Skipf("creating a directory symlink: %v", err)
	}
	output := filepath.Join(parent, "out.json")
	delivery := strings.Join([]string{link, "..", "out.json"}, string(filepath.Separator))
	run := func() error {
		root := RootCmd()
		root.SetArgs([]string{"which", "citation", "--deliver", "file:" + delivery})
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		return ExecuteRootInProcess(context.Background(), root)
	}
	lock := holdOutputWriterLock(t, output)
	assertBusyPrecondition(t, run(), "delivery through a symlink followed by ..")
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatalf("delivery after lock release: %v", err)
	}
	if got, err := os.ReadFile(output); err != nil || len(got) == 0 {
		t.Fatalf("delivered output = %q, %v; want a nonempty file at %s", got, err, output)
	}
	if _, err := os.Lstat(filepath.Join(aliasDir, "out.json.lock")); !os.IsNotExist(err) {
		t.Fatalf("delivery created a lock in the alias directory: %v", err)
	}
}

func TestExecuteDeliverFileCommitsBeforeDeferredCleanup(t *testing.T) {
	target := filepath.Join(t.TempDir(), "out.json")

	if recovered := executeForDeliverSpoolTest(t,
		"--deliver", "file:"+target,
		"which", "citation",
	); recovered != nil {
		t.Fatalf("Execute panicked: %v", recovered)
	}

	delivered, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("delivered file: %v", err)
	}
	if len(delivered) == 0 {
		t.Fatal("delivered file is empty")
	}
	assertNoDeliverTemp(t, target)
}

func TestExecuteDeliverFileCleansUpSpoolAfterPanic(t *testing.T) {
	target := filepath.Join(t.TempDir(), "out.json")
	original, hadOriginal := capabilityOverrides["which"]
	capabilityOverrides["which"] = capabilityEntry{Requires: []string{"test-panic"}}
	t.Cleanup(func() {
		if hadOriginal {
			capabilityOverrides["which"] = original
			return
		}
		delete(capabilityOverrides, "which")
	})

	if recovered := executeForDeliverSpoolTest(t,
		"--deliver", "file:"+target,
		"which", "citation",
	); recovered == nil {
		t.Fatal("Execute did not panic")
	}

	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("target exists after panicking command: %v", err)
	}
	assertNoDeliverTemp(t, target)
}

func executeForDeliverSpoolTest(t *testing.T, args ...string) (recovered any) {
	t.Helper()
	// Execute installs the production mutation hooks, which are package
	// globals; scope them to this test so later unit tests do not journal
	// through hooks they never installed.
	installOutcomeHooks(t)

	stdout, err := os.CreateTemp(t.TempDir(), "stdout-*")
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := os.CreateTemp(t.TempDir(), "stderr-*")
	if err != nil {
		_ = stdout.Close()
		t.Fatal(err)
	}
	oldArgs, oldStdout, oldStderr := os.Args, os.Stdout, os.Stderr
	os.Args = append([]string{"zotio"}, args...)
	os.Stdout, os.Stderr = stdout, stderr
	t.Cleanup(func() {
		os.Args, os.Stdout, os.Stderr = oldArgs, oldStdout, oldStderr
		_ = stdout.Close()
		_ = stderr.Close()
	})

	defer func() {
		recovered = recover()
	}()
	_ = Execute()
	return nil
}

func assertNoDeliverTemp(t *testing.T, target string) {
	t.Helper()

	temps, err := filepath.Glob(filepath.Join(
		filepath.Dir(target),
		"."+filepath.Base(target)+"-*.tmp",
	))
	if err != nil {
		t.Fatalf("glob deliver temps: %v", err)
	}
	if len(temps) != 0 {
		t.Fatalf("leftover deliver temps: %q", temps)
	}
}

// An ambiguous webhook outcome is retried with the same payload. The delivery
// must carry a stable Idempotency-Key so the receiver can suppress the repeat,
// and a different payload must carry a different one.
func TestDeliverWebhookSendsPayloadDerivedIdempotencyKey(t *testing.T) {
	var keys []string
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		bodies = append(bodies, string(b))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	old := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(old) })

	for _, payload := range []string{"same\n", "same\n", "other\n"} {
		if err := deliverWebhook(context.Background(), srv.URL+"/hook", []byte(payload), false); err != nil {
			t.Fatalf("deliverWebhook: %v", err)
		}
	}
	if len(keys) != 3 || keys[0] == "" {
		t.Fatalf("keys = %q, want an Idempotency-Key on every POST", keys)
	}
	if keys[0] != keys[1] {
		t.Errorf("identical payloads got keys %q and %q, want the same key", keys[0], keys[1])
	}
	if keys[0] == keys[2] {
		t.Errorf("different payloads shared key %q", keys[0])
	}
	if bodies[0] != "same\n" || bodies[2] != "other\n" {
		t.Errorf("bodies = %q, want the full payloads (the key hash must rewind the body)", bodies)
	}
}

// Rename replaces a symlink's own inode, so --deliver file: must refuse a
// symlinked target like export --output does instead of destroying the link.
func TestDeliverFileRefusesSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	link := filepath.Join(dir, "out.json")
	if err := os.WriteFile(real, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	// The refusal belongs to publication, so a command's own outcome is not
	// replaced by it: the spool opens, and commitFile refuses.
	linked, err := newDeliverSpool(DeliverSink{Scheme: "file", Target: link})
	if err != nil {
		t.Fatalf("newDeliverSpool: %v", err)
	}
	t.Cleanup(linked.cleanup)
	if _, err := io.WriteString(linked, "new"); err != nil {
		t.Fatal(err)
	}
	if err := linked.commitFile(); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("commitFile over a symlink = %v, want a symlink refusal", err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the symlink was replaced: %v, %v", info, err)
	}

	// A link created after the spool opened is caught at publication too.
	target := filepath.Join(dir, "late.json")
	spool, err := newDeliverSpool(DeliverSink{Scheme: "file", Target: target})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(spool.cleanup)
	if _, err := io.WriteString(spool, "new"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, target); err != nil {
		t.Fatal(err)
	}
	if err := spool.commitFile(); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("commitFile over a late symlink = %v, want a symlink refusal", err)
	}
	if got, _ := os.ReadFile(real); string(got) != "old" {
		t.Errorf("referent = %q, want it untouched", got)
	}
}

// A delivery reported as successful must survive power loss: the rename is only
// durable once the parent directory is synced, and a failed sync is an error.
func TestDeliverFileCommitSyncsDirectoryAfterRename(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "out.json")
	spool, err := newDeliverSpool(DeliverSink{Scheme: "file", Target: target})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(spool.cleanup)
	if _, err := io.WriteString(spool, "payload"); err != nil {
		t.Fatal(err)
	}
	old := deliverSyncDir
	t.Cleanup(func() { deliverSyncDir = old })
	var synced string
	var presentAtSync bool
	boom := errors.New("fsync failed")
	deliverSyncDir = func(d string) error {
		synced = d
		_, statErr := os.Stat(target)
		presentAtSync = statErr == nil
		return boom
	}
	if err := spool.commitFile(); !errors.Is(err, boom) {
		t.Fatalf("commitFile = %v, want the directory sync failure", err)
	}
	if synced != dir || !presentAtSync {
		t.Fatalf("synced %q (target present: %v), want %q synced after the rename", synced, presentAtSync, dir)
	}
}

// Every flag that names a file the command writes under its own lock must be
// refused as a usage error when --deliver names the same file; otherwise the
// command locks the path twice and blames another writer.
func TestDeliverRejectsEveryCommandOutputFlag(t *testing.T) {
	useUnreachableAPI(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_DATA_DIR", t.TempDir())
	run := func(args []string, path string) error {
		root := RootCmd()
		root.SetArgs(append(args, path, "--deliver", "file:"+path))
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		return ExecuteRootInProcess(context.Background(), root)
	}
	for _, args := range [][]string{
		{"annotations", "export", "--output"},
		{"collections", "export", "ABCD2345", "--output"},
		{"export", "items", "--output"},
		{"export", "snapshot", "--output"},
		{"collections", "bundle", "ABCD2345", "--output-dir"},
		{"import", "discover", "--output"},
		{"import", "monitor", "--output"},
		{"library", "health", "--report"},
		{"library", "health", "--write-baseline"},
		{"library", "wrapped", "--card"},
		{"schema", "drift", "--baseline"},
		{"vault", "pull", "--vault"},
		{"vault", "push", "--vault"},
		{"vault", "resolve", "ABCD2345", "--keep-vault", "--vault"},
		{"vault", "sync", "--vault"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "same")
			err := run(args, path)
			if ExitCode(err) != 2 || !strings.Contains(err.Error(), "must name different files") {
				t.Fatalf("error = %v (exit %d), want an overlapping output usage error", err, ExitCode(err))
			}
		})
	}
	// An input-only flag takes no lock, so sharing its file is not refused.
	err := run([]string{"library", "health", "--baseline"}, filepath.Join(t.TempDir(), "baseline.json"))
	if err != nil && strings.Contains(err.Error(), "must name different files") {
		t.Fatalf("input-only --baseline was refused: %v", err)
	}
}

// Names that differ only by case are one file exactly where the file system
// says so.
func TestDeliverOverlapFollowsTheFileSystemCaseRule(t *testing.T) {
	useUnreachableAPI(t)
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	probe := filepath.Join(dir, "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, statErr := os.Stat(filepath.Join(dir, "PROBE"))
	folds := statErr == nil

	root := RootCmd()
	root.SetArgs([]string{"export", "snapshot", "--output", filepath.Join(dir, "o.json"), "--deliver", "file:" + filepath.Join(dir, "O.JSON")})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	err := ExecuteRootInProcess(context.Background(), root)
	refused := err != nil && strings.Contains(err.Error(), "must name different files")
	if refused != folds || (folds && ExitCode(err) != 2) {
		t.Fatalf("case-folding file system %t: error = %v (exit %d)", folds, err, ExitCode(err))
	}
}
