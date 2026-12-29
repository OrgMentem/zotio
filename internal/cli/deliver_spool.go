// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"zotio/internal/cliutil"

	"github.com/spf13/cobra"
)

// deliverSpool streams captured command output to a file instead of holding it
// on the heap.
//
// --deliver used to install an unbounded bytes.Buffer beside stdout and then
// hand Deliver a second full copy of the result. Commands whose output scales
// with the library -- export, list, audit, sync -- could exhaust the heap
// producing a payload that streams to disk without trouble, and a failed
// webhook kept the whole buffer live until the command returned.
//
// For a file sink the spool is a unique atomic tmp file beside the target, so
// delivery costs a rename rather than a copy and cannot cross a filesystem
// boundary. Other sinks spool to the OS temp dir so webhook bodies can stream
// from disk without retaining a second full copy in memory.
type deliverSpool struct {
	file   *os.File
	path   string // temporary spool path
	target string // non-empty when the spool is a file sink's final path
	n      int64
	// writeErr records the first spool failure. Writes keep reporting success
	// to the MultiWriter regardless: stdout is the primary output and must not
	// be truncated because the spool's disk filled up.
	writeErr error
	// lock is the file sink's <target>.lock, taken before the command runs and
	// held through the rename so a concurrent writer to the same path is
	// refused up front instead of racing the delivery.
	lock *cliutil.WriterLock
}

// deliverOutputFlags lists, by command path, every flag that names a path the
// command writes under its own <path>.lock. A new output flag belongs here.
// Input-only paths such as `library health --baseline` take no lock.
var deliverOutputFlags = map[string][]string{
	"annotations export": {"output"},
	"collections bundle": {"output-dir"},
	"collections export": {"output"},
	"export":             {"output"},
	"export snapshot":    {"output"},
	"import discover":    {"output"},
	"import monitor":     {"output"},
	"library health":     {"report", "write-baseline"},
	"library wrapped":    {"card"},
	"schema drift":       {"baseline"},
	"vault pull":         {"vault"},
	"vault push":         {"vault"},
	"vault resolve":      {"vault"},
	"vault sync":         {"vault"},
}

// streamsExport reports whether cmd writes an export to stdout page by page, so
// that a failure leaves a torn result there.
func streamsExport(cmd *cobra.Command) bool {
	switch commandRegistryPath(cmd) {
	case "annotations export", "collections export", "export":
		output, err := cmd.Flags().GetString("output")
		return err == nil && strings.TrimSpace(output) == ""
	}
	return false
}

// Delivery outlives RunE and does not yet share its ownership chain. Refuse
// overlapping output roles before either lock is acquired, not as contention.
func validateDeliverOutputTarget(cmd *cobra.Command, flags *rootFlags) error {
	if flags == nil {
		return nil
	}
	delivery, fileSink := strings.CutPrefix(flags.deliverSpec, "file:")
	if !fileSink || delivery == "" {
		return nil
	}
	canonicalDelivery, err := canonicalDeliverTarget(cliutil.ExpandTilde(delivery))
	if err != nil {
		return err
	}
	flags.deliverFileTarget = canonicalDelivery

	commandPath := commandRegistryPath(cmd)
	for _, name := range deliverOutputFlags[commandPath] {
		output, err := cmd.Flags().GetString(name)
		if err != nil {
			return err
		}
		targets, err := deliverOverlapTargets(commandPath, output)
		if err != nil {
			return usageErr(err)
		}
		for _, target := range targets {
			if sameOutputFile(target, canonicalDelivery) {
				return usageErr(fmt.Errorf("--%s and --deliver file: must name different files (both use %q)", name, target))
			}
		}
	}
	return nil
}

// deliverOverlapTargets returns the paths a command locks for one output flag
// value.
func deliverOverlapTargets(commandPath, output string) ([]string, error) {
	// schema drift publishes its default baseline when the flag is unset.
	if commandPath == "schema drift" && output == "" {
		path, err := schemaBaselinePath()
		if err != nil {
			return nil, err
		}
		output = path
	}
	if strings.TrimSpace(output) == "" {
		return nil, nil
	}
	switch commandPath {
	case "collections bundle":
		dir, err := canonicalOutputPath(output)
		if err != nil {
			return nil, err
		}
		return collectionBundleOutputTargets(dir), nil
	case "vault pull", "vault push", "vault resolve", "vault sync":
		// The vault flag names a directory, which may carry a trailing slash.
		dir, err := canonicalOutputPath(output)
		return []string{dir}, err
	case "library health":
		output = strings.TrimSpace(output)
	}
	target, err := canonicalOutputFilePath(output)
	if err != nil {
		return nil, err
	}
	if commandPath == "export snapshot" {
		return snapshotOutputTargets(target), nil
	}
	return []string{target}, nil
}

// sameOutputFile reports whether two canonical output paths name one file,
// including spellings that differ only by case where the file system folds it.
func sameOutputFile(a, b string) bool {
	if a == b {
		return true
	}
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(infoA, infoB)
	}
	if !strings.EqualFold(filepath.Base(a), filepath.Base(b)) {
		return false
	}
	dirA, errA := os.Stat(filepath.Dir(a))
	dirB, errB := os.Stat(filepath.Dir(b))
	if errA != nil || errB != nil || !os.SameFile(dirA, dirB) {
		return false
	}
	return filepath.Base(a) == filepath.Base(b) || foldsCase(filepath.Dir(a))
}

// foldsCase asks the file system whether dir, or its nearest ancestor with a
// cased name, is reachable under the other case. It creates nothing.
func foldsCase(dir string) bool {
	for {
		parent, name := filepath.Dir(dir), filepath.Base(dir)
		swapped := strings.ToUpper(name)
		if swapped == name {
			swapped = strings.ToLower(name)
		}
		if swapped != name {
			info, err := os.Lstat(dir)
			other, otherErr := os.Lstat(filepath.Join(parent, swapped))
			return err == nil && otherErr == nil && os.SameFile(info, other)
		}
		if parent == dir {
			return false
		}
		dir = parent
	}
}

func canonicalDeliverTarget(path string) (string, error) {
	if err := validateOutputLockNamespace(path); err != nil {
		return "", err
	}
	target, err := canonicalOutputFilePath(path)
	if err != nil {
		return "", usageErr(fmt.Errorf("resolving deliver target: %w", err))
	}
	return target, nil
}

// acquireDeliverLock takes the output collision lock for a file sink. A busy
// lock is a precondition failure (exit 9), the same as for every other writer.
func acquireDeliverLock(canonicalTarget string) (*cliutil.WriterLock, error) {
	lockPath := outputLockPathForCanonicalTarget(canonicalTarget)
	operation := fmt.Sprintf("delivering to %q", canonicalTarget)
	lock, err := cliutil.AcquireWriterLock(lockPath, operation)
	if err != nil {
		var busy *cliutil.WriterLockBusyError
		if errors.As(err, &busy) {
			return nil, preconditionErr(err)
		}
		return nil, fmt.Errorf("acquiring writer lock for %s at %q: %w", operation, lockPath, err)
	}
	return lock, nil
}

func newDeliverSpool(sink DeliverSink) (*deliverSpool, error) {
	if sink.Scheme == "file" {
		target, err := canonicalDeliverTarget(sink.Target)
		if err != nil {
			return nil, err
		}
		return newFileDeliverSpool(target)
	}
	file, err := os.CreateTemp("", "zotio-deliver-*")
	if err != nil {
		return nil, fmt.Errorf("creating deliver spool: %w", err)
	}
	return &deliverSpool{file: file, path: file.Name()}, nil
}

func newFileDeliverSpool(target string) (*deliverSpool, error) {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating deliver dir: %w", err)
	}
	// The target and its .lock can fit in a 255-byte directory entry even
	// when the longer temporary name (up to ten random digits) cannot.
	base := filepath.Base(target)
	pattern := "." + base + "-*.tmp"
	if len(base) > 255-len(".-4294967295.tmp") {
		pattern = atomicOutputTempPattern
	}
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, fmt.Errorf("opening deliver tmp: %w", err)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		_ = os.Remove(file.Name())
		return nil, fmt.Errorf("securing deliver tmp: %w", err)
	}
	return &deliverSpool{file: file, path: file.Name(), target: target}, nil
}

func (s *deliverSpool) Write(p []byte) (int, error) {
	if s == nil || s.file == nil {
		return len(p), nil
	}
	written, err := s.file.Write(p)
	s.n += int64(written)
	if err != nil && s.writeErr == nil {
		s.writeErr = err
	}
	return len(p), nil
}

// Len reports the bytes captured so far, standing in for bytes.Buffer.Len on
// the "did this command produce anything to deliver" check.
func (s *deliverSpool) Len() int64 {
	if s == nil {
		return 0
	}
	return s.n
}

// deliverSyncDir is a seam so tests can observe the directory-sync barrier.
var deliverSyncDir = cliutil.SyncDir

// commitFile promotes the spool to its final path. The tmp+rename keeps an
// agent from observing a half-written file, exactly as the buffered
// implementation did. The data is synced before the rename and the parent
// directory after it, so a delivery reported as successful survives power loss
// instead of reverting to the previous file or to no file.
func (s *deliverSpool) commitFile() error {
	if s.writeErr != nil {
		return fmt.Errorf("writing deliver tmp: %w", s.writeErr)
	}
	if err := s.file.Sync(); err != nil {
		return fmt.Errorf("syncing deliver tmp: %w", err)
	}
	if err := s.file.Close(); err != nil {
		return fmt.Errorf("closing deliver tmp: %w", err)
	}
	// Rename replaces a symlink's own inode instead of writing through it.
	if _, err := checkAtomicOutputTarget(s.target); err != nil {
		return err
	}
	if err := os.Rename(s.path, s.target); err != nil {
		return fmt.Errorf("replacing deliver file: %w", err)
	}
	// The old name is free for reuse, even if the directory sync fails.
	s.file = nil
	if err := deliverSyncDir(filepath.Dir(s.target)); err != nil {
		return fmt.Errorf("syncing deliver directory: %w", err)
	}
	return nil
}

// reader rewinds the spool for a streamed, length-delimited HTTP body without
// retaining another copy in memory.
//
// The returned value deliberately hides the *os.File behind spoolReader.
// net/http's transport takes a zero-copy sendfile path when a request body IS
// an *os.File, but only on the FIRST attempt: the retry path in
// postDeliverWebhook hands net/http an io.NopCloser, which is not an
// *os.File, so a retry already streams through userspace. The first attempt
// therefore used a syscall the retry never used, which is a difference no
// caller asked for and no test covered. Measured 2026-09-10: under a
// deny-network macOS Seatbelt profile that grants loopback, a POST of an
// *os.File body fails with "sendfile: operation not permitted" while the
// identical POST of a wrapped reader succeeds. One path for both attempts.
func (s *deliverSpool) reader(ctx context.Context) (io.ReadSeeker, error) {
	if s.writeErr != nil {
		return nil, fmt.Errorf("writing deliver spool: %w", s.writeErr)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.file.Sync(); err != nil {
		return nil, fmt.Errorf("flushing deliver spool: %w", err)
	}
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewinding deliver spool: %w", err)
	}
	return spoolReader{ReadSeeker: s.file, ctx: ctx}, nil
}

// spoolReader is an io.ReadSeeker over the spool file that is not itself an
// *os.File. Embedding the interface rather than the concrete type is the
// whole point: it forwards Read and Seek and nothing else, so no consumer can
// type-assert its way back to a file descriptor.
type spoolReader struct {
	io.ReadSeeker
	ctx context.Context
}

// Hashing the whole spool for the idempotency key precedes the HTTP request,
// so the transport cannot stop this pass when the command is cancelled.
func (r spoolReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.ReadSeeker.Read(p)
}

// cleanup removes whatever the spool left behind. Safe to call twice, and safe
// after a successful commit, where the tmp path no longer exists.
func (s *deliverSpool) cleanup() {
	if s == nil {
		return
	}
	_ = s.lock.Release()
	s.lock = nil
	if s.file == nil {
		return
	}
	name := s.path
	_ = s.file.Close()
	_ = os.Remove(name)
	s.file = nil
}
