// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

// batchRefusalError is one or more elements Zotero refused inside an HTTP 200
// batch response. codes holds their per-element HTTP codes, which have no
// client.APIError of their own.
type batchRefusalError struct {
	msg   string
	codes []int
}

func (e *batchRefusalError) Error() string { return e.msg }

func batchRefusal(msg string, codes ...int) error {
	return &batchRefusalError{msg: msg, codes: codes}
}

// refusedWriteError names the failed write in place of the engine's generic
// text and keeps both in the chain: callers still match mutation.ErrIncomplete.
type refusedWriteError struct{ cause, engine error }

func (e *refusedWriteError) Error() string   { return e.cause.Error() }
func (e *refusedWriteError) Unwrap() []error { return []error{e.engine, e.cause} }

// classifyRefusedWrites gives an incomplete run the exit code of its failed
// writes. runErr is classifyMutationErr's answer and applyErrs the error each
// op's Apply returned, in op order. A run where nothing applied and every
// failure has the same HTTP class exits with that class. A conflict, mixed
// classes and a failure Zotero did not answer for keep exit 1; a partial run
// keeps exit 13. The error text is always the first failed write's own.
func classifyRefusedWrites(env mutation.Envelope, runErr error, applyErrs []error, flags *rootFlags) error {
	if env.Result == nil || !errors.Is(runErr, mutation.ErrIncomplete) {
		return runErr
	}
	class := 0
	var cause error
	for i, item := range env.Result.Items {
		if i >= len(applyErrs) || (item.Status != "failed" && item.Status != "conflict") {
			continue
		}
		code, shown := writeFailureClass(item, applyErrs[i], flags)
		if cause == nil {
			cause = shown
		}
		if class == 0 {
			class = code
		} else if class != code {
			class = 1
		}
	}
	if cause == nil {
		return runErr
	}
	code := ExitCode(runErr)
	if env.Result.Summary.Applied == 0 && class != 0 {
		code = class
	}
	return &cliError{code: code, err: &refusedWriteError{cause: cause, engine: runErr}}
}

// batchRunErr adds what only the batch updater knows: a response that proves no
// item's outcome. A refused or unanswered request is already each item's own
// error, so runErr has its class.
func batchRunErr(runErr, batchErr error, flags *rootFlags) error {
	if batchErr == nil || isZoteroWriteFailure(batchErr) {
		return runErr
	}
	return preferApplyErr(runErr, classifyAPIError(batchErr, flags))
}

// writeFailureClass returns the exit code one failed op stands for, 1 when it
// has no HTTP class, and the error to show for it.
func writeFailureClass(item mutation.ResultItem, err error, flags *rootFlags) (int, error) {
	if err == nil {
		return 1, nil
	}
	var local *cliError
	if errors.As(err, &local) && local.code == 9 && !isZoteroWriteFailure(err) && !mutation.OpLanded(item) {
		return local.code, err // a local precondition stopped the write before it was sent
	}
	if !isZoteroWriteFailure(err) || item.Status == "conflict" && mutation.OpLanded(item) {
		// Not Zotero's answer, or a conflict whose text already says what may
		// have landed: classifyAPIError would add the wrong hint and cut it.
		return 1, err
	}
	var refused *batchRefusalError
	if errors.As(err, &refused) {
		code := refused.codes[0]
		for _, other := range refused.codes[1:] {
			if other != code {
				return 1, err
			}
		}
		shown := classifyAPIError(fmt.Errorf("%w (HTTP %d)", err, code), flags)
		if item.Status == "conflict" || code == http.StatusPreconditionFailed || code == http.StatusPreconditionRequired {
			return 1, shown // a lost or missing version precondition is a conflict
		}
		return ExitCode(shown), shown
	}
	shown := classifyAPIError(err, flags)
	ambiguous := client.IsAmbiguousWriteError(err)
	switch {
	case item.Status == "conflict", errors.Is(err, context.Canceled):
		return 1, shown
	case !ambiguous && mutation.OpLanded(item):
		// Part of this op reached the library, so "fix the key" or "wait and
		// retry" would invite a duplicate. An ambiguous write is exit 5, whose
		// text says to check the library first.
		return 1, shown
	}
	return ExitCode(shown), shown
}

// isZoteroWriteFailure reports whether err is the Zotero API's answer, or the
// API client's failure to get one. A provider lookup, a PDF download or the
// desktop connector failing is neither.
func isZoteroWriteFailure(err error) bool {
	var (
		answer   *client.APIError
		element  *batchRefusalError
		redirect *client.LibraryRedirectError
		key      *keyMetadataStatusError
	)
	return errors.As(err, &answer) || errors.As(err, &element) || errors.As(err, &redirect) || errors.As(err, &key) ||
		client.IsAmbiguousWriteError(err) || client.IsTransportError(err)
}
