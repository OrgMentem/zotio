// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Local record of write tokens that Zotero spent on a create it refused in full.
//
// Zotero remembers a write token for 12 hours whenever the request ends with
// HTTP 200, also when it refused every object. The token is a pure function of
// the input, so repeating a refused create would be answered 412 although
// nothing was created. This record moves such a repeat to the next token
// generation.
//
// Only an answer that attributes a refusal to every object advances the
// generation. A 412, a lost response, a 5xx or a partial failure never does:
// each can follow a commit, and a new token would then create duplicates.
//
// Concurrency (ADR-0005): this is load-mutate-publish installation state. The
// commands that create items hold the installation writer lock for their whole
// apply run, so the record takes no lock of its own.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"zotio/internal/cliutil"
)

const (
	refusedCreateTokensFile    = "refused-create-tokens.json"
	refusedCreateTokensVersion = 1
	// refusedCreateTokenTTL runs from the last time a generation was sent. It
	// must outlast Zotero's 12 hours: if a record expired first, a repeat would
	// fall back to generation 0, which Zotero has forgotten, while a later
	// generation may have committed without an answer. The margin covers a slow
	// request and clock differences.
	refusedCreateTokenTTL = 24 * time.Hour
)

// refusedCreateTokensNow is a seam for expiry tests.
var refusedCreateTokensNow = time.Now

type refusedCreateToken struct {
	// Generation is the token generation the next request must send.
	Generation int       `json:"generation"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type refusedCreateTokens struct {
	Version int                           `json:"version"`
	Tokens  map[string]refusedCreateToken `json:"tokens"`
}

func refusedCreateTokensPath() (string, error) {
	dir, err := cliutil.KindDir(cliutil.PathKindState)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, refusedCreateTokensFile), nil
}

// loadRefusedCreateTokens returns the unexpired records. A missing file is an
// empty record. An unusable one is an error, not an empty record: it may hold
// the generation of a create that committed without an answer.
func loadRefusedCreateTokens(path string) (map[string]refusedCreateToken, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- fixed name in zotio's state directory
	if errors.Is(err, os.ErrNotExist) {
		return map[string]refusedCreateToken{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the record of refused creates: %w", err)
	}
	var file refusedCreateTokens
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("the record of refused creates at %s is damaged: %w", path, err)
	}
	if file.Version != refusedCreateTokensVersion {
		return nil, fmt.Errorf("the record of refused creates at %s has unsupported version %d", path, file.Version)
	}
	live := make(map[string]refusedCreateToken, len(file.Tokens))
	for id, record := range file.Tokens {
		if record.Generation > 0 && refusedCreateTokensNow().Sub(record.UpdatedAt) < refusedCreateTokenTTL {
			live[id] = record
		}
	}
	return live, nil
}

func saveRefusedCreateToken(path string, tokens map[string]refusedCreateToken, id string, generation int) error {
	tokens[id] = refusedCreateToken{Generation: generation, UpdatedAt: refusedCreateTokensNow().UTC()}
	data, err := json.Marshal(refusedCreateTokens{Version: refusedCreateTokensVersion, Tokens: tokens})
	if err != nil {
		return err
	}
	return cliutil.AtomicWriteDurableFile(path, data, 0o600, 0o700)
}

// createRefusedInFull reports whether a 2xx answer proves that Zotero created
// none of the submitted objects. A failure naming a different key does not
// prove that Zotero refused the requested object at that index.
func createRefusedInFull(data []byte, body []map[string]any) bool {
	var receipts batchReceipts
	if len(body) == 0 || receipts.decode(data, len(body)) != nil || len(receipts.Failed) != len(body) {
		return false
	}
	for i, object := range body {
		failure := decodeBatchWriteFailure(receipts.Failed[strconv.Itoa(i)])
		if key, _ := object["key"].(string); key != "" && failure.Key != "" && failure.Key != key {
			return false
		}
		if failure.Malformed || failure.Code < 400 || failure.Code >= 500 {
			return false
		}
	}
	return true
}

type createTokenPoster interface {
	PostWithHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, error)
}

// postCreateBatch sends one unkeyed create batch under the write token derived
// from baseToken. It sends the first generation that no fully refused answer
// has spent, so a refused create can be repeated at once while every other
// repeat still replays its token.
func postCreateBatch(poster createTokenPoster, path string, body []map[string]any, baseToken string) (json.RawMessage, int, error) {
	return postRepeatableCreateBatch(poster, path, body, baseToken, true)
}

// postRepeatableCreateBatch is postCreateBatch for a batch whose full refusal
// is recorded only if repeatable is set.
func postRepeatableCreateBatch(poster createTokenPoster, path string, body []map[string]any, baseToken string, repeatable bool) (json.RawMessage, int, error) {
	send := func(generation int) (json.RawMessage, int, error) {
		return poster.PostWithHeaders(path, body, map[string]string{"Zotero-Write-Token": writeTokenGeneration(baseToken, generation)})
	}
	scoped, ok := poster.(interface{ WriteTokenScope() (string, error) })
	if !ok {
		return send(0)
	}
	scope, err := scoped.WriteTokenScope()
	if err != nil {
		return nil, 0, err
	}
	if scope == "" {
		return send(0)
	}
	recordPath, err := refusedCreateTokensPath()
	if err != nil {
		return nil, 0, preconditionErr(fmt.Errorf("resolving the state directory: %w", err))
	}
	tokens, err := loadRefusedCreateTokens(recordPath)
	if err != nil {
		return nil, 0, preconditionErr(fmt.Errorf("%w; nothing was sent: check Zotero for items created in the last 24 hours, then remove the file and re-run", err))
	}
	id := sha256hex(scope + "\x00" + baseToken)
	generation := tokens[id].Generation
	if generation > 0 {
		// Restart the lifetime before sending, so the record outlives this
		// token even when the answer is lost.
		if err := saveRefusedCreateToken(recordPath, tokens, id, generation); err != nil {
			return nil, 0, preconditionErr(fmt.Errorf("updating the record of refused creates, nothing was sent: %w", err))
		}
	}
	data, status, err := send(generation)
	if repeatable && err == nil && status >= http.StatusOK && status < http.StatusMultipleChoices && createRefusedInFull(data, body) {
		if saveErr := saveRefusedCreateToken(recordPath, tokens, id, generation+1); saveErr != nil {
			fmt.Fprintf(os.Stderr, "warning: Zotero refused this create in full, but that could not be recorded, so repeating it within 12 hours will be refused: %v\n", saveErr)
		}
	}
	return data, status, err
}
