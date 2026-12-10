// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/config"
	"zotio/internal/connector"
	"zotio/internal/mutation"
)

func itemsCreateWebTestInput(n int) string {
	items := make([]map[string]string, n)
	for i := range items {
		// The first two full chunks have identical bodies.
		items[i] = map[string]string{"itemType": "book", "title": strconv.Itoa(i % 50)}
	}
	body, _ := json.Marshal(items)
	return string(body)
}

func itemsCreateWebTestKey(i int) string {
	const digits = "23456789"
	return fmt.Sprintf("ITEMK%c%c%c", digits[i/64], digits[i/8%8], digits[i%8])
}

type itemsCreateWebTestReply struct {
	start, size int
	status      int
	body        string
	retryAfter  string
	refuseRetry bool
}

func fakeItemsCreateWeb(t *testing.T, path string, replies []itemsCreateWebTestReply) <-chan string {
	t.Helper()
	var requests atomic.Int32
	tokens := make(chan string, len(replies))
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(requests.Add(1)) - 1
		if r.Method != http.MethodPost || r.URL.Path != path || i >= len(replies) {
			t.Errorf("unexpected request %d: %s %s", i+1, r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		reply := replies[i]
		if reply.retryAfter != "" {
			w.Header().Set("Retry-After", reply.retryAfter)
		}
		if reply.refuseRetry {
			// Close the listener, not this request's accepted connection.
			// The client reads the full rejection, then has to dial again.
			w.Header().Set("Connection", "close")
			if err := srv.Listener.Close(); err != nil {
				t.Errorf("close listener before retry: %v", err)
			}
		}
		tokens <- r.Header.Get("Zotero-Write-Token")
		var items []map[string]any
		if err := json.NewDecoder(r.Body).Decode(&items); err != nil || len(items) != reply.size {
			t.Errorf("request %d sent %d objects, want %d (decode error: %v)", i+1, len(items), reply.size, err)
			http.Error(w, "incorrect batch size", http.StatusRequestEntityTooLarge)
			return
		}
		for j, item := range items {
			if want := strconv.Itoa((reply.start + j) % 50); item["title"] != want {
				t.Errorf("request %d object %d title = %q, want %q", i+1, j, item["title"], want)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if reply.status != 0 {
			w.WriteHeader(reply.status)
			_, _ = w.Write([]byte(reply.body))
			return
		}
		keys := make(map[string]string, len(items))
		for j := range items {
			keys[strconv.Itoa(j)] = itemsCreateWebTestKey(reply.start + j)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": keys})
	})
	srv.Start()
	t.Cleanup(func() {
		srv.Close()
		if n := int(requests.Load()); n != len(replies) {
			t.Errorf("requests = %d, want %d", n, len(replies))
		}
	})
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	return tokens
}

func TestItemsCreateWebChunksAndReplaysTokens(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	withJournal(t)
	chunks := []itemsCreateWebTestReply{{start: 0, size: 50}, {start: 50, size: 50}, {start: 100, size: 20}}
	tokens := fakeItemsCreateWeb(t, "/groups/2468/items", slices.Concat(chunks, chunks))
	input := itemsCreateWebTestInput(120)
	var first [3]string
	for run := range 2 {
		flags := &rootFlags{asJSON: true, yes: true, via: "web", group: "2468", maxChanges: -1}
		env, err := runKeyed(t, newItemsCreateCmd(flags), input, "--stdin")
		if err != nil || !env.OK || env.Result == nil || env.Result.Summary.Applied != 120 || len(env.Result.Items) != 120 {
			t.Fatalf("run %d: result = %+v, error = %v; want 120 applied", run+1, env.Result, err)
		}
		for i, item := range env.Result.Items {
			if want := itemsCreateWebTestKey(i); item.Status != "applied" || item.Key != want {
				t.Errorf("run %d result %d = %+v, want applied with key %s", run+1, i, item, want)
			}
		}
		for i := range first {
			select {
			case token := <-tokens:
				if run == 0 {
					if token == "" || slices.Contains(first[:i], token) {
						t.Errorf("chunk %d token = %q, want a new non-empty token", i+1, token)
					}
					first[i] = token
				} else if token != first[i] {
					t.Errorf("chunk %d replay token = %q, want %q", i+1, token, first[i])
				}
			default:
				t.Fatalf("run %d did not send chunk %d", run+1, i+1)
			}
		}
		entry, err := mutation.ReadEntry(helpersTestJournalDir(t), journalRunID(t, env))
		if err != nil {
			t.Fatal(err)
		}
		inverse, refused := mutation.InverseOps(entry)
		if len(inverse) != 120 || len(refused) != 0 {
			t.Fatalf("undo plan has %d operations and %d refusals; want 120 operations and no refusals", len(inverse), len(refused))
		}
		for i, op := range inverse {
			if want := itemsCreateWebTestKey(i); op.Key != want {
				t.Errorf("undo operation %d targets %q, want %q", i, op.Key, want)
			}
		}
	}
}

func TestItemsCreateWebChunkFailures(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status        int
		continueRun   bool
		maxFailures   int
		lastSent      bool
		middleOutcome string
		exit          int
	}{
		{"rejected fail-fast", http.StatusRequestEntityTooLarge, false, 0, false, "failed", 13},
		{"rejected continue", http.StatusRequestEntityTooLarge, true, 0, true, "failed", 13},
		{"rejected failure limit", http.StatusRequestEntityTooLarge, true, 2, false, "failed", 13},
		{"server error fail-fast", http.StatusInternalServerError, false, 0, false, "conflict", 13},
		{"server error continue", http.StatusInternalServerError, true, 0, true, "conflict", 1},
		{"non-envelope continue", http.StatusOK, true, 0, true, "conflict", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helpersTestIsolateConfigEnv(t)
			fastRetryBackoff(t)
			replies := []itemsCreateWebTestReply{{start: 0, size: 50}}
			bad := itemsCreateWebTestReply{start: 50, size: 50, status: tc.status, body: `{"error":"simulated error"}`}
			replies = append(replies, bad)
			if tc.status == http.StatusInternalServerError {
				replies = append(replies, bad, bad, bad) // the client retries this token three times
			}
			if tc.lastSent {
				replies = append(replies, itemsCreateWebTestReply{start: 100, size: 20})
			}
			fakeItemsCreateWeb(t, "/users/0/items", replies)
			flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1, continueOnError: tc.continueRun, maxFailures: tc.maxFailures}
			env, err := runKeyed(t, newItemsCreateCmd(flags), itemsCreateWebTestInput(120), "--stdin")
			if err == nil || ExitCode(err) != tc.exit || env.OK || env.Result == nil || len(env.Result.Items) != 120 {
				t.Fatalf("result = %+v, error = %v (exit %d), want 120 outcomes and exit %d", env.Result, err, ExitCode(err), tc.exit)
			}
			if tc.middleOutcome == "conflict" && !strings.Contains(err.Error(), "input indexes 50-99") {
				t.Errorf("diagnostic %q does not identify which input records are uncertain", err)
			}
			for i, item := range env.Result.Items {
				switch {
				case i < 50 || (i >= 100 && tc.lastSent):
					if want := itemsCreateWebTestKey(i); item.Status != "applied" || item.Key != want {
						t.Errorf("item %d = %+v, want applied with key %s", i, item, want)
					}
				case i >= 100:
					if item.Status != "not_attempted" {
						t.Errorf("item %d = %+v, want not_attempted", i, item)
					}
				default:
					if item.Status != tc.middleOutcome || item.Key != "" {
						t.Errorf("item %d = %+v, want %s with no confirmed key", i, item, tc.middleOutcome)
					}
					if tc.middleOutcome == "conflict" {
						reason, _ := item.Reason.(map[string]any)
						if reason["committed"] != true || reason["outcome"] != "unknown" {
							t.Errorf("item %d reason = %+v, want a possibly committed write with an unknown outcome", i, item.Reason)
						}
					}
				}
			}
		})
	}
}

func TestItemsCreateWebRequestRejectionKeepsExitCode(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	fakeItemsCreateWeb(t, "/users/0/items", []itemsCreateWebTestReply{{start: 0, size: 50, status: http.StatusRequestEntityTooLarge}})
	flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1}
	env, err := runKeyed(t, newItemsCreateCmd(flags), itemsCreateWebTestInput(70), "--stdin")
	if err == nil || ExitCode(err) != 5 || env.Result == nil || env.Result.Summary.Failed != 50 || env.Result.Summary.NotAttempted != 20 || env.Result.Summary.Applied != 0 {
		t.Fatalf("result = %+v, error = %v (exit %d); want 50 failed, 20 not attempted, exit 5", env.Result, err, ExitCode(err))
	}
}

func TestItemsCreateKeyedAutoUsesWebForWholeBatch(t *testing.T) {
	isolateItemsCreateConnectorEnv(t)
	var pings atomic.Int32
	var posts atomic.Int32
	const input = `[{"itemType":"book","title":"Cited book","key":"CALLERK2","citationKey":"cited"},{"itemType":"note","parentItem":"CALLERK2","note":"Child note"},{"itemType":"book","title":"Other book"}]`
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/connector/ping" {
			pings.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		request := posts.Add(1)
		var items []map[string]any
		if r.Method != http.MethodPost || r.URL.Path != "/users/2468/items" || json.NewDecoder(r.Body).Decode(&items) != nil {
			t.Errorf("unexpected request %s %s, items=%v", r.Method, r.URL.Path, items)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		token := r.Header.Get("Zotero-Write-Token")
		switch {
		case request == 1 && len(items) == 1 && token == "" && items[0]["key"] == "CALLERK2" &&
			items[0]["version"] == float64(0) && items[0]["citationKey"] == "cited":
			_, _ = w.Write([]byte(`{"success":{"0":"CALLERK2"}}`))
		case request == 2 && len(items) == 2 && token != "" && items[0]["parentItem"] == "CALLERK2" &&
			items[0]["key"] == nil && items[1]["key"] == nil && items[1]["title"] == "Other book":
			_, _ = w.Write([]byte(`{"success":{"0":"CHILDKEY","1":"NEWBUK22"}}`))
		default:
			t.Errorf("request %d: wrong chunk or token: items = %+v, token = %q", request, items, token)
			http.Error(w, "expected parent before child in separate requests", http.StatusBadRequest)
		}
	}))
	t.Cleanup(web.Close)
	redirectConnectorDialsToFixture(t, web)
	oldBase := zoteroWebAPIBase
	zoteroWebAPIBase = "http://127.0.0.1:23119"
	t.Cleanup(func() { zoteroWebAPIBase = oldBase })
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:23119/api/users/0")
	t.Setenv("ZOTERO_API_KEY", "fixture-key")
	t.Setenv("ZOTERO_USER_ID", "2468")

	for _, yes := range []bool{false, true} {
		flags := &rootFlags{asJSON: true, yes: yes, via: "auto", maxChanges: -1}
		env, err := runKeyed(t, newItemsCreateCmd(flags), "", "--items", input)
		if err != nil || !env.OK || len(env.Plan.Operations) != 3 {
			t.Fatalf("yes=%v: envelope = %+v, error = %v; want three planned operations", yes, env, err)
		}
		keyed, unkeyed := env.Plan.Operations[0], env.Plan.Operations[2]
		planned, _ := keyed.Changes[0].Add.(map[string]any)
		if keyed.Key != "CALLERK2" || planned["version"] != float64(0) || unkeyed.Key != "Other book" {
			t.Errorf("yes=%v: plan = %+v; want client key with version 0 and title for the unkeyed item", yes, env.Plan)
		}
		if !strings.Contains(strings.Join(env.Warnings, " "), "client keys that the desktop connector cannot honor") {
			t.Errorf("yes=%v: warnings %q do not explain the Web route", yes, env.Warnings)
		}
		if yes {
			if env.Result == nil || len(env.Result.Items) != 3 || env.Result.Items[0].Key != "CALLERK2" ||
				env.Result.Items[1].Key != "CHILDKEY" || env.Result.Items[2].Key != "NEWBUK22" || posts.Load() != 2 {
				t.Fatalf("result = %+v, posts = %d; want keyed parent before unkeyed child in two Web requests", env.Result, posts.Load())
			}
		} else if posts.Load() != 0 || env.Result != nil {
			t.Fatalf("preview produced result %+v and sent %d requests", env.Result, posts.Load())
		}
	}
	if pings.Load() != 2 {
		t.Errorf("connector reachability probes = %d, want one per run to check whether auto would use it", pings.Load())
	}
}

func TestItemsCreateRejectsInvalidInputBeforeRequests(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	oldPing := connectorPing
	connectorPing = func(context.Context, *connector.Client) error {
		t.Error("validated input should never probe the connector")
		return nil
	}
	t.Cleanup(func() { connectorPing = oldPing })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("validated input should never reach the API: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	prefix := strings.TrimSuffix(itemsCreateWebTestInput(50), "]")
	at50 := func(item string) string { return prefix + "," + item + "]" }
	const versionError = "a keyed create accepts only an absent version or numeric zero"
	for _, tc := range []struct {
		name, via, input string
		exit             int
		messages         []string
	}{
		{"update", "web", at50(`{"itemType":"book","key":"CALLERK2","version":7}`), 2, []string{versionError, `"version" is 7`, "index 50", "CALLERK2", "use items update"}},
		{"invalid key", "web", at50(`{"itemType":"book","key":"NOT_KEY"}`), 2, []string{"invalid Zotero item key", "index 50"}},
		{"connector cannot honor key", "connector", at50(`{"data":{"itemType":"book","key":"CALLERK2"}}`), 2, []string{"use --via web"}},
		{"auto requires credentials", "auto", at50(`{"data":{"itemType":"book","key":"CALLERK2"}}`), 9, []string{"set ZOTERO_API_KEY or remove the key fields"}},
		{"version without key", "web", at50(`{"itemType":"book","version":0}`), 2, []string{`"version" is 0`, "an item without a key cannot specify a version", "index 50"}},
		{"wrapped update", "web", at50(`{"data":{"itemType":"book","key":"ABCD2345","version":7}}`), 2, []string{versionError, "index 50", "ABCD2345"}},
		{"nested wrapper", "web", at50(`{"data":{"data":{"itemType":"book","key":"ABCD2345","version":7}}}`), 2, []string{"only one data wrapper", "index 50"}},
		{"mismatched keys", "web", at50(`{"key":"CALLERK2","data":{"itemType":"book","key":"ABCD2345"}}`), 2, []string{"does not match", "index 50", "CALLERK2", "ABCD2345"}},
		{"outer key without data key via auto", "auto", at50(`{"key":"ABCD2345","data":{"itemType":"book"}}`), 2, []string{"index 50", "ABCD2345", "data.key is missing"}},
		{"outer key without data key via connector", "connector", at50(`{"key":"ABCD2345","data":{"itemType":"book"}}`), 2, []string{"index 50", "ABCD2345", "data.key is missing"}},
		{"null member", "web", at50(`null`), 2, []string{"index 50", "expected an item object"}},
		{"string member", "web", at50(`"book"`), 2, []string{"index 50", "expected an item object"}},
		{"number member", "web", at50(`1`), 2, []string{"index 50", "expected an item object"}},
		{"array member", "web", at50(`[]`), 2, []string{"index 50", "expected an item object"}},
		{"empty", "web", `[]`, 2, []string{"nothing to create"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, yes := range []bool{false, true} {
				flags := &rootFlags{asJSON: true, yes: yes, via: tc.via, maxChanges: -1}
				_, err := runKeyed(t, newItemsCreateCmd(flags), tc.input, "--stdin")
				if err == nil || ExitCode(err) != tc.exit {
					t.Fatalf("yes=%v: error = %v (exit %d); want exit %d", yes, err, ExitCode(err), tc.exit)
				}
				for _, message := range tc.messages {
					if !strings.Contains(err.Error(), message) {
						t.Errorf("yes=%v: error = %q; want %q", yes, err, message)
					}
				}
			}
		})
	}
	for _, version := range []string{`"7"`, `"0"`, `null`, `-1`, `true`, `1e-4000`} {
		t.Run("invalid version "+version, func(t *testing.T) {
			flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1}
			input := at50(`{"itemType":"book","key":"ABCD2345","version":` + version + `}`)
			_, err := runKeyed(t, newItemsCreateCmd(flags), input, "--stdin")
			if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), versionError) ||
				!strings.Contains(err.Error(), "index 50") || !strings.Contains(err.Error(), "ABCD2345") ||
				!strings.Contains(err.Error(), `"version" is `+version) {
				t.Fatalf("error = %v (exit %d); want an update refusal naming index 50 and ABCD2345", err, ExitCode(err))
			}
		})
	}
}

func TestItemsCreateNormalizesEnvelopeBeforePlanningAndPosting(t *testing.T) {
	for _, suffix := range []string{"", `,"version":0`, `,"version":0.0`} {
		t.Run("data"+suffix, func(t *testing.T) {
			helpersTestIsolateConfigEnv(t)
			var posts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var items []map[string]any
				if posts.Add(1) != 1 || r.Method != http.MethodPost || r.URL.Path != "/users/0/items" ||
					json.NewDecoder(r.Body).Decode(&items) != nil || len(items) != 1 || items[0]["key"] != "ABCD2345" ||
					items[0]["title"] != "Book" || items[0]["itemType"] != "book" || items[0]["version"] != float64(0) || len(items[0]) != 4 {
					t.Errorf("unexpected request %s %s, items = %+v", r.Method, r.URL.Path, items)
					http.Error(w, "expected one unwrapped keyed create", http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte(`{"success":{"0":"ABCD2345"}}`))
			}))
			t.Cleanup(srv.Close)
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			input := `{"key":"ABCD2345","version":7,"library":{},"links":{},"meta":{},"data":{"key":"ABCD2345","title":"Book","itemType":"book"` + suffix + `}}`
			for _, yes := range []bool{false, true} {
				flags := &rootFlags{asJSON: true, yes: yes, via: "web", maxChanges: -1}
				env, err := runKeyed(t, newItemsCreateCmd(flags), "", "--items", input)
				if err != nil || !env.OK || len(env.Plan.Operations) != 1 {
					t.Fatalf("yes=%v: envelope = %+v, err = %v; want one planned operation", yes, env, err)
				}
				op := env.Plan.Operations[0]
				planned, _ := op.Changes[0].Add.(map[string]any)
				if op.Key != "ABCD2345" || planned["title"] != "Book" || planned["version"] != float64(0) || len(planned) != 4 {
					t.Errorf("plan = %+v; want the unwrapped item and a zero version", op)
				}
				if yes && (posts.Load() != 1 || env.Result == nil || env.Result.Summary.Applied != 1 || env.Result.Items[0].Key != "ABCD2345") {
					t.Errorf("posts = %d, result = %+v; want one created item with key ABCD2345", posts.Load(), env.Result)
				}
				if !yes && posts.Load() != 0 {
					t.Errorf("preview sent %d requests", posts.Load())
				}
			}
		})
	}
}

func TestItemsCreateWebAlreadyExistingKeyIsConflict(t *testing.T) {
	for _, tc := range []struct{ name, response string }{
		{"failed", `{"failed":{"0":{"code":412,"message":"key in use"}}}`},
		{"unchanged", `{"unchanged":{"0":"ABCD2345"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helpersTestIsolateConfigEnv(t)
			var posts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var items []map[string]any
				if posts.Add(1) != 1 || r.Method != http.MethodPost || r.URL.Path != "/users/0/items" ||
					json.NewDecoder(r.Body).Decode(&items) != nil || len(items) != 1 || items[0]["key"] != "ABCD2345" ||
					items[0]["version"] != float64(0) {
					t.Errorf("unexpected request %s %s, items = %+v", r.Method, r.URL.Path, items)
					http.Error(w, "expected a keyed create", http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte(tc.response))
			}))
			t.Cleanup(srv.Close)
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1}
			env, err := runKeyed(t, newItemsCreateCmd(flags), `{"itemType":"book","key":"ABCD2345","version":0.0}`, "--stdin")
			if posts.Load() != 1 || err == nil || ExitCode(err) != 1 || env.Result == nil ||
				env.Result.Summary.Conflicts != 1 || env.Result.Summary.Applied != 0 {
				t.Fatalf("posts = %d, result = %+v, error = %v (exit %d); want one conflict and exit 1", posts.Load(), env.Result, err, ExitCode(err))
			}
			item := env.Result.Items[0]
			reason, _ := item.Reason.(map[string]any)
			message, _ := reason["message"].(string)
			if item.Status != "conflict" || item.Key != "ABCD2345" || reason["committed"] != nil ||
				!strings.Contains(message, "ABCD2345") || !strings.Contains(message, "already exists") || !strings.Contains(message, "did not modify it") {
				t.Errorf("item = %+v; want an existing key conflict without committed evidence", item)
			}
		})
	}
}

func TestItemsCreateWebFailureNamesGlobalInputIndex(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	fakeItemsCreateWeb(t, "/users/0/items", []itemsCreateWebTestReply{
		{start: 0, size: 50},
		{start: 50, size: 1, status: http.StatusOK, body: `{"failed":{"0":{"code":400,"message":"item rejected"}}}`},
	})
	input := strings.TrimSuffix(itemsCreateWebTestInput(50), "]") + `,{"itemType":"book","title":"0","key":"ABCD2345"}]`
	flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1}
	env, err := runKeyed(t, newItemsCreateCmd(flags), input, "--stdin")
	if err == nil || ExitCode(err) != 13 || env.Result == nil || env.Result.Summary.Applied != 50 || env.Result.Summary.Failed != 1 {
		t.Fatalf("result = %+v, error = %v (exit %d); want 50 applied, 1 failed, exit 13", env.Result, err, ExitCode(err))
	}
	want := `index 50 (key "ABCD2345"): code 400: item rejected`
	item := env.Result.Items[50]
	reason, _ := item.Reason.(map[string]any)
	if item.Status != "failed" || item.Key != "ABCD2345" || reason["message"] != want || !strings.Contains(err.Error(), want) {
		t.Errorf("item = %+v, error = %v; want %q in both diagnostics", item, err, want)
	}
}

func TestItemsCreateWebCancellationDuringRateLimitWait(t *testing.T) {
	for _, limiter := range []bool{false, true} {
		name := "Retry-After"
		if limiter {
			name = "limiter"
		}
		t.Run(name, func(t *testing.T) {
			helpersTestIsolateConfigEnv(t)
			fastRetryBackoff(t)
			bad := itemsCreateWebTestReply{start: 50, size: 50, status: http.StatusTooManyRequests, body: "rate limited"}
			var rate float64
			if limiter {
				rate = 0.5 // Two seconds between send slots; the retry sleep takes 50 ms.
			} else {
				bad.retryAfter = "30"
			}
			fakeItemsCreateWeb(t, "/users/0/items", []itemsCreateWebTestReply{{start: 0, size: 50}, bad})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			waiting := itemsCreateCancelDuringWait(t, func() {
				if limiter {
					// The short retry sleep expires before this callback, but
					// the limiter still holds the next send slot.
					timer := time.AfterFunc(250*time.Millisecond, cancel)
					t.Cleanup(func() { timer.Stop() })
					return
				}
				cancel()
			})
			flags := &rootFlags{ctx: ctx, asJSON: true, yes: true, via: "web", maxChanges: -1, rateLimit: rate}
			cmd := newItemsCreateCmd(flags)
			cmd.SetContext(ctx)
			env, err := runKeyed(t, cmd, itemsCreateWebTestInput(120), "--stdin")
			waiting()
			if err == nil || ExitCode(err) != 13 || env.Result == nil || env.Result.Summary.Applied != 50 ||
				env.Result.Summary.Failed != 50 || env.Result.Summary.NotAttempted != 20 {
				t.Fatalf("result = %+v, error = %v (exit %d); want 50 applied, 50 failed, 20 not attempted, exit 13", env.Result, err, ExitCode(err))
			}
			for i, item := range env.Result.Items[50:100] {
				reason, _ := item.Reason.(string)
				if item.Status != "failed" || !strings.Contains(reason, "HTTP 429") || !strings.Contains(reason, fmt.Sprintf("index %d:", 50+i)) {
					t.Errorf("item %d = %+v; want a dispatched rate-limit failure", 50+i, item)
				}
			}
		})
	}
}

func TestItemsCreateWebRefusedRateLimitRetryStillReportsDispatchedChunk(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	fastRetryBackoff(t)
	fakeItemsCreateWeb(t, "/users/0/items", []itemsCreateWebTestReply{
		{start: 0, size: 50},
		{start: 50, size: 50, status: http.StatusTooManyRequests, body: "rate limited", refuseRetry: true},
	})
	flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1}
	env, err := runKeyed(t, newItemsCreateCmd(flags), itemsCreateWebTestInput(120), "--stdin")
	if err == nil || ExitCode(err) != 13 || env.Result == nil || env.Result.Summary.Applied != 50 ||
		env.Result.Summary.Failed != 50 || env.Result.Summary.NotAttempted != 20 {
		t.Fatalf("result = %+v, error = %v (exit %d); want 50 applied, 50 failed, 20 not attempted, exit 13", env.Result, err, ExitCode(err))
	}
	for i, item := range env.Result.Items[50:100] {
		reason, _ := item.Reason.(string)
		if item.Status != "failed" || !strings.Contains(reason, "HTTP 429") || !strings.Contains(reason, "connection refused") ||
			!strings.Contains(reason, fmt.Sprintf("index %d:", 50+i)) {
			t.Errorf("item %d = %+v; want a dispatched rate-limit failure with the refused dial", 50+i, item)
		}
	}
}

func itemsCreateCancelDuringWait(t *testing.T, cancel func()) func() {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = writer
	t.Cleanup(func() {
		os.Stderr = stderr
		_ = writer.Close()
		_ = reader.Close()
	})
	waiting := make(chan bool, 1)
	go func() {
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), "rate limited, waiting") {
				cancel()
				waiting <- true
				return
			}
		}
		waiting <- false
	}()
	return func() {
		_ = writer.Close()
		if !<-waiting {
			t.Fatal("client did not enter the rate-limit wait")
		}
	}
}

func TestItemsCreateClientReadCancellationDuringRateLimitWait(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) != 1 || r.Method != http.MethodGet || r.URL.Path != "/collections" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Retry-After", "30")
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	waiting := itemsCreateCancelDuringWait(t, cancel)
	c := client.New(&config.Config{BaseURL: srv.URL}, 5*time.Second, 0)
	c.NoCache = true
	_, err := c.GetContext(ctx, "/collections", nil)
	waiting()
	// HEAD exits the retry sleep through wrapAmbiguous; a GET has no
	// ambiguity to wrap, so the sleep's context error passes through.
	var apiErr *client.APIError
	if !errors.Is(err, context.Canceled) || err.Error() != "context canceled" || errors.As(err, &apiErr) {
		t.Fatalf("read error = %v (%T); want plain context cancellation", err, err)
	}
}

func TestItemsCreateWebKeepsLegacyUnkeyedToken(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	// 0.34.0 unmarshals into any, then hashes the operation, two NUL
	// separators and [{"itemType":"book","tags":[{"tag":"x","type":1}],"title":"Token"}].
	const want = "0384c75f7bdb704f3c22c6c12f4352ad"
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("Zotero-Write-Token")
		if posts.Add(1) != 1 || r.Method != http.MethodPost || r.URL.Path != "/users/0/items" || token != want {
			t.Errorf("request %s %s token = %q; want %q", r.Method, r.URL.Path, token, want)
			http.NotFound(w, r)
			return
		}
		http.Error(w, "Write token already used", http.StatusPreconditionFailed)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1}
	env, err := runKeyed(t, newItemsCreateCmd(flags), `{"title":"Token","itemType":"book","tags":[{"type":1.0,"tag":"x"}]}`, "--stdin")
	if err == nil || ExitCode(err) != 1 || env.Result == nil || env.Result.Summary.Conflicts != 1 {
		t.Fatalf("result = %+v, error = %v (exit %d); want a replay conflict with the old token", env.Result, err, ExitCode(err))
	}
}

func TestItemsCreateWebKeyedReplayReturnsObjectConflicts(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	keys := []string{"ABCD2345", "ABCD2346", "ABCD2347"}
	input := `[{"itemType":"book","key":"ABCD2345"},{"itemType":"book","key":"ABCD2346"},{"itemType":"book","key":"ABCD2347"}]`
	var posts atomic.Int32
	var acceptedToken atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := posts.Add(1)
		token := r.Header.Get("Zotero-Write-Token")
		var items []map[string]any
		if r.Method != http.MethodPost || r.URL.Path != "/users/0/items" || json.NewDecoder(r.Body).Decode(&items) != nil ||
			len(items) != len(keys) || attempt > 2 {
			t.Errorf("unexpected request %d: %s %s, items = %+v", attempt, r.Method, r.URL.Path, items)
			http.NotFound(w, r)
			return
		}
		for i, item := range items {
			if item["key"] != keys[i] || item["version"] != float64(0) {
				t.Errorf("request %d object %d = %+v; want key %s at version 0", attempt, i, item, keys[i])
				http.Error(w, "invalid keyed create", http.StatusBadRequest)
				return
			}
		}
		if token != "" {
			t.Errorf("request %d carried a write token %q", attempt, token)
		}
		if attempt == 1 {
			acceptedToken.Store(token)
			_, _ = w.Write([]byte(`{"success":{"0":"ABCD2345","1":"ABCD2346","2":"ABCD2347"}}`))
		} else if token != "" && token == acceptedToken.Load() {
			http.Error(w, "Write token already used", http.StatusPreconditionFailed)
		} else {
			_, _ = w.Write([]byte(`{"failed":{"0":{"code":412,"message":"key in use"},"1":{"code":412,"message":"key in use"},"2":{"code":412,"message":"key in use"}}}`))
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_API_KEY", "fixture-key")
	for run := 1; run <= 2; run++ {
		flags := &rootFlags{asJSON: true, yes: true, via: "auto", maxChanges: -1}
		env, err := runKeyed(t, newItemsCreateCmd(flags), input, "--stdin")
		if posts.Load() != int32(run) || env.Result == nil || len(env.Result.Items) != 3 {
			t.Fatalf("run %d: posts = %d, result = %+v; want one request with three outcomes", run, posts.Load(), env.Result)
		}
		if len(env.Warnings) != 0 {
			t.Errorf("run %d: a Web API base should not warn about bypassing the connector: %v", run, env.Warnings)
		}
		if run == 1 && (err != nil || env.Result.Summary.Applied != 3) {
			t.Fatalf("run 1: error = %v, summary = %+v; want three creates", err, env.Result.Summary)
		}
		if run == 2 {
			if err == nil || ExitCode(err) != 1 || env.Result.Summary.Conflicts != 3 {
				t.Fatalf("run 2: error = %v (exit %d), summary = %+v; want three conflicts and exit 1", err, ExitCode(err), env.Result.Summary)
			}
			for i, item := range env.Result.Items {
				reason, _ := item.Reason.(map[string]any)
				if item.Key != keys[i] || reason["committed"] != nil {
					t.Errorf("run 2: item %d = %+v; want key %q and no commit marker", i, item, keys[i])
				}
			}
		}
	}
}

func TestItemsCreateWebUnknownTakesPrecedenceOverRateLimit(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	fastRetryBackoff(t)
	first := itemsCreateWebTestReply{start: 0, size: 1, status: http.StatusInternalServerError, body: "connection to upstream lost"}
	second := itemsCreateWebTestReply{start: 1, size: 1, status: http.StatusTooManyRequests, body: "rate limited"}
	fakeItemsCreateWeb(t, "/users/0/items", []itemsCreateWebTestReply{first, second, second, second, second})
	flags := &rootFlags{asJSON: true, yes: true, via: "web", maxChanges: -1, continueOnError: true}
	input := `[{"itemType":"book","title":"0","key":"ABCD2345"},{"itemType":"book","title":"1"}]`
	env, err := runKeyed(t, newItemsCreateCmd(flags), input, "--stdin")
	if err == nil || ExitCode(err) != 1 || !strings.Contains(err.Error(), "check the client keys") || env.Result == nil ||
		env.Result.Summary.Conflicts != 1 || env.Result.Summary.Failed != 1 {
		t.Fatalf("result = %+v, error = %v (exit %d); want unknown outcome first, one rate-limit failure, and exit 1", env.Result, err, ExitCode(err))
	}
	item := env.Result.Items[0]
	reason, _ := item.Reason.(map[string]any)
	if item.Key != "ABCD2345" || reason["committed"] != true || reason["outcome"] != "unknown" {
		t.Errorf("item = %+v; want client key and unknown outcome", item)
	}
}
