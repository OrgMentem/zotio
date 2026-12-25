// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

// refusingWritePlane answers every read with one item and one collection, and
// every write with status. A batched write is refused element by element
// inside an HTTP 200 when elements is set.
func refusingWritePlane(t *testing.T, status int, elements, trashed bool) {
	t.Helper()
	fastRetryBackoff(t)
	deleted := 0
	if trashed {
		deleted = 1
	}
	item := fmt.Sprintf(`{"key":"ITEMAAA2","version":7,"meta":{},"data":{"key":"ITEMAAA2","version":7,"itemType":"book","title":"T","deleted":%d,"tags":[{"tag":"old"}],"collections":["CLCTAB23"]}}`, deleted)
	coll := `{"key":"CLCTAB24","version":7,"meta":{"numItems":0,"numCollections":0},"data":{"key":"CLCTAB24","version":7,"name":"Target","parentCollection":false}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			if elements {
				var body []json.RawMessage
				_ = json.NewDecoder(r.Body).Decode(&body)
				failed := map[string]any{}
				for i := range body {
					failed[fmt.Sprint(i)] = map[string]any{"code": status, "message": "refused"}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"successful": map[string]any{}, "success": map[string]any{}, "unchanged": map[string]any{}, "failed": failed})
				return
			}
			if status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "0")
			}
			http.Error(w, "refused", status)
			return
		}
		w.Header().Set("Last-Modified-Version", "7")
		path := strings.TrimPrefix(r.URL.Path, "/users/0")
		switch {
		case strings.HasPrefix(path, "/items/"):
			_, _ = fmt.Fprint(w, item)
		case strings.HasPrefix(path, "/items"):
			w.Header().Set("Total-Results", "1")
			_, _ = fmt.Fprint(w, "["+item+"]")
		case strings.HasPrefix(path, "/collections/") && strings.Count(path, "/") == 2:
			_, _ = fmt.Fprint(w, coll)
		case path == "/collections":
			w.Header().Set("Total-Results", "1")
			_, _ = fmt.Fprint(w, "["+coll+"]")
		default:
			w.Header().Set("Total-Results", "0")
			_, _ = fmt.Fprint(w, "[]")
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_API_KEY", "synthetic-key")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
}

type refusedWriteCase struct {
	name    string
	new     func(*rootFlags) *cobra.Command
	args    []string
	trashed bool
}

func runRefusedWrite(t *testing.T, tc refusedWriteCase) (mutation.Envelope, error) {
	t.Helper()
	cmd := tc.new(&rootFlags{asJSON: true, yes: true, allowDestructive: true, maxChanges: -1})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(tc.args)
	err := cmd.Execute()
	var env mutation.Envelope
	if decodeErr := json.Unmarshal(out.Bytes(), &env); decodeErr != nil {
		t.Fatalf("decode %q: %v (command error %v)", out.String(), decodeErr, err)
	}
	return env, err
}

// The exit code of a refused write depends on the refusal, not on the command.
func TestRefusedWriteExitCodeIsUniform(t *testing.T) {
	commands := []refusedWriteCase{
		{name: "items delete", new: newItemsDeleteCmd, args: []string{"ITEMAAA2"}},
		{name: "items restore", new: newItemsRestoreCmd, args: []string{"ITEMAAA2"}, trashed: true},
		{name: "items update", new: newItemsUpdateCmd, args: []string{"ITEMAAA2", "--title", "x"}},
		{name: "items move", new: newItemsMoveCmd, args: []string{"ITEMAAA2", "--to", "CLCTAB24"}},
		{name: "items add-to-collection", new: newItemsAddToCollectionCmd, args: []string{"ITEMAAA2", "--collection-name", "Target"}},
		{name: "items tags add", new: newItemsTagsCmd, args: []string{"add", "ITEMAAA2", "--tag", "new"}},
		{name: "items tags remove", new: newItemsTagsCmd, args: []string{"remove", "ITEMAAA2", "--tag", "old"}},
		{name: "items tags add --batch", new: newItemsTagsCmd, args: []string{"add", "ITEMAAA2", "--tag", "new", "--batch"}},
		{name: "tags delete", new: newTagsDeleteCmd, args: []string{"old"}},
		{name: "tags rename", new: newTagsRenameCmd, args: []string{"--from", "old", "--to", "new"}},
		{name: "collections delete", new: newCollectionsDeleteCmd, args: []string{"CLCTAB24"}},
		{name: "collections move", new: newCollectionsMoveCmd, args: []string{"CLCTAB24", "--to", "root"}},
		{name: "collections update", new: newCollectionsUpdateCmd, args: []string{"CLCTAB24", "--name", "New"}},
	}
	for status, want := range map[int]int{
		http.StatusBadRequest:         2,
		http.StatusForbidden:          4,
		http.StatusNotFound:           3,
		http.StatusConflict:           5,
		http.StatusPreconditionFailed: 1,
		http.StatusTooManyRequests:    7,
	} {
		for _, tc := range commands {
			if status == http.StatusPreconditionFailed && strings.HasSuffix(tc.name, "--batch") {
				continue // a 412 for the whole request names no item's version: exit 5
			}
			t.Run(fmt.Sprintf("%s/%d", tc.name, status), func(t *testing.T) {
				refusingWritePlane(t, status, false, tc.trashed)
				env, err := runRefusedWrite(t, tc)
				if ExitCode(err) != want {
					t.Fatalf("exit = %d, want %d; err = %v", ExitCode(err), want, err)
				}
				if env.OK || env.Result == nil || env.Result.Summary.Applied != 0 {
					t.Fatalf("envelope = %+v, want a failed run with its result", env)
				}
				if status == http.StatusForbidden && !strings.Contains(err.Error(), "hint:") {
					t.Fatalf("error = %q, want the key-permission hint", err)
				}
			})
		}
	}
}

// An element refused inside an HTTP 200 batch has the same class as a refused
// request, and a 412 element stays a conflict.
func TestRefusedBatchElementExitCode(t *testing.T) {
	record := filepath.Join(t.TempDir(), "in.bib")
	writeTestFile(t, record, "@book{a,\n  title = {T}\n}\n")
	jsonl := filepath.Join(t.TempDir(), "in.jsonl")
	writeTestFile(t, jsonl, `{"itemType":"book","title":"T"}`+"\n")
	commands := []refusedWriteCase{
		{name: "items tags add --batch", new: newItemsTagsCmd, args: []string{"add", "ITEMAAA2", "--tag", "new", "--batch"}},
		{name: "tags delete --batch", new: newTagsDeleteCmd, args: []string{"old", "--batch"}},
		{name: "collections create", new: newCollectionsCreateCmd, args: []string{"--name", "New"}},
		{name: "items create", new: newItemsCreateCmd, args: []string{"--items", `[{"itemType":"book","title":"T"}]`}},
		{name: "import file", new: newImportFileCmd, args: []string{record}},
		{name: "import", new: newImportCmd, args: []string{"items", "--input", jsonl}},
	}
	for status, want := range map[int]int{http.StatusForbidden: 4, http.StatusConflict: 5, http.StatusPreconditionFailed: 1} {
		for _, tc := range commands {
			t.Run(fmt.Sprintf("%s/%d", tc.name, status), func(t *testing.T) {
				refusingWritePlane(t, status, true, false)
				if _, err := runRefusedWrite(t, tc); ExitCode(err) != want {
					t.Fatalf("exit = %d, want %d; err = %v", ExitCode(err), want, err)
				}
			})
		}
	}
}

func TestClassifyRefusedWrites(t *testing.T) {
	answer := func(status int) error {
		return &client.APIError{Method: "PATCH", Path: "/items/K", StatusCode: status, Body: "refused"}
	}
	dial := &url.Error{Op: "Get", URL: "https://example.org/a.pdf", Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}
	type outcome struct {
		status string
		reason any
		err    error
	}
	applied := outcome{status: "applied"}
	failed := func(err error) outcome { return outcome{status: "failed", err: err} }
	for _, tc := range []struct {
		name string
		ops  []outcome
		stop bool // fail fast
		want int
	}{
		{name: "same class", ops: []outcome{failed(answer(403)), failed(answer(401))}, want: 4},
		{name: "not attempted ops do not count", ops: []outcome{failed(answer(403)), applied}, stop: true, want: 4},
		{name: "mixed classes", ops: []outcome{failed(answer(403)), failed(answer(404))}, want: 1},
		{name: "one failure without a class", ops: []outcome{failed(answer(403)), failed(errors.New("local"))}, want: 1},
		{name: "one failure without an error", ops: []outcome{failed(answer(403)), {status: "failed", reason: "x"}}, want: 1},
		{name: "refusal beside a conflict", ops: []outcome{failed(answer(403)), {status: "conflict", err: answer(412)}}, want: 1},
		{name: "partial run", ops: []outcome{applied, failed(answer(403))}, want: 13},
		{name: "applied beside a conflict", ops: []outcome{applied, {status: "conflict", err: answer(412)}}, want: 1},
		{name: "part of the op landed", ops: []outcome{{status: "failed", reason: map[string]any{"committed": true}, err: answer(429)}}, want: 1},
		{name: "unanswered write", ops: []outcome{{status: "failed", reason: map[string]any{"committed": true}, err: &client.AmbiguousWriteError{Method: "PATCH", Path: "/items/K", Attempts: 1, Err: errors.New("reset")}}}, want: 5},
		{name: "canceled", ops: []outcome{failed(&client.AmbiguousWriteError{Method: "PATCH", Path: "/items/K", Attempts: 1, Err: context.Canceled})}, want: 1},
		{name: "another service unreachable", ops: []outcome{failed(fmt.Errorf("downloading PDF: %w", dial))}, want: 1},
		{name: "local precondition, nothing sent", ops: []outcome{failed(preconditionErr(errors.New("local")))}, want: 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := make([]mutation.Op, len(tc.ops))
			for i, o := range tc.ops {
				ops[i] = mutation.Op{ID: fmt.Sprint(i), Key: "K", Kind: "item_update", Changes: []mutation.Change{{Field: "title", Add: "x"}},
					Apply: func() (string, any, error) { return o.status, o.reason, o.err }}
			}
			_, err := runMutation(t.Context(), &rootFlags{yes: true, maxChanges: -1, continueOnError: !tc.stop}, "test", ops)
			if ExitCode(err) != tc.want {
				t.Fatalf("exit = %d, want %d; err = %v", ExitCode(err), tc.want, err)
			}
			if !errors.Is(err, mutation.ErrIncomplete) {
				t.Fatalf("err = %v, want mutation.ErrIncomplete kept in the chain", err)
			}
			if first := tc.ops[0].err; first != nil && !errors.Is(err, first) {
				t.Fatalf("err = %v, want the first failed write named", err)
			}
		})
	}
}
