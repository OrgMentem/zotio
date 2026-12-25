// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
)

// exitInterrupted is the exit code of a run its user stopped: 128+SIGINT, what
// a shell reports for a command killed by Ctrl-C. SIGTERM and SIGHUP cancel the
// same context and share it.
const exitInterrupted = 130

// interruptedErr gives an error that carries the cancellation of ctx the
// interrupted exit code. Two verdicts outrank it, because the caller must act
// on them before a retry: a write that landed in part (13), and a landed write
// the journal could not record (9). ctx must be the caller's own context, so an
// internal cancellation, such as a worker stopped by its sibling's failure, is
// never reported as the user's.
func interruptedErr(ctx context.Context, err error) error {
	if err == nil || ctx == nil || !errors.Is(ctx.Err(), context.Canceled) || !errors.Is(err, context.Canceled) {
		return err
	}
	switch ExitCode(err) {
	case 9, 13, exitInterrupted:
		return err
	}
	return &cliError{code: exitInterrupted, err: err}
}

// withCancelCause adds the cancellation of ctx to an error that reports what
// the cancellation broke without naming it.
func withCancelCause(ctx context.Context, err error) error {
	if err == nil || ctx == nil || !errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return err
	}
	return fmt.Errorf("%w: %w", err, ctx.Err())
}

// inputFileErr makes a file or directory the user named, and that does not
// exist, a usage error. Any other read failure keeps its code.
func inputFileErr(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return usageErr(err)
	}
	return err
}

// providerErr makes a metadata provider that gave no usable answer an upstream
// error. A typed error, such as not found or rate limited, keeps its code.
func providerErr(err error) error {
	var typed *cliError
	if err == nil || errors.As(err, &typed) {
		return err
	}
	return apiErr(err)
}
