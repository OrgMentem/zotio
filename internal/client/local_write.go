// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// LocalWrite makes a client write through the Zotero 10 local API instead of
// the Web API. Reads and writes then share BaseURL, so every version
// precondition comes from the plane the write lands on. Object versions of the
// local API belong to one Zotero database and mean nothing to the Web API or
// to another instance; ServerID names that database, and Zotero refuses a
// request that carries another one.
type LocalWrite struct {
	ServerID string
	// Key is the local key from POST /api/local/authorize, never the
	// zotero.org key. It is empty until the user has granted access; reads
	// work without it.
	Key string
}

// ServerIDHeader names the Zotero database a local API request is meant for.
const ServerIDHeader = "Zotero-Server-ID"

// LocalWriteProblem says why the local API could not take a write.
type LocalWriteProblem int

const (
	LocalWriteKeyMissing LocalWriteProblem = iota
	LocalWriteKeyRejected
	LocalWriteServerChanged
)

// LocalWriteError is a local-write setup failure. It replaces the raw HTTP
// error: the wrong-server answer is an HTTP 412, which every caller would
// otherwise report as a version conflict.
type LocalWriteError struct {
	Problem LocalWriteProblem
	Detail  string
}

func (e *LocalWriteError) Error() string {
	switch e.Problem {
	case LocalWriteKeyMissing:
		return "Zotero has not granted zotio write access on this machine: run zotio auth local"
	case LocalWriteKeyRejected:
		return "Zotero refused the stored local key: run zotio auth local again (" + e.Detail + ")"
	default:
		return "a different Zotero database answered during this command, so nothing more was sent to it: check which Zotero profile is open, then run the command again (" + e.Detail + ")"
	}
}

// refuse stops a write that cannot be authorized before it is sent.
func (l *LocalWrite) refuse(method string, dryRun bool) error {
	if l == nil || dryRun || l.Key != "" || !isMutatingMethod(method) {
		return nil
	}
	return &LocalWriteError{Problem: LocalWriteKeyMissing}
}

// setHeaders identifies the database on every request and authorizes writes.
// It runs after the cloud key was removed from the request.
func (l *LocalWrite) setHeaders(req *http.Request) {
	if l == nil || !trustedZoteroBaseURL(req.URL) || shouldSendZoteroAuth(req.URL) {
		return
	}
	req.Header.Set(ServerIDHeader, l.ServerID)
	if isMutatingMethod(req.Method) {
		req.Header.Set("Zotero-API-Key", l.Key)
	}
}

// translate recognizes the answers that concern the setup, not the object.
func (l *LocalWrite) translate(apiErr *APIError) error {
	if l == nil {
		return nil
	}
	switch {
	case apiErr.StatusCode == http.StatusUnauthorized:
		return &LocalWriteError{Problem: LocalWriteKeyRejected, Detail: apiErr.Error()}
	case apiErr.StatusCode == http.StatusPreconditionFailed && strings.Contains(apiErr.Body, ServerIDHeader):
		return &LocalWriteError{Problem: LocalWriteServerChanged, Detail: apiErr.Body}
	}
	return nil
}

// completeKeyedItems gives /items?itemKey=...&includeTrashed=1 the answer that
// the Web API gives: the named items and no others. The desktop leaves out items
// in the trash, so a planner would report them as missing. It also adds the
// children of the named items, and these can push named items off the page.
func (c *Client) completeKeyedItems(ctx context.Context, base, method, path string, params map[string]string, body []byte, header http.Header) ([]byte, http.Header, error) {
	if c.LocalWrite == nil || method != http.MethodGet || path != "/items" || params["itemKey"] == "" || params["includeTrashed"] != "1" {
		return body, header, nil
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(body, &rows); err != nil {
		return body, header, nil //nolint:nilerr // The caller reports a body that is no list.
	}
	listed := make(map[string]json.RawMessage, len(rows))
	for _, row := range rows {
		var item struct {
			Key string `json:"key"`
		}
		if json.Unmarshal(row, &item) == nil {
			listed[item.Key] = row
		}
	}
	named := make([]json.RawMessage, 0, len(rows))
	seen := make(map[string]bool)
	for _, key := range strings.Split(params["itemKey"], ",") {
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		row, ok := listed[key]
		if !ok {
			item, _, _, err := c.doRequestOnBase(ctx, base, method, "/items/"+key, nil, nil, nil)
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
				continue
			}
			if err != nil {
				return nil, nil, fmt.Errorf("reading item %s: %w", key, err)
			}
			row = item
		}
		named = append(named, row)
	}
	completed, err := json.Marshal(named)
	if err != nil {
		return nil, nil, err
	}
	header = header.Clone()
	header.Set("Total-Results", strconv.Itoa(len(named)))
	return completed, header, nil
}
