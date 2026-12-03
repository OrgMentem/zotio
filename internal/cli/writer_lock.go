// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"zotio/internal/cliutil"

	"github.com/spf13/cobra"
)

type writerLockContextKey struct{}

type writerLockOwnership struct {
	path     string
	lock     *cliutil.WriterLock
	owner    *cobra.Command
	previous context.Context
}

// installationWriterLockPath returns the host-user installation lock path.
//
// Profiles are persisted at ~/.zotio/profiles.json regardless of --config or
// ZOTERO_DATA_DIR. Locking there keeps profile writers serialized with every
// other installation writer that can also update shared credentials, cursors,
// journals, or configuration. A distinct user home is an independent
// installation scope; selecting a config file or data directory is not.
func installationWriterLockPath(_ *rootFlags) (string, error) {
	home, err := cliutil.HomeDir()
	if err != nil {
		return "", fmt.Errorf("resolving home directory for writer lock: %w", err)
	}
	absHome, err := filepath.Abs(filepath.Clean(home))
	if err != nil {
		return "", fmt.Errorf("canonicalizing writer lock home %q: %w", home, err)
	}
	return filepath.Join(absHome, ".zotio", ".writer.lock"), nil
}

// withInstallationWriterLock serializes a complete installation-state writer
// transaction. Callers decide whether their command's current mode can mutate.
func withInstallationWriterLock(cmd *cobra.Command, flags *rootFlags, operation string, fn func() error) error {
	lockPath, err := installationWriterLockPath(flags)
	if err != nil {
		return err
	}
	return withPathWriterLock(cmd, lockPath, operation, fn)
}

// withPathWriterLock serializes a complete transaction for one canonical output
// path. A transaction reuses any lock already held anywhere in its command
// context — nested RootCmd invocations inherit that context — and never
// releases a lock it did not acquire. Distinct paths nest and release LIFO.
func withPathWriterLock(cmd *cobra.Command, lockPath, operation string, fn func() error) (err error) {
	if cmd == nil {
		return fmt.Errorf("acquiring writer lock for %s: nil command", operation)
	}
	if fn == nil {
		return fmt.Errorf("acquiring writer lock for %s: nil transaction", operation)
	}

	canonicalPath, err := normalizedWriterLockPath(lockPath)
	if err != nil {
		return fmt.Errorf("canonicalizing writer lock for %s: %w", operation, err)
	}
	if heldWriterLockPath(cmd, canonicalPath) {
		return fn()
	}

	ownership, err := acquireWriterLockOwnership(cmd, canonicalPath, operation)
	if err != nil {
		return err
	}
	// See the comment above: fn may panic, and defer is the only way to still
	// release/restore on that path without swallowing the panic.
	defer func() {
		err = finishWriterLockOwnership(cmd, ownership, err)
	}()
	err = fn()
	return err
}

// withPathWriterLocks serializes a transaction holding the whole output lock
// set. lockPaths are canonical output lock paths from outputWriterLockPath;
// they are deduplicated and acquired in sorted order, released LIFO. An empty
// set runs without acquiring so read-only paths stay lock-free. Reuse matches
// withPathWriterLock: a path already held anywhere in the command context runs
// inline and is never released by this transaction.
func withPathWriterLocks(cmd *cobra.Command, lockPaths []string, operation string, fn func() error) error {
	if fn == nil {
		return fmt.Errorf("acquiring writer locks for %s: nil transaction", operation)
	}
	sorted := make([]string, 0, len(lockPaths))
	seen := make(map[string]struct{}, len(lockPaths))
	for _, p := range lockPaths {
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		sorted = append(sorted, p)
	}
	sort.Strings(sorted)
	var run func(idx int) error
	run = func(idx int) error {
		if idx >= len(sorted) {
			return fn()
		}
		return withPathWriterLock(cmd, sorted[idx], operation, func() error {
			return run(idx + 1)
		})
	}
	return run(0)
}

// outputLockSetForTargets derives the deduplicated, canonically-sorted output
// lock set for user-named targets. Empty and whitespace-only targets are
// skipped. Sorting by canonical target keeps acquisition order deterministic
// across commands naming the same files in different flag order.
func outputLockSetForTargets(targets []string) (lockPaths []string, canonicalTargets []string, err error) {
	byCanonical := make(map[string]string)
	for _, target := range targets {
		if strings.TrimSpace(target) == "" {
			continue
		}
		lockPath, canonicalTarget, err := outputWriterLockPath(target)
		if err != nil {
			return nil, nil, err
		}
		byCanonical[canonicalTarget] = lockPath
	}
	canonicalTargets = make([]string, 0, len(byCanonical))
	for canonical := range byCanonical {
		canonicalTargets = append(canonicalTargets, canonical)
	}
	sort.Strings(canonicalTargets)
	lockPaths = make([]string, 0, len(canonicalTargets))
	for _, canonical := range canonicalTargets {
		lockPaths = append(lockPaths, byCanonical[canonical])
	}
	return lockPaths, canonicalTargets, nil
}

func acquireWriterLockOwnership(cmd *cobra.Command, lockPath, operation string) (*writerLockOwnership, error) {
	lock, err := cliutil.AcquireWriterLock(lockPath, operation)
	if err != nil {
		var busy *cliutil.WriterLockBusyError
		if errors.As(err, &busy) {
			return nil, preconditionErr(fmt.Errorf("%s cannot acquire writer lock %q because another writer is active; retry after it completes: %w", operation, lockPath, err))
		}
		return nil, fmt.Errorf("acquiring writer lock for %s at %q: %w", operation, lockPath, err)
	}
	ownership := &writerLockOwnership{
		path:     lockPath,
		lock:     lock,
		owner:    cmd,
		previous: commandContext(cmd),
	}
	cmd.SetContext(context.WithValue(ownership.previous, writerLockContextKey{}, ownership))
	return ownership, nil
}

func writerLockOwner(cmd *cobra.Command) *writerLockOwnership {
	ownership, _ := commandContext(cmd).Value(writerLockContextKey{}).(*writerLockOwnership)
	return ownership
}

// heldWriterLockPath reports whether any writer-lock ownership in the command's
// context stack already holds canonicalPath, regardless of which command
// acquired it. Reuse must never release a lock it did not acquire, so callers
// that see true run their transaction without acquiring or releasing anything.
func heldWriterLockPath(cmd *cobra.Command, canonicalPath string) bool {
	for ownership := writerLockOwner(cmd); ownership != nil; {
		if ownership.path == canonicalPath {
			return true
		}
		ownership, _ = ownership.previous.Value(writerLockContextKey{}).(*writerLockOwnership)
	}
	return false
}

func commandContext(cmd *cobra.Command) context.Context {
	if cmd != nil && cmd.Context() != nil {
		return cmd.Context()
	}
	return context.Background()
}

func finishWriterLockOwnership(cmd *cobra.Command, ownership *writerLockOwnership, transactionErr error) error {
	cmd.SetContext(ownership.previous)
	clearExecutionWriterLock(cmd, ownership)
	if releaseErr := ownership.lock.Release(); releaseErr != nil {
		if transactionErr != nil {
			return errors.Join(transactionErr, fmt.Errorf("releasing writer lock at %q: %w", ownership.path, releaseErr))
		}
		return fmt.Errorf("releasing writer lock at %q: %w", ownership.path, releaseErr)
	}
	return transactionErr
}

// normalizedWriterLockPath normalizes a lock path with Abs+Clean. That is
// lexical normalization, not filesystem identity: two spellings that resolve
// through different symlinked ancestors normalize differently. Output-scope
// callers must therefore derive their key through outputWriterLockPath so every
// spelling of one named target shares a single lock.
func normalizedWriterLockPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("empty lock path")
	}
	return filepath.Abs(filepath.Clean(path))
}

func validateOutputLockNamespace(target string) error {
	if err := cliutil.ValidateWriterLockOutputPath(target); err != nil {
		return usageErr(err)
	}
	return nil
}

// outputWriterLockPath derives the collision-namespace writer-lock key for a
// user-named output target: the transient sibling <canonical target>.lock.
// Every command that publishes to a user-named path must key its lock through
// this helper — same named data target implies same lock identity, including
// through symlinked ancestors, which canonicalOutputPath resolves.
func outputWriterLockPath(target string) (lockPath, canonicalTarget string, err error) {
	if err := validateOutputLockNamespace(target); err != nil {
		return "", "", err
	}
	canonicalTarget, err = canonicalOutputPath(target)
	if err != nil {
		return "", "", err
	}
	if canonicalTarget != target {
		if err := validateOutputLockNamespace(canonicalTarget); err != nil {
			return "", "", err
		}
	}
	return outputLockPathForCanonicalTarget(canonicalTarget), canonicalTarget, nil
}

func outputLockPathForCanonicalTarget(target string) string {
	return target + cliutil.WriterLockSuffix
}

// outputLockPathsForCanonicalTargets consumes publication paths whose parents
// are already resolved. A file publisher locks the directory entry it replaces.
func outputLockPathsForCanonicalTargets(targets []string) ([]string, error) {
	for i, target := range targets {
		if err := validateOutputLockNamespace(target); err != nil {
			return nil, err
		}
		targets[i] = outputLockPathForCanonicalTarget(target)
	}
	return targets, nil
}

type writerLockMode uint8

const (
	writerLockAlways writerLockMode = iota
	writerLockOnApply
	writerLockOnNotDryRun
	writerLockOnCommandNotDryRun
	writerLockOnORCID
)

// explicitInstallationWriterCommands covers installation writers whose Cobra
// annotations intentionally do not expose them as capability writes, and
// capability writers that do not use the shared --yes mutation gate. Keep this
// narrow so normal readers stay free.
var explicitInstallationWriterCommands = map[string]writerLockMode{
	"auth set-token":   writerLockOnNotDryRun,
	"auth logout":      writerLockOnApply,
	"profile save":     writerLockOnNotDryRun,
	"profile delete":   writerLockOnApply,
	"init":             writerLockAlways,
	"demo":             writerLockOnNotDryRun,
	"workflow archive": writerLockAlways,
	"workflow run":     writerLockOnApply,
	// Every command that writes on the user's behalf routes through the shared
	// --yes gate, so writerLockOnApply is the right mode. The vault trio,
	// `vault resolve` (a vault publish), and generic import are pinned here
	// so their lock mode does not depend on capability-registry typing.
	"vault push":    writerLockOnApply,
	"vault pull":    writerLockOnApply,
	"vault sync":    writerLockOnApply,
	"vault resolve": writerLockOnApply,
	"import":        writerLockOnApply,

	// --orcid opens the local store for write, while plain audit uses a
	// read-only handle.
	"creators audit": writerLockOnORCID,
}

// installInstallationWriterLocks derives writer candidates only after the full
// command tree exists, then wraps their original handlers once at the boundary.
func installInstallationWriterLocks(rootCmd *cobra.Command, flags *rootFlags) {
	wrapRootPersistentWriterLockPreRun(rootCmd, flags)
	modes := installationWriterLockModes(rootCmd)

	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		for _, sub := range cmd.Commands() {
			path := strings.TrimPrefix(sub.CommandPath(), rootCmd.Name()+" ")
			if mode, ok := modes[path]; ok && sub.Runnable() {
				wrapInstallationWriterCommand(sub, flags, path, mode)
			}
			walk(sub)
		}
	}
	walk(rootCmd)
}

func installationWriterLockModes(rootCmd *cobra.Command) map[string]writerLockMode {
	modes := make(map[string]writerLockMode)
	for _, entry := range buildCapabilityRegistry(rootCmd) {
		switch entry.Operation {
		case "sync":
			modes[entry.Path] = writerLockAlways
		case "write":
			modes[entry.Path] = writerLockOnApply
		}
	}
	for path, mode := range explicitInstallationWriterCommands {
		modes[path] = mode
	}
	// Polling commands own their transactions per cycle, never while idle.
	delete(modes, "watch")
	delete(modes, "tail")
	return modes
}

func installationWriterLockModeForCommand(rootCmd, cmd *cobra.Command) (writerLockMode, bool) {
	if rootCmd == nil || cmd == nil || cmd.Root() != rootCmd {
		return 0, false
	}
	path := strings.TrimPrefix(cmd.CommandPath(), rootCmd.Name()+" ")
	mode, ok := installationWriterLockModes(rootCmd)[path]
	return mode, ok
}

func shouldAcquireInstallationWriterLock(cmd *cobra.Command, mode writerLockMode, flags *rootFlags) bool {
	switch mode {
	case writerLockAlways:
		return true
	case writerLockOnApply:
		return resolveMutationMode(flags).Apply
	case writerLockOnNotDryRun:
		if flags != nil && flags.dryRun {
			return false
		}
		dryRun, err := commandBoolFlag(cmd, "dry-run")
		return err != nil || !dryRun
	case writerLockOnCommandNotDryRun:
		dryRun, err := commandBoolFlag(cmd, "dry-run")
		return err != nil || !dryRun
	case writerLockOnORCID:
		// --orcid --dry-run fetches evidence but persists none (creators_audit.go),
		// so it is a preview and takes no lock (ADR-0005).
		if flags != nil && flags.dryRun {
			return false
		}
		orcid, err := commandBoolFlag(cmd, "orcid")
		return err == nil && orcid
	default:
		return false
	}
}

func commandBoolFlag(cmd *cobra.Command, name string) (bool, error) {
	if cmd == nil || cmd.Flags().Lookup(name) == nil {
		return false, fmt.Errorf("flag %q is unavailable", name)
	}
	return cmd.Flags().GetBool(name)
}

func wrapRootPersistentWriterLockPreRun(rootCmd *cobra.Command, flags *rootFlags) {
	original := rootCmd.PersistentPreRunE
	if original == nil {
		return
	}
	rootCmd.PersistentPreRunE = func(cmd *cobra.Command, args []string) (err error) {
		if err := applySelectedProfile(cmd, flags); err != nil {
			return err
		}
		if err := validateDeliverOutputTarget(cmd, flags); err != nil {
			return err
		}
		// A command that cannot preview rejects --dry-run before any lock is
		// taken, so a dry run never waits on, creates, or loses to a lock.
		if flags != nil && flags.dryRun {
			path := strings.TrimPrefix(cmd.CommandPath(), rootCmd.Name()+" ")
			if registryRejectsDryRun[path] {
				return usageErr(fmt.Errorf("%s cannot preview: --dry-run is not supported", path))
			}
		}
		mode, ok := installationWriterLockModeForCommand(rootCmd, cmd)
		if !ok || !shouldAcquireInstallationWriterLock(cmd, mode, flags) {
			return original(cmd, args)
		}
		lockPath, err := installationWriterLockPath(flags)
		if err != nil {
			return err
		}

		if heldWriterLockPath(cmd, lockPath) {
			return original(cmd, args)
		}
		// Acquire only after the command's own flag validation would pass.
		// Cobra runs PreRunE, ValidateRequiredFlags and ValidateFlagGroups
		// AFTER every PersistentPreRunE and BEFORE RunE (cobra command.go:999-1012),
		// and returns from execute() on failure. Acquiring first would therefore
		// strand the lock whenever validation fails -- `import --yes items` with no
		// --input is enough, since import is writerLockOnApply and marks --input
		// required -- because the release below is disarmed on success and RunE,
		// the other releaser, never runs. Validation is pure and idempotent, so
		// cobra re-running it costs nothing. No production command defines a
		// non-persistent PreRunE that could satisfy a required flag later, so
		// pre-checking here cannot report a failure cobra would not reach.
		// A leaf PreRunE that FAILS is a distinct hazard and is not pre-checked
		// here: it is not required to be pure, so running it twice is not free.
		// wrapInstallationWriterCommand wraps it to release the handoff instead.
		// Positional Args need no pre-check here: Cobra runs ValidateArgs before
		// any PersistentPreRunE (cobra command.go:968), so an Args failure
		// returns before this hook can acquire anything.
		if err := cmd.ValidateRequiredFlags(); err != nil {
			return err
		}
		if err := cmd.ValidateFlagGroups(); err != nil {
			return err
		}
		ownership, err := acquireWriterLockOwnership(cmd, lockPath, cmd.CommandPath())
		if err != nil {
			return err
		}
		// Record the handoff on the enclosing ExecuteRootInProcess execution so
		// the boundary can release it even if no phase wrapper below gets the
		// chance. finishWriterLockOwnership clears this again, so the backstop
		// only ever sees ownership that nothing else released.
		trackExecutionWriterLock(cmd, ownership)
		// original may panic during setup. On success, ownership release is
		// handed off to the RunE wrapper installed by wrapInstallationWriterCommand
		// (it holds the lock until the command body finishes). On error or panic
		// here, RunE never runs, so this defer is the only remaining chance to
		// release — and since the in-process MCP server recovers panics at
		// internal/mcp/cobratree/shellout.go and keeps serving requests, a leaked
		// lock here would wedge every later writer command. We do not recover the
		// panic ourselves; it must keep propagating unchanged.
		released := false
		defer func() {
			if !released {
				err = finishWriterLockOwnership(cmd, ownership, err)
			}
		}()
		if err = original(cmd, args); err != nil {
			return err
		}
		released = true
		return nil
	}
}

// installationWriterLockHandoff returns the installation-lock ownership that
// wrapRootPersistentWriterLockPreRun handed to this command body for release,
// or nil. The path comparison is load-bearing: the installation wrapper must
// never release an output-scope lock that the same command acquired. It reads
// only the top of the stack on purpose — finishWriterLockOwnership restores
// ownership.previous, so releasing anything but the innermost ownership would
// drop the locks nested above it.
func installationWriterLockHandoff(cmd *cobra.Command, flags *rootFlags) *writerLockOwnership {
	ownership := writerLockOwner(cmd)
	if ownership == nil || ownership.owner != cmd {
		return nil
	}
	lockPath, err := installationWriterLockPath(flags)
	if err != nil {
		// Fall through unhanded: withInstallationWriterLock reports the same error.
		return nil
	}
	if ownership.path != lockPath {
		return nil
	}
	return ownership
}

func wrapInstallationWriterCommand(cmd *cobra.Command, flags *rootFlags, operation string, mode writerLockMode) {
	wrap := func(run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) (err error) {
			if ownership := installationWriterLockHandoff(cmd, flags); ownership != nil {
				// run is caller-supplied and may panic; defer keeps the release
				// happening on that path too. See withPathWriterLock for why this
				// defer is load-bearing (the in-process MCP server recovers panics
				// and keeps running, so a leaked lock here would wedge every later
				// writer command). The panic itself is left to propagate.
				defer func() {
					err = finishWriterLockOwnership(cmd, ownership, err)
				}()
				err = run(cmd, args)
				return err
			}
			if !shouldAcquireInstallationWriterLock(cmd, mode, flags) {
				return run(cmd, args)
			}
			return withInstallationWriterLock(cmd, flags, operation, func() error {
				return run(cmd, args)
			})
		}
	}
	// Cobra runs a leaf's PreRunE AFTER every PersistentPreRunE and BEFORE
	// RunE (cobra command.go:999-1012), and returns from execute() when it
	// fails — so the RunE wrapper above, the only other releaser of a handed-off
	// ownership, never runs. Releasing here is what keeps that phase from
	// stranding the installation lock for the rest of a zotio-mcp server's life.
	// A nil error must leave the lock held: RunE is still to come.
	// No production command reaches this release today: the two leaf PreRunE
	// validators (`creators rename`, `searches materialize`) also run earlier,
	// through validateCommandUsage inside the root pre-run, where a failure
	// releases the lock before the leaf PreRunE runs. This covers any leaf
	// PreRunE that is not mirrored there.
	wrapPreRun := func(run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) (err error) {
			completed := false
			// run may panic; the in-process MCP server recovers panics and keeps
			// serving, so this release must happen on that path too. The panic
			// itself keeps propagating.
			defer func() {
				if completed && err == nil {
					return
				}
				if ownership := installationWriterLockHandoff(cmd, flags); ownership != nil {
					err = finishWriterLockOwnership(cmd, ownership, err)
				}
			}()
			err = run(cmd, args)
			completed = true
			return err
		}
	}
	// Cobra's own precedence: PreRun is called only when PreRunE is nil.
	// Promoting it to the equivalent PreRunE form changes no user-visible
	// behavior and lets one wrapper cover both shapes.
	if cmd.PreRunE != nil {
		cmd.PreRunE = wrapPreRun(cmd.PreRunE)
	} else if cmd.PreRun != nil {
		preRun := cmd.PreRun
		cmd.PreRun = nil
		cmd.PreRunE = wrapPreRun(func(cmd *cobra.Command, args []string) error {
			preRun(cmd, args)
			return nil
		})
	}

	if cmd.RunE != nil {
		cmd.RunE = wrap(cmd.RunE)
	}

	if cmd.Run != nil {
		run := cmd.Run
		// Cobra's Run callback cannot return an acquisition failure. Promote it
		// to the equivalent RunE form so a busy writer still reports exit 9;
		// command use, flags, annotations, and user-visible behavior are unchanged.
		cmd.Run = nil
		cmd.RunE = func(cmd *cobra.Command, args []string) (err error) {
			if ownership := installationWriterLockHandoff(cmd, flags); ownership != nil {
				// run never returns an error, but it may still panic; defer keeps
				// the release happening on that path. See withPathWriterLock for
				// why this defer is load-bearing.
				defer func() {
					err = finishWriterLockOwnership(cmd, ownership, err)
				}()
				run(cmd, args)
				return nil
			}
			if !shouldAcquireInstallationWriterLock(cmd, mode, flags) {
				run(cmd, args)
				return nil
			}
			return withInstallationWriterLock(cmd, flags, operation, func() error {
				run(cmd, args)
				return nil
			})
		}
	}
}
